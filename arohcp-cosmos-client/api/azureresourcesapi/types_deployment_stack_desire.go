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

package azureresourcesapi

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

type DeploymentStackDesireAuthenticationType string

const (
	DeploymentStackDesireAuthenticationTypeFPA DeploymentStackDesireAuthenticationType = "FPA"
	DeploymentStackDesireAuthenticationTypeSMI DeploymentStackDesireAuthenticationType = "SMI"
	// StackDesireAuthenticationTypeInsecureARMPermissionsManager selects the insecure ARM
	// permissions manager ("ARM Helper") identity, available only when the backend
	// runs without a real FPA (HasRealFPA is false). It is used by
	// MockFPARoleAssignments to grant the mock FPA principal Owner over the managed
	// resource group.
	DeploymentStackDesireAuthenticationTypeInsecureARMPermissionsManager = "InsecureARMPermissionsManager"
)

type DeploymentStackDesireActionType string

const (
	DeploymentStackDesireActionTypeApply  DeploymentStackDesireActionType = "Apply"
	DeploymentStackDesireActionTypeDelete DeploymentStackDesireActionType = "Delete"
)

const (
	DeploymentStackDesireConditionTypeSuccessfullyApplied = "SuccessfullyApplied"
	DeploymentStackDesireConditionTypeSuccessfullyDeleted = "SuccessfullyDeleted"
	DeploymentStackDesireConditionTypeDegraded            = "Degraded"
)

// DeploymentStackDesire manages an ARM deployment stack at any Azure scope. The desire
// itself is rooted under an HCP cluster. Purging it stops management; deleting
// the Azure stack requires an explicit Delete action.
// Producers must keep the target immutable and must not publish competing desires
// for the same Azure stack. These are producer contracts, not enforced by storage.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type DeploymentStackDesire struct {
	// CosmosMetadata identifies the stored desire and its owning HCP cluster.
	// PartitionKey must be set to the lowercased subscription ID of the owning
	// HCP cluster before creation, independently of the Azure target's scope.
	// Written by: Cosmos storage (persistence metadata), MockFPARoleAssignments (resource identity and partition)
	coreapi.CosmosMetadata `json:"cosmosMetadata"`
	// Spec describes the Azure stack operation the producer wants reconciled.
	// Written by: MockFPARoleAssignments
	Spec DeploymentStackDesireSpec `json:"spec"`
	// Status records the outcome of the controller's latest observation or attempt.
	// Written by: AzureDeploymentStackDesires
	Status DeploymentStackDesireStatus `json:"status,omitempty"`
}

type DeploymentStackDesireSpec struct {
	// TargetResourceID is the full Azure deployment stack ID, including its scope.
	// Producers must not change it for the lifetime of this desire.
	// Written by: MockFPARoleAssignments
	TargetResourceID *azcorearm.ResourceID `json:"targetResourceID"`
	// Authentication selects the identity used to manage the target stack.
	// Written by: MockFPARoleAssignments
	Authentication DeploymentStackDesireAuthentication `json:"authentication"`
	// Action selects Apply to create or update the stack, or Delete to remove it.
	// Written by: MockFPARoleAssignments
	Action DeploymentStackDesireActionType `json:"action"`
	// ReconcileBehavior is the producer's reconcile behavior for the stack. The
	// effective behavior also takes AdminOverrides.ReconcileBehavior into account
	// and is recorded in Status.ReconcileBehavior.
	// Written by: MockFPARoleAssignments
	ReconcileBehavior DeploymentStackDesireReconcileBehavior `json:"reconcileBehavior"`
	// Stack describes the deployment stack for both Apply and Delete. Apply sends
	// the stack to Azure; Delete uses Properties.ActionOnUnmanage and
	// Properties.BypassStackOutOfSyncError as its deletion policy.
	// Written by: MockFPARoleAssignments
	Stack *armdeploymentstacks.DeploymentStack `json:"stack"`
	// ReconcileInterval is the cooldown before reconciling unchanged intent again
	// after success or an invalid-intent outcome. Non-positive values select the
	// controller's six-hour default; pending operations and transient failures use
	// separate polling and retry delays.
	ReconcileInterval metav1.Duration `json:"reconcileInterval,omitempty"`
	// AdminOverrides are overrides of the deployment stack desire behavior by the Admin API.
	// Written by: Admin API
	AdminOverrides DeploymentStackDesireAdminOverrides `json:"adminOverrides,omitempty"`
}

// DeploymentStackDesireReconcileBehavior is the behavior of the reconciliation of the stack by the
// AzureDeploymentStackDesires controller.
type DeploymentStackDesireReconcileBehavior string

const (
	// DeploymentStackDesireReconcileBehaviorUnrestricted will reconcile the stack with the desired state with full reconciliation logic. Observe, Delete, Apply
	DeploymentStackDesireReconcileBehaviorUnrestricted DeploymentStackDesireReconcileBehavior = "Unrestricted"
	// DeploymentStackDesireReconcileBehaviorApplyBlocked will observe the stack and also support deletion when set to DeploymentStackDesireActionTypeDelete action. Apply action reconciliation is disabled.
	DeploymentStackDesireReconcileBehaviorApplyBlocked DeploymentStackDesireReconcileBehavior = "ApplyBlocked"
	// DeploymentStackDesireReconcileBehaviorObserveOnly will only observe the stack. Apply and Delete actions are disabled.
	DeploymentStackDesireReconcileBehaviorObserveOnly DeploymentStackDesireReconcileBehavior = "ObserveOnly"
	// DeploymentStackDesireReconcileBehaviorSuspended will suspend all reconciliation of the stack. Apply and Delete actions are disabled.
	DeploymentStackDesireReconcileBehaviorSuspended DeploymentStackDesireReconcileBehavior = "Suspended"
)

type DeploymentStackDesireAdminOverrides struct {
	// ReconcileBehavior is the behavior of the reconciliation of the stack by the
	// AzureDeploymentStackDesires controller. When set, the stricter of it and
	// DeploymentStackDesireSpec.ReconcileBehavior applies: an admin override can
	// restrict the producer's behavior further but never loosen it.
	// Written by: Admin API
	ReconcileBehavior *DeploymentStackDesireReconcileBehavior `json:"reconcileBehavior,omitempty"`
	// ByPassOutOfSyncError is a flag to control the deployment stacks' bypass out of sync error behavior. When set,
	// it overrides the behavior of DeploymentStackDesireSpec.Stack.Properties.BypassStackOutOfSyncError.
	// out of sync.
	// Written by: Admin API
	ByPassOutOfSyncError *bool `json:"byPassOutOfSyncError,omitempty"`
}

type DeploymentStackDesireAuthentication struct {
	// Type selects first-party application (FPA), service managed identity (SMI), or ARM permissions manager authentication type.
	Type                   DeploymentStackDesireAuthenticationType                    `json:"type"`
	ServiceManagedIdentity *DeploymentStackDesireAuthenticationServiceManagedIdentity `json:"serviceManagedIdentity,omitempty"`
	FirstPartyApplication  *DeploymentStackDesireAuthenticationFirstPartyApplication  `json:"firstPartyApplication,omitempty"`
}

type DeploymentStackDesireAuthenticationServiceManagedIdentity struct {
	// ServiceManagedIdentityResourceID identifies the service managed identity used for SMI authentication.
	// Written by: DeploymentStackDesire producer
	ServiceManagedIdentityResourceID *azcorearm.ResourceID `json:"serviceManagedIdentityResourceID,omitempty"`
	// ClusterIdentityURL is the cluster identity endpoint used to obtain SMI credentials.
	// Written by: DeploymentStackDesire producer
	ClusterIdentityURL string `json:"clusterIdentityURL,omitempty"`
}

type DeploymentStackDesireAuthenticationFirstPartyApplication struct {
	// TenantID is the Azure tenant in which the FPA obtains credentials.
	TenantID string `json:"tenantID,omitempty"`
}

type DeploymentStackDesireStatus struct {
	// ObservedSpecHash identifies the whole spec associated with this outcome, using
	// DeploymentStackDesireSpecHash. It is not a record of historical success.
	// Written by: AzureDeploymentStackDesires
	ObservedSpecHash string `json:"observedSpecHash,omitempty"`
	// ObservedAt is the submission/outcome clock used for reconciliation cooldowns;
	// nil means no outcome has been recorded. New submissions and changed outcomes
	// advance it, but unchanged observations and metadata-only changes to completed
	// outcomes do not restart the clock.
	// Written by: AzureDeploymentStackDesires
	ObservedAt *metav1.Time `json:"observedAt,omitempty"`
	// Stack is the Azure stack returned for this outcome, without an SDK response
	// envelope. It is nil when no stack was returned, including confirmed absence.
	// Azure's operation correlation ID is available in Stack.Properties.CorrelationID.
	// Written by: AzureDeploymentStackDesires
	Stack *armdeploymentstacks.DeploymentStack `json:"stack,omitempty"`
	// Error contains Azure error details for this outcome, when available; nil means
	// no Azure error details were returned, not necessarily successful reconciliation.
	// Written by: AzureDeploymentStackDesires
	Error *armdeploymentstacks.ErrorDetail `json:"error,omitempty"`
	// Conditions summarize this outcome: SuccessfullyApplied means Apply completed,
	// SuccessfullyDeleted means Delete confirmed absence, and Degraded reports an
	// execution failure. Invalid intent is not degraded. Consumers must also match
	// ObservedSpecHash to their intent. When the effective reconcile behavior does not
	// allow the desired action, the desired condition is False with reason
	// BlockedByReconcileBehavior (the stack is still observed and recorded in Stack), or
	// ReconcileSuspended when the behavior is Suspended (Azure is not called). Neither is
	// degraded.
	// Written by: AzureDeploymentStackDesires
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// ReconcileBehavior is the effective behavior of the reconciliation of the stack by the
	// AzureDeploymentStackDesires controller: the stricter of Spec.ReconcileBehavior and
	// Spec.AdminOverrides.ReconcileBehavior. Values that fail validation are reported as
	// Suspended, because the controller does not process a desire whose intent is invalid.
	// Nil means it has not been recorded yet.
	// Written by: AzureDeploymentStackDesires
	ReconcileBehavior *DeploymentStackDesireReconcileBehavior `json:"reconcileBehavior,omitempty"`
	// SubmittedBypassStackOutOfSyncError is the BypassStackOutOfSyncError value sent to Azure on
	// the latest Apply or Delete submission: Spec.AdminOverrides.ByPassOutOfSyncError when set,
	// and otherwise Spec.Stack.Properties.BypassStackOutOfSyncError. Nil means that submission
	// sent no value, so Azure applied its default, or that no submission has been recorded.
	// It is kept until the next submission. Azure does not return this flag in the stack it
	// reports, so Stack does not carry it.
	// Written by: AzureDeploymentStackDesires
	SubmittedBypassStackOutOfSyncError *bool `json:"submittedBypassStackOutOfSyncError,omitempty"`
}

// DeepCopyInto copies the spec, including arbitrary JSON in the Azure SDK stack.
// The receiver must be non-nil. Stack data must be JSON-serializable for persistence.
func (in *DeploymentStackDesireSpec) DeepCopyInto(out *DeploymentStackDesireSpec) {
	*out = *in
	out.TargetResourceID = coreapi.DeepCopyResourceID(in.TargetResourceID)
	in.Authentication.DeepCopyInto(&out.Authentication)
	out.Stack = deepCopyDeploymentStackDesireSDKValue(in.Stack)
	in.AdminOverrides.DeepCopyInto(&out.AdminOverrides)
}

// DeepCopyInto copies the admin overrides without aliasing their optional values.
// The receiver must be non-nil.
func (in *DeploymentStackDesireAdminOverrides) DeepCopyInto(out *DeploymentStackDesireAdminOverrides) {
	*out = *in
	if in.ReconcileBehavior != nil {
		out.ReconcileBehavior = new(DeploymentStackDesireReconcileBehavior)
		*out.ReconcileBehavior = *in.ReconcileBehavior
	}
	if in.ByPassOutOfSyncError != nil {
		out.ByPassOutOfSyncError = new(bool)
		*out.ByPassOutOfSyncError = *in.ByPassOutOfSyncError
	}
}

// DeepCopyInto copies the status, including arbitrary JSON in Azure SDK outcomes.
// The receiver must be non-nil. SDK outcomes must be JSON-serializable, as required
// for persistence; invalid in-memory outcomes panic rather than alias mutable data.
func (in *DeploymentStackDesireStatus) DeepCopyInto(out *DeploymentStackDesireStatus) {
	*out = *in
	out.ObservedAt = in.ObservedAt.DeepCopy()
	out.Stack = deepCopyDeploymentStackDesireSDKValue(in.Stack)
	out.Error = deepCopyDeploymentStackDesireSDKValue(in.Error)
	if in.Conditions != nil {
		out.Conditions = make([]metav1.Condition, len(in.Conditions))
		for i := range in.Conditions {
			in.Conditions[i].DeepCopyInto(&out.Conditions[i])
		}
	}
	if in.ReconcileBehavior != nil {
		out.ReconcileBehavior = new(DeploymentStackDesireReconcileBehavior)
		*out.ReconcileBehavior = *in.ReconcileBehavior
	}
	if in.SubmittedBypassStackOutOfSyncError != nil {
		out.SubmittedBypassStackOutOfSyncError = new(bool)
		*out.SubmittedBypassStackOutOfSyncError = *in.SubmittedBypassStackOutOfSyncError
	}
}

// Use the SDK's JSON codecs to copy nested pointers and arbitrary template, output,
// and error data with the same representation used by Cosmos persistence.
func deepCopyDeploymentStackDesireSDKValue[T any](in *T) *T {
	if in == nil {
		return nil
	}
	data, err := json.Marshal(in)
	if err != nil {
		panic(fmt.Errorf("marshal deployment stack desire SDK value for deep copy: %w", err))
	}
	out := new(T)
	if err := json.Unmarshal(data, out); err != nil {
		panic(fmt.Errorf("unmarshal deployment stack desire SDK value for deep copy: %w", err))
	}
	return out
}

var (
	_ runtime.Object            = &DeploymentStackDesire{}
	_ metav1.ObjectMetaAccessor = &DeploymentStackDesire{}
)

func (o *DeploymentStackDesire) GetObjectKind() schema.ObjectKind { return schema.EmptyObjectKind }

func (o *DeploymentStackDesire) GetObjectMeta() metav1.Object {
	om := &metav1.ObjectMeta{ResourceVersion: strconv.FormatInt(o.InstanceVersion, 10)}
	if o.ResourceID != nil {
		om.Name = strings.ToLower(o.ResourceID.String())
	}
	return om
}

// DeploymentStackDesireList is compatible with Kubernetes informer machinery.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type DeploymentStackDesireList struct {
	// TypeMeta identifies the API type of this list.
	// Written by: DeploymentStackDesire informer list/watch
	metav1.TypeMeta `json:",inline"`
	// ListMeta carries list resource version and pagination metadata.
	// Written by: DeploymentStackDesire informer list/watch
	metav1.ListMeta `json:"metadata,omitempty"`
	// Items contains the stack desires returned by the list operation.
	// Written by: DeploymentStackDesire informer list/watch
	Items []DeploymentStackDesire `json:"items"`
}
