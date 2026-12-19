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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	paymentsv1alpha1 "github.com/valentinesamuel/eki-operators/payments-operator/api/v1alpha1"
)

// MerchantReconciler reconciles a Merchant object
type MerchantReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	RelayImage string
}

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
		log.Info("merchant already deleted", "name", m.Name)
		return ctrl.Result{}, client.IgnoreNotFound(err) // delete: nothing to do
	}
	log.Info("reconciling merchant", "name", m.Name, "plan", m.Spec.Plan)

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

	relay, err := r.ensureRelay(ctx, &m, ns, 1)
	if err != nil {
		return ctrl.Result{}, err
	}

	setCond(&m, "RelayReady", relay.Status.AvailableReplicas > 0, "Available", "Starting")

	m.Status.Namespace = ns
	m.Status.Phase = "Pending"
	m.Status.ObservedGeneration = m.Generation

	return ctrl.Result{}, r.Status().Update(ctx, &m)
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
