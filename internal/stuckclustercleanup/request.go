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

package stuckclustercleanup

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	Kind                         = "StuckInDeletionHostedClusterCleanup"
	ConditionSuccessfullyDeleted = "SuccessfullyDeleted"
	AuthorizationAnnotation      = "mgmtagent.aro-hcp.azure.com/cleanup-authorized-until"
	PausedAuthorization          = "paused"
	AuthorizationLifetime        = 6 * time.Minute
)

var Resource = schema.GroupVersionResource{
	Group: "mgmtagent.aro-hcp.azure.com", Version: "v1alpha1",
	Resource: "stuckindeletionhostedclustercleanups",
}

type Request struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              Spec    `json:"spec"`
	Status            *Status `json:"status,omitempty"`
}

type Spec struct {
	HostedClusterName        string `json:"hostedClusterName"`
	HostedClusterNamespace   string `json:"hostedClusterNamespace"`
	HostedClusterUID         string `json:"hostedClusterUID,omitempty"`
	NamespaceUID             string `json:"namespaceUID"`
	ControlPlaneNamespace    string `json:"controlPlaneNamespace"`
	ControlPlaneNamespaceUID string `json:"controlPlaneNamespaceUID,omitempty"`
}

type Status struct {
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
