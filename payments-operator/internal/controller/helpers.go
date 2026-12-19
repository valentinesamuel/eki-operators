package controller

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	paymentsv1alpha1 "github.com/valentinesamuel/eki-operators/payments-operator/api/v1alpha1"
)

func setCond(m *paymentsv1alpha1.Merchant, condType string, ok bool, reasonIfTrue, reasonIfFalse string) {
	c := metav1.Condition{
		Type:               condType,
		Status:             metav1.ConditionFalse,
		Reason:             reasonIfFalse,
		ObservedGeneration: m.Generation,
	}

	if ok {
		c.Status, c.Reason = metav1.ConditionTrue, reasonIfTrue
	}

	meta.SetStatusCondition(&m.Status.Conditions, c)
}
