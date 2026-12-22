/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/clock"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	paymentsv1alpha1 "github.com/valentinesamuel/eki-operators/payments-operator/api/v1alpha1"
	"github.com/valentinesamuel/eki-operators/payments-operator/internal/provider"
	"github.com/valentinesamuel/eki-operators/payments-operator/internal/storage"
)

// MerchantReconciler reconciles a Merchant object
type MerchantReconciler struct {
	client.Client
	Scheme       *runtime.Scheme
	RelayImage   string
	Provider     provider.Client
	Clock        clock.Clock   // clock.RealClock{} in main
	DayUnit      time.Duration // 24*time.Hour, or time.Minute if KEY_TIME_UNIT=minute
	HourUnit     time.Duration // time.Hour, or time.Minute if KEY_TIME_UNIT=minute
	Statements   storage.Statements
	BucketPrefix string
}

const (
	rotatedAtKey      = "payments.valentinesamuel.github.io/rotated-at"
	prevExpiresAt     = "payments.valentinesamuel.github.io/previous-expires-at"
	rotationKey       = "payments.valentinesamuel.github.io/rotation"
	offboardFinalizer = "payments.valentinesamuel.github.io/offboard"
)

// +kubebuilder:rbac:groups=payments.valentinesamuel.github.io,resources=merchants,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=payments.valentinesamuel.github.io,resources=merchants/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=payments.valentinesamuel.github.io,resources=merchants/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the Merchant object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/reconcile
func (r *MerchantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var m paymentsv1alpha1.Merchant
	if err := r.Get(ctx, req.NamespacedName, &m); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err) // delete: nothing to do
	}
	log.Info("reconciling merchant", "name", m.Name, "plan", m.Spec.Plan)

	if !m.DeletionTimestamp.IsZero() {
		return r.offBoard(ctx, &m)
	}

	if !controllerutil.ContainsFinalizer(&m, offboardFinalizer) {
		// Patch (not Update): no resourceVersion check, so a stale cache can't cause a 409
		patchBase := m.DeepCopy()
		controllerutil.AddFinalizer(&m, offboardFinalizer) // BEFORE anything is created outside
		if err := r.Patch(ctx, &m, client.MergeFrom(patchBase)); err != nil {
			return requeueOnConflict(err)
		}
	}

	ns := "merchant-" + m.Name
	if err := r.ensureNamespace(ctx, &m, ns); err != nil {
		return ctrl.Result{}, err
	}
	m.Status.Namespace = ns

	if err := r.ensureQuota(ctx, &m, ns); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.ensureSigningSecret(ctx, &m, ns); err != nil {
		return ctrl.Result{}, err
	}

	acct, err := r.ensureAccount(ctx, &m)
	if errors.Is(err, provider.ErrNotFound) { // we held an ID, and the provider says it's gone
		setCond(&m, "ProviderAccountMissing", true, "NotFound", "")
		m.Status.Phase = "Failed"
		if _, err := r.ensureRelay(ctx, &m, ns, 0); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.Status().Update(ctx, &m) // don't recreate: money accounts need a human
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	replicas, requeue := int32(0), 10*time.Minute
	switch {
	case acct.KYC == "pending":
		m.Status.Phase, requeue = "KYCReview", 30*time.Second
	case acct.KYC == "rejected":
		m.Status.Phase, requeue = "Rejected", 0
	case m.Spec.Suspended:
		m.Status.Phase = "Suspended"
		if !acct.Frozen {
			err = r.Provider.SetFrozen(ctx, acct.ID, true)
		}
	default:
		m.Status.Phase, replicas = "Active", 1
		if acct.Frozen {
			err = r.Provider.SetFrozen(ctx, acct.ID, false)
		}
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	if m.Status.Phase == "Active" || m.Status.Phase == "Suspended" {
		name := bucketName(r.BucketPrefix, m.Name)

		err := r.Statements.Ensure(ctx, name, map[string]string{
			"merchant": m.Name, "merchant-uid": string(m.UID), "provider-account": acct.ID,
		})
		setCond(&m, "StatementsBucketReady", err == nil, "Ready", "S3Error")
		if err != nil {
			_ = r.Status().Update(ctx, &m)
			return ctrl.Result{}, err
		}
		m.Status.StatementsBucket = name
	}

	if m.Status.Phase == "Active" {
		next, err := r.ensureKeys(ctx, &m, ns, acct.ID)
		if err != nil {
			return ctrl.Result{}, err
		}
		requeue = min(requeue, next) // sleep exactly until the next rotation or revoke
	}

	relay, err := r.ensureRelay(ctx, &m, ns, replicas)
	if err != nil {
		return ctrl.Result{}, err
	}
	setCond(&m, "KYCApproved", acct.KYC == "approved", "Approved", "KYC_"+acct.KYC)
	setCond(&m, "RelayReady", replicas == 0 || relay.Status.AvailableReplicas > 0, "AsExpected", "Starting")
	m.Status.ObservedGeneration = m.Generation
	if err := r.Status().Update(ctx, &m); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeue}, nil // 0 means "no timed wake-up"
}

// requeueOnConflict turns an optimistic-concurrency conflict into a quiet requeue
// instead of an ERROR log; any other error is returned as-is.
func requeueOnConflict(err error) (ctrl.Result, error) {
	if apierrors.IsConflict(err) {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return ctrl.Result{}, err
}

func (r *MerchantReconciler) issueFirstKey(ctx context.Context, m *paymentsv1alpha1.Merchant, ns, acct string, new time.Time) error {
	k, err := r.Provider.CreateKey(ctx, acct, string(m.UID)+"-rot-0")
	if err != nil {
		return err
	}

	s := &corev1.Secret{
		ObjectMeta: v1.ObjectMeta{
			Name:      "api-keys",
			Namespace: ns,
			Labels:    map[string]string{merchantLabel: m.Name},
			Annotations: map[string]string{
				rotatedAtKey: new.UTC().Format(time.RFC3339), rotationKey: "0",
			},
		},
		Data: map[string][]byte{"current_key_id": []byte(k.ID), "current_secret": []byte(k.Secret)},
	}
	if err := controllerutil.SetControllerReference(m, s, r.Scheme); err != nil {
		return err
	}
	return r.Create(ctx, s)
}

func (r *MerchantReconciler) ensureKeys(ctx context.Context, m *paymentsv1alpha1.Merchant, ns, acct string) (time.Duration, error) {
	now := r.Clock.Now()
	every := time.Duration(m.Spec.APIKeys.RotationDays) * r.DayUnit // 24h normally, 1m in dev
	overlap := time.Duration(m.Spec.APIKeys.OverlapHours) * r.HourUnit
	if every <= 0 {
		// A zero interval (e.g. an outdated CRD that never defaulted apiKeys) would
		// rotate on every pass, and each Secret update re-triggers this reconcile
		logf.FromContext(ctx).Info("Skipped API key rotation", "reason", "rotationDays not set")
		return 10 * time.Minute, nil
	}

	s := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: "api-keys"}, s)
	if apierrors.IsNotFound(err) {
		return every, r.issueFirstKey(ctx, m, ns, acct, now)
	} else if err != nil {
		return 0, err
	}

	// 1. Overlap over? Revoke the previous key, then forget it.
	if prev := string(s.Data["previous_key_id"]); prev != "" && !now.Before(annTime(s, prevExpiresAt)) {
		if err := r.Provider.RevokeKey(ctx, acct, prev); err != nil {
			return 0, err
		}
		delete(s.Data, "previous_key_id")
		delete(s.Data, "previous_secret")
		if err := r.Update(ctx, s); err != nil {
			return 0, err
		}
	}

	// 2. Current key due, and no overlap running? Rotate.
	rotatedAt := annTime(s, rotatedAtKey)
	if now.Sub(rotatedAt) >= every && len(s.Data["previous_key_id"]) == 0 {
		n := annInt(s, rotationKey) + 1
		k, err := r.Provider.CreateKey(ctx, acct, fmt.Sprintf("%s-rot-%d", m.UID, n))
		if err != nil {
			return 0, err
		}
		s.Data["previous_key_id"], s.Data["previous_secret"] = s.Data["current_key_id"], s.Data["current_secret"]
		s.Data["current_key_id"], s.Data["current_secret"] = []byte(k.ID), []byte(k.Secret)
		if s.Annotations == nil { // someone may have stripped them by hand
			s.Annotations = map[string]string{}
		}
		s.Annotations[rotatedAtKey] = now.UTC().Format(time.RFC3339)
		s.Annotations[prevExpiresAt] = now.Add(overlap).UTC().Format(time.RFC3339)
		s.Annotations[rotationKey] = strconv.Itoa(n)
		if err := r.Update(ctx, s); err != nil {
			return 0, err
		}
		rotatedAt = now
	}

	// 3. When is the next key event?
	next := rotatedAt.Add(every).Sub(now)
	if len(s.Data["previous_key_id"]) > 0 {
		next = min(next, annTime(s, prevExpiresAt).Sub(now))
	}
	return max(next, time.Second), nil
}

func (r *MerchantReconciler) offBoard(ctx context.Context, m *paymentsv1alpha1.Merchant) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(m, offboardFinalizer) {
		return ctrl.Result{}, nil
	}

	//stop traffic
	if _, err := r.ensureRelay(ctx, m, "merchant-"+m.Name, 0); err != nil {
		return ctrl.Result{}, err
	}

	// find the account even if the status was lost
	id := m.Status.ProviderAccountID
	if id == "" {
		a, err := r.Provider.FindByReference(ctx, string(m.UID))
		if err != nil {
			return ctrl.Result{}, err
		}

		if a != nil {
			id = a.ID
		}

	}

	var keys corev1.Secret
	err := r.Get(ctx, client.ObjectKey{Namespace: "merchant-" + m.Name, Name: "api-keys"}, &keys)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	for _, field := range []string{"current_key_id", "previous_key_id"} {
		if kid := string(keys.Data[field]); kid != "" && id != "" {
			if err := r.Provider.RevokeKey(ctx, id, kid); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	// Close it. on failure, the finalizer stays and we retry with backoff
	if id != "" {
		if err := r.Provider.CloseAccount(ctx, id); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Mark the statements bucket as offboarded. Never delete it: financial records are kept
	if b := m.Status.StatementsBucket; b != "" {
		if err := r.Statements.Tag(ctx, b, map[string]string{
			"merchant": m.Name, "merchant-uid": string(m.UID), "provider-account": id,
			"status": "offboarded", "offboarded-at": r.Clock.Now().UTC().Format(time.DateOnly),
		}); err != nil {
			return ctrl.Result{}, err
		}
	}

	// let go. k8s deletes the merchant and k8s garbage collects the ns
	patchBase := m.DeepCopy()
	controllerutil.RemoveFinalizer(m, offboardFinalizer)
	if err := r.Patch(ctx, m, client.MergeFrom(patchBase)); err != nil {
		return requeueOnConflict(err)
	}
	return ctrl.Result{}, nil
}

// +kubebuilder:rbac:groups="",resources=namespaces;resourcequotas;services;secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="apps",resources=deployments,verbs=get;list;watch;create;update;patch;delete

// SetupWithManager sets up the controller with the Manager.
func (r *MerchantReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&paymentsv1alpha1.Merchant{}).
		Owns(&corev1.Namespace{}). // a change to my namespace wakes me
		Owns(&corev1.ResourceQuota{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.Secret{}).
		Named("merchant").
		Complete(r)
}
