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

package operationutils

import (
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/validationutils"
)

// FailureCause is evidence from a status calculator, independent of the
// customer-facing error code selected for the operation.
type FailureCause uint8

const (
	FailureUnknown FailureCause = iota
	FailureMissingRequiredPermissions
	FailurePlacementCapacity
)

const failureMappingVersion = 1

func classifyFailure(op *coreapi.Operation, cluster *coreapi.Cluster, cause FailureCause) *coreapi.OperationFailure {
	failure := &coreapi.OperationFailure{
		Class:          coreapi.OperationFailureClassUnknown,
		Reason:         "Unclassified",
		MappingVersion: failureMappingVersion,
	}
	// Only Cluster Create has mappings. A missing cluster also means the
	// transaction could not confirm that the operation still owns it.
	if cluster == nil || op.Request != coreapi.OperationRequestCreate {
		return failure
	}
	switch cause {
	case FailurePlacementCapacity:
		failure.Class = coreapi.OperationFailureClassService
		failure.Reason = "CapacityUnavailable"
		failure.Source = "placement"
	case FailureMissingRequiredPermissions:
		failure.Class = coreapi.OperationFailureClassCustomer
		failure.Reason = validationutils.MissingRequiredPermissions
		failure.Source = validationutils.ControlPlanePermissionsValidationName
	}
	return failure
}

func (c FailureCause) isServiceFailure() bool {
	return c == FailurePlacementCapacity
}

// Only failures contributing to the terminal state participate. A service
// fault wins, and a customer cause cannot mask a separate unexplained failure.
func mergedFailureCause(states []*OperationState) FailureCause {
	cause := states[0].FailureCause
	for _, state := range states {
		if state.ProvisioningState != coreapi.ProvisioningStateFailed {
			break
		}
		if state.FailureCause.isServiceFailure() {
			return state.FailureCause
		}
		if state.FailureCause != cause {
			cause = FailureUnknown
		}
	}
	return cause
}

// CapacityShortageConfirmed reports whether the cluster is unplaced because
// placement found no capacity.
func CapacityShortageConfirmed(serviceProviderCluster *coreapi.ServiceProviderCluster) bool {
	placement := serviceProviderCluster.Status.Placement
	if serviceProviderCluster.Spec.ManagementClusterResourceID != nil || placement == nil {
		return false
	}
	condition := meta.FindStatusCondition(placement.Conditions, coreapi.CapacityAvailableConditionType)
	return condition != nil && condition.Status == metav1.ConditionFalse &&
		(condition.Reason == coreapi.CapacityReasonInsufficientCapacity || condition.Reason == coreapi.CapacityReasonNoEligibleManagementCluster)
}

// OnlyPermissionsBlocking reports whether missing permissions are the only known
// blocker. Placement doesn't wait for validations and stays non-terminal until the
// create deadline, so an unplaced cluster has a second blocker even if placement
// recorded no reason. Another failing validation counts too, even if it is too
// recent to fail the operation.
func OnlyPermissionsBlocking(serviceProviderCluster *coreapi.ServiceProviderCluster) bool {
	if serviceProviderCluster.Spec.ManagementClusterResourceID == nil {
		return false
	}
	blocked := false
	for _, condition := range serviceProviderCluster.Status.Validations {
		if condition.Status == metav1.ConditionTrue {
			continue
		}
		if condition.Type != validationutils.ControlPlanePermissionsValidationName || condition.Status != metav1.ConditionFalse || condition.Reason != validationutils.MissingRequiredPermissions {
			return false
		}
		blocked = true
	}
	return blocked
}

// routeTableJoinMissingThroughout reports whether the join grant is the only missing
// permission, has been missing for the whole grace period and was confirmed missing
// recently, since checks stop while the backend is down. A cluster has a single
// create, so the condition can't be left over from an earlier one.
func routeTableJoinMissingThroughout(serviceProviderCluster *coreapi.ServiceProviderCluster, now time.Time) bool {
	condition := meta.FindStatusCondition(serviceProviderCluster.Status.FailureAttributionConditions, coreapi.RouteTableJoinMissingConditionType)
	return condition != nil && condition.Status == metav1.ConditionTrue &&
		condition.Reason == coreapi.RouteTableJoinMissingReasonOnlyMissingPermission &&
		!condition.LastTransitionTime.IsZero() && now.Sub(condition.LastTransitionTime.Time) >= ClusterValidationFailureTimeout &&
		validationutils.RouteTableJoinRecentlyMissing(&serviceProviderCluster.Status, now)
}
