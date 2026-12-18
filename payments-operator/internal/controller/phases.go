package controller

import (
	"context"

	paymentsv1alpha1 "github.com/valentinesamuel/eki-operators/payments-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"k8s.io/apimachinery/pkg/api/resource"
)

const merchantLabel = "payments.valentinesamuel.github.io/merchant"

var planQuota = map[string]corev1.ResourceList{
	"Starter": {
		corev1.ResourceRequestsCPU:    resource.MustParse("1"),
		corev1.ResourceRequestsMemory: resource.MustParse("1Gi"),
		corev1.ResourcePods:           resource.MustParse("5"),
	},
	"Growth": {
		corev1.ResourceRequestsCPU:    resource.MustParse("4"),
		corev1.ResourceRequestsMemory: resource.MustParse("4Gi"),
		corev1.ResourcePods:           resource.MustParse("20"),
	},
	"Enterprise": {
		corev1.ResourceRequestsCPU:    resource.MustParse("16"),
		corev1.ResourceRequestsMemory: resource.MustParse("16Gi"),
		corev1.ResourcePods:           resource.MustParse("100"),
	},
}

func (r *MerchantReconciler) ensureNamespace(ctx context.Context, m *paymentsv1alpha1.Merchant, ns string) error {
	newNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, newNamespace, func() error {
		if newNamespace.Labels == nil {
			newNamespace.Labels = map[string]string{}
		}
		newNamespace.Labels[merchantLabel] = m.Name
		newNamespace.Labels["pod-security.kubernetes.io/enforce"] = "restricted" // tenant isolation
		return controllerutil.SetControllerReference(m, newNamespace, r.Scheme)  // the name tab
	})
	return err
}

func (r *MerchantReconciler) ensureQuota(ctx context.Context, m *paymentsv1alpha1.Merchant, ns string) error {
	newQuota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "plan", Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, newQuota, func() error {
		newQuota.Spec.Hard = planQuota[m.Spec.Plan]
		return controllerutil.SetControllerReference(m, newQuota, r.Scheme) // the name tab
	})
	return err
}
