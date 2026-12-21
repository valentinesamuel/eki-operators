package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"

	paymentsv1alpha1 "github.com/valentinesamuel/eki-operators/payments-operator/api/v1alpha1"
	"github.com/valentinesamuel/eki-operators/payments-operator/internal/provider"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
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

func (r *MerchantReconciler) ensureSigningSecret(ctx context.Context, m *paymentsv1alpha1.Merchant, ns string) error {
	newSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:      "webhook-signing",
		Namespace: ns,
	}}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, newSecret, func() error {
		if len(newSecret.Data["secret"]) == 0 { // only when missing
			b := make([]byte, 32)
			if _, err := rand.Read(b); err != nil {
				return err
			}
			newSecret.Data = map[string][]byte{"secret": []byte(hex.EncodeToString(b))}
		}
		if newSecret.Labels == nil {
			newSecret.Labels = map[string]string{}
		}
		newSecret.Labels[merchantLabel] = m.Name
		return controllerutil.SetControllerReference(m, newSecret, r.Scheme)
	})
	return err

}

func (r *MerchantReconciler) ensureRelay(ctx context.Context, m *paymentsv1alpha1.Merchant, ns string, replicas int32) (*appsv1.Deployment, error) {
	labels := map[string]string{"app": "relay", merchantLabel: m.Name}

	newDeployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      "relay",
		Namespace: ns,
	}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, newDeployment, func() error {
		if newDeployment.CreationTimestamp.IsZero() { // the selector can't change after creation
			newDeployment.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
		}
		newDeployment.Spec.Replicas = &replicas
		newDeployment.Spec.Template.Labels = labels

		pod := &newDeployment.Spec.Template.Spec
		pod.SecurityContext = &corev1.PodSecurityContext{
			RunAsNonRoot: ptr.To(true),
			SeccompProfile: &corev1.SeccompProfile{
				Type: corev1.SeccompProfileTypeRuntimeDefault,
			},
		}

		if len(pod.Containers) == 0 {
			pod.Containers = []corev1.Container{
				{Name: "relay"},
			}
		}

		c := &pod.Containers[0] // change fields in place: keeps the defaults that the API server added
		c.Image = r.RelayImage
		c.Ports = []corev1.ContainerPort{{Name: "http", ContainerPort: 8080, Protocol: corev1.ProtocolTCP}}
		c.Env = []corev1.EnvVar{
			{Name: "TARGET_URL", Value: m.Spec.Webhook.URL},
			{Name: "SIGNING_SECRET", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "webhook-signing"}, Key: "secret",
			}}},
		}
		c.Resources = corev1.ResourceRequirements{ // the phase 2 quota refuses pods without request
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("50m"),
				corev1.ResourceMemory: resource.MustParse("32Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("64Mi"),
			},
		}
		c.SecurityContext = &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		}
		return controllerutil.SetControllerReference(m, newDeployment, r.Scheme)
	}); err != nil {
		return nil, err
	}

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "relay", Namespace: ns}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Spec.Selector = labels
		svc.Spec.Ports = []corev1.ServicePort{{
			Name:       "http",
			Port:       80,
			Protocol:   corev1.ProtocolTCP,
			TargetPort: intstr.FromString("http"),
		}}
		return controllerutil.SetControllerReference(m, svc, r.Scheme)
	}); err != nil {
		return nil, err
	}
	return newDeployment, nil

}

func (r *MerchantReconciler) ensureAccount(ctx context.Context, m *paymentsv1alpha1.Merchant) (provider.Account, error) {
	if id := m.Status.ProviderAccountID; id != "" {
		return r.Provider.GetAccount(ctx, id)

	}

	acc, err := r.Provider.CreateAccount(ctx, string(m.UID), provider.NewAccount{
		Reference: string(m.UID),
		Name:      m.Spec.DisplayName,
		Country:   m.Spec.Country,
		Currency:  m.Spec.SettlementCurrency,
	})

	if err != nil {
		return acc, err
	}

	m.Status.ProviderAccountID = acc.ID
	return acc, nil
}
