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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type WebhookSpec struct {
	// Merchant endpoint that receives payment events.
	// +kubebuilder:validation:XValidation:rule="self.startsWith('https://') || self.contains('.svc.cluster.local')",message="webhook URL must be HTTPS (in-cluster services allowed for testing)"
	URL string `json:"url"`
}

type APIKeySpec struct {
	// How often the current key is replaced
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=30
	RotationDays int32 `json:"rotationDays,omitempty"`

	// How long the previous key keeps working after a rotation
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=24
	OverlapHours int32 `json:"overlapHours,omitempty"`
}

// MerchantSpec defines the desired state of Merchant
type MerchantSpec struct {
	// Freezes the merchant without doing anything
	// +optional
	Suspended bool `json:"suspended,omitempty"`

	// Legal name shown on statements.
	// +kubebuilder:validation:MinLength=1
	DisplayName string `json:"displayName"`

	// ISO 3166-1 alpha-2 country code, e.g. NG.
	// +kubebuilder:validation:Pattern=`^[A-Z]{2}$`
	Country string `json:"country"`

	// ISO 4217 settlement currency, e.g. NGN.
	// +kubebuilder:validation:Pattern=`^[A-Z]{3}$`
	SettlementCurrency string `json:"settlementCurrency"`

	// +kubebuilder:validation:Enum=Starter;Growth;Enterprise
	// +kubebuilder:default=Starter
	// +optional
	Plan string `json:"plan,omitempty"`

	Webhook WebhookSpec `json:"webhook"`

	// +kubebuilder:default={}
	// +optional
	APIKeys APIKeySpec `json:"apikeys,omitempty"`
}

// MerchantStatus defines the observed state of Merchant.
type MerchantStatus struct {
	ProviderAccountID  string `json:"providerAccountID,omitempty"`
	Namespace          string `json:"namespace,omitempty"`
	Phase              string `json:"phase,omitempty"`
	StatementsBucket   string `json:"statementsBucket,omitempty"`
	ObservedGeneration int64  `json:"observedGeneration,omitempty"`
	// The status of each condition is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=mer
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Plan",type=string,JSONPath=`.status.plan`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 54",message="name must be at most 54 characters"

// Merchant is the Schema for the merchants API
type Merchant struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of Merchant
	// +required
	Spec MerchantSpec `json:"spec"`

	// status defines the observed state of Merchant
	// +optional
	Status MerchantStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// MerchantList contains a list of Merchant
type MerchantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []Merchant `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &Merchant{}, &MerchantList{})
		return nil
	})
}
