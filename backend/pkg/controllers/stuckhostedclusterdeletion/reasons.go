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

package stuckhostedclusterdeletion

// Condition types are part of the Fleet API. Reasons describe this
// controller's current observations and are deliberately local to it.
const (
	reasonAwaitingExecutor              = "AwaitingExecutor"
	reasonExecutionInProgress           = "ExecutionInProgress"
	reasonExecutionPaused               = "ExecutionPausedByOwnership"
	reasonExecutionObservationMismatch  = "ExecutionObservationMismatch"
	reasonExecutionHandoffFailed        = "ExecutionHandoffFailed"
	reasonObservationPending            = "ObservationPending"
	reasonDwellNotElapsed               = "DwellNotElapsed"
	reasonNoErrors                      = "NoErrors"
	reasonNamespaceAbsent               = "NamespaceAbsent"
	reasonNamespaceNotTerminating       = "NamespaceNotTerminating"
	reasonHostedClusterLive             = "HostedClusterLive"
	reasonHostedClusterIdentityMismatch = "HostedClusterIdentityMismatch"
	reasonNamespaceIdentityMismatch     = "NamespaceIdentityMismatch"
	reasonNamespaceUIDChanged           = "NamespaceUIDChanged"
	reasonClusterRecordPresent          = "ClusterRecordPresent"
	reasonActiveDesirePresent           = "ActiveDesirePresent"
	reasonOwnershipCheckFailed          = "OwnershipCheckFailed"
	reasonObservationFailed             = "ObservationFailed"
)
