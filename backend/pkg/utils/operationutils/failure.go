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

func (w StatusWriter) classifyFailure(op *coreapi.Operation, cluster *coreapi.Cluster, cause FailureCause) *coreapi.OperationFailure {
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
		if w.PermissionEvidence.Confirmed(op, cluster, ClusterValidationFailureTimeout) {
			failure.Class = coreapi.OperationFailureClassCustomer
			failure.Reason = validationutils.MissingRequiredPermissions
			failure.Source = validationutils.ControlPlanePermissionsValidationName
		}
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
