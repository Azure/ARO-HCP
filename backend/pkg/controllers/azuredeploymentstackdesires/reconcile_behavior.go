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

package azuredeploymentstackdesires

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	// reasonBlockedByReconcileBehavior is the condition reason recorded when the effective
	// reconcile behavior (ApplyBlocked or ObserveOnly) does not allow the desired stack
	// operation. The stack is still observed, and the observation is recorded in Status.Stack.
	reasonBlockedByReconcileBehavior = "BlockedByReconcileBehavior"
	// reasonReconcileSuspended is the condition reason recorded when the effective reconcile
	// behavior is Suspended. Azure is not called at all.
	reasonReconcileSuspended = "ReconcileSuspended"
)

// reconcileBehaviorAllowsAction reports whether the effective reconcile behavior allows the
// controller to submit action to Azure. Observing the stack is allowed by every behavior
// except Suspended.
func reconcileBehaviorAllowsAction(behavior azureresourcesapi.DeploymentStackDesireReconcileBehavior, action azureresourcesapi.DeploymentStackDesireActionType) bool {
	switch behavior {
	case azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted:
		return true
	case azureresourcesapi.DeploymentStackDesireReconcileBehaviorApplyBlocked:
		return action == azureresourcesapi.DeploymentStackDesireActionTypeDelete
	default:
		// ObserveOnly, Suspended, and anything unknown never mutate Azure.
		return false
	}
}

// isTerminalProvisioningState reports whether state is a terminal deployment stack
// provisioning state.
func isTerminalProvisioningState(state armdeploymentstacks.DeploymentStackProvisioningState) bool {
	return state == armdeploymentstacks.DeploymentStackProvisioningStateSucceeded ||
		state == armdeploymentstacks.DeploymentStackProvisioningStateFailed ||
		state == armdeploymentstacks.DeploymentStackProvisioningStateCanceled
}

// deploymentStackSettled reports whether an observed stack is not changing on its own: it is
// absent, or its provisioning state is terminal.
func deploymentStackSettled(stack *armdeploymentstacks.DeploymentStack) bool {
	if stack == nil {
		return true
	}
	properties := ptr.Deref(stack.Properties, armdeploymentstacks.DeploymentStackProperties{})
	return isTerminalProvisioningState(ptr.Deref(properties.ProvisioningState, ""))
}

// blockedObservationSettled reports whether condition records a blocked operation whose
// observed stack was settled. Like a successful outcome, such an observation only needs to be
// refreshed after the reconcile cooldown.
func blockedObservationSettled(status azureresourcesapi.DeploymentStackDesireStatus, condition *metav1.Condition) bool {
	return condition != nil && condition.Reason == reasonBlockedByReconcileBehavior && deploymentStackSettled(status.Stack)
}

// recordedOutcomeRestricted reports whether status was recorded while a restricted reconcile
// behavior applied. Such a status never records a submission of ours, so the Azure operation it
// observed must not be associated with a recorded Apply after the restriction is lifted.
func recordedOutcomeRestricted(status azureresourcesapi.DeploymentStackDesireStatus) bool {
	for _, condition := range status.Conditions {
		if condition.Reason == reasonBlockedByReconcileBehavior || condition.Reason == reasonReconcileSuspended {
			return true
		}
	}
	return false
}

// decideBlockedAction records the observation of a desire whose desired action the effective
// reconcile behavior does not allow. It never submits anything to Azure. A Delete intent whose
// stack is already absent is still confirmed, because observing absence is only a read.
func decideBlockedAction(ctx context.Context, desire *azureresourcesapi.DeploymentStackDesire, hash, conditionType string, behavior azureresourcesapi.DeploymentStackDesireReconcileBehavior, stack *armdeploymentstacks.DeploymentStack, now time.Time) decision {
	logger := utils.LoggerFromContext(ctx)
	var status azureresourcesapi.DeploymentStackDesireStatus
	if stack == nil && desire.Spec.Action == azureresourcesapi.DeploymentStackDesireActionTypeDelete {
		status = deploymentStackDesireStatusForStackAbsent(hash, metav1.NewTime(now))
	} else {
		status = deploymentStackDesireStatusForBlockedAction(hash, conditionType, behavior, desire.Spec.Action, stack)
		status.ObservedAt = ptr.To(metav1.NewTime(now))
	}
	if normalized := changedObservationStatus(desire.Status, status, now); normalized != nil {
		logger.Info("Observed the deployment stack; the stack operation is not submitted because of the reconcile behavior",
			"reconcileBehavior", behavior, "action", desire.Spec.Action, "reason", status.Conditions[0].Reason, "desiredSpecHash", hash)
		return decision{kind: decisionKindUpdateDesireStatus, status: normalized}
	}
	if !deploymentStackSettled(stack) {
		// Keep observing an operation that is still running in Azure.
		return decision{kind: decisionKindNoOp, requeue: pendingInterval}
	}
	return decision{kind: decisionKindNoOp}
}

// deploymentStackDesireStatusForSuspension builds the status of a desire whose effective
// reconcile behavior is Suspended. Nothing is observed, so no stack or error is recorded.
func deploymentStackDesireStatusForSuspension(hash, conditionType string) azureresourcesapi.DeploymentStackDesireStatus {
	const message = "Reconciliation is suspended by the Suspended reconcile behavior; Azure is not called"
	return azureresourcesapi.DeploymentStackDesireStatus{ObservedSpecHash: hash, Conditions: []metav1.Condition{
		{Type: conditionType, Status: metav1.ConditionFalse, Reason: reasonReconcileSuspended, Message: message},
		{Type: azureresourcesapi.DeploymentStackDesireConditionTypeDegraded, Status: metav1.ConditionFalse, Reason: reasonReconcileSuspended, Message: message},
	}}
}

// deploymentStackDesireStatusForBlockedAction builds the status of a desire whose desired
// action the effective reconcile behavior does not allow. The observed stack (nil when absent)
// is recorded so the observation is visible.
func deploymentStackDesireStatusForBlockedAction(hash, conditionType string, behavior azureresourcesapi.DeploymentStackDesireReconcileBehavior, action azureresourcesapi.DeploymentStackDesireActionType, stack *armdeploymentstacks.DeploymentStack) azureresourcesapi.DeploymentStackDesireStatus {
	observed := "the deployment stack is absent"
	if stack != nil {
		properties := ptr.Deref(stack.Properties, armdeploymentstacks.DeploymentStackProperties{})
		observed = fmt.Sprintf("the deployment stack provisioning state is %q", ptr.Deref(properties.ProvisioningState, ""))
	}
	message := fmt.Sprintf("The %s action is blocked by the %s reconcile behavior; %s", action, behavior, observed)
	return azureresourcesapi.DeploymentStackDesireStatus{ObservedSpecHash: hash, Stack: stack, Conditions: []metav1.Condition{
		{Type: conditionType, Status: metav1.ConditionFalse, Reason: reasonBlockedByReconcileBehavior, Message: message},
		{Type: azureresourcesapi.DeploymentStackDesireConditionTypeDegraded, Status: metav1.ConditionFalse, Reason: reasonBlockedByReconcileBehavior, Message: message},
	}}
}

// deploymentStackDesireStatusForStackAbsent builds the status confirming that the deployment
// stack is absent, which satisfies a Delete intent. Observing absence is a read, so it is
// allowed by every reconcile behavior that observes.
func deploymentStackDesireStatusForStackAbsent(hash string, now metav1.Time) azureresourcesapi.DeploymentStackDesireStatus {
	return azureresourcesapi.DeploymentStackDesireStatus{ObservedSpecHash: hash, ObservedAt: &now, Conditions: []metav1.Condition{
		{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyDeleted, Status: metav1.ConditionTrue, Reason: "StackAbsent", Message: "The deployment stack is absent"},
		{Type: azureresourcesapi.DeploymentStackDesireConditionTypeDegraded, Status: metav1.ConditionFalse, Reason: "AsExpected", Message: "No stack execution error"},
	}}
}
