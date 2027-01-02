// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package billingapi

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	_ runtime.Object            = &BillingRecord{}
	_ metav1.ObjectMetaAccessor = &BillingRecord{}
)

func (o *BillingRecord) GetObjectKind() schema.ObjectKind {
	return schema.EmptyObjectKind
}

// GetObjectMeta returns metadata that lets Kubernetes informer machinery key a
// billing record by its name, which is its Cosmos document ID.
func (o *BillingRecord) GetObjectMeta() metav1.Object {
	om := &metav1.ObjectMeta{}
	if o.ResourceID != nil {
		om.Name = strings.ToLower(o.ResourceID.Name)
	}
	// Billing documents store no instance version, so informers use the ETag
	// to tell a changed record from an unchanged relist.
	om.ResourceVersion = string(o.CosmosETag)
	return om
}

// BillingRecordList is a list of billing records compatible with
// runtime.Object for use with Kubernetes informer machinery.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type BillingRecordList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BillingRecord `json:"items"`
}

var _ runtime.Object = &BillingRecordList{}

func (l *BillingRecordList) GetObjectKind() schema.ObjectKind {
	return &l.TypeMeta
}
