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
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	paymentsv1alpha1 "github.com/valentinesamuel/eki-operators/payments-operator/api/v1alpha1"
	"github.com/valentinesamuel/eki-operators/payments-operator/internal/provider"
)

// MerchantReconciler reconciles a Merchant object
type MerchantReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	RelayImage string
	Provider   provider.Client
}

const offboardFinalizer = "payments.valentinesamuel.github.io/offboard"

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

	// Close it. on failure, the finalizer stays and we retry with backoff
	if id != "" {
		if err := r.Provider.CloseAccount(ctx, id); err != nil {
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
