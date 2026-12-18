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
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

// DesiredVersionResolutionTimeout allows assignment controllers two informer
// relist intervals to resolve the customer's requested version.
const DesiredVersionResolutionTimeout = 129 * time.Second

type OperationState struct {
	// Source is a name that identifies the source of the operation state.
	Source            string                    `json:"source"`
	ProvisioningState coreapi.ProvisioningState `json:"provisioningState"`
	Message           string                    `json:"message"`

	// CloudErrorCode defaults to InternalServerError for non-successful states.
	CloudErrorCode string `json:"cloudErrorCode"`

	// Error is the customer-safe error for a failed operation
	Error *coreapi.CloudErrorBody `json:"error,omitempty"`
}

// WithSource sets the source of the operation state.
func (s *OperationState) WithSource(source string) *OperationState {
	s.Source = source
	return s
}

// WithCloudErrorCode sets the error code when a more specific classification is available.
func (s *OperationState) WithCloudErrorCode(code string) *OperationState {
	if code != "" {
		s.CloudErrorCode = code
	}
	return s
}

// NewOperationState creates a new operation state with the given provisioning state and message, without a source.
func NewOperationState(provisioningState coreapi.ProvisioningState, message string) *OperationState {
	code := ""
	if provisioningState != coreapi.ProvisioningStateSucceeded {
		code = coreapi.CloudErrorCodeInternalServerError
	}
	return &OperationState{
		ProvisioningState: provisioningState,
		Message:           message,
		CloudErrorCode:    code,
	}
}

// NewFailedOperationState creates a failed operation state with an explicit code,
// diagnostic message and optional customer-safe error. An empty code defaults to
// InternalServerError.
func NewFailedOperationState(code, message string, operationError *coreapi.CloudErrorBody) *OperationState {
	state := NewOperationState(coreapi.ProvisioningStateFailed, message).WithCloudErrorCode(code)
	state.Error = operationError
	return state
}

// PickWorstCloudErrorCode selects a code from states matching provisioningState.
// Invalid* codes rank worst, followed by other codes, then InternalServerError.
// Successful states have no error code. Otherwise, missing codes default to
// InternalServerError; equal priorities keep the first code in slice order.
//
// That last clause couples this function to source ranking. Callers that sort
// with CompareOperationState first -- SummarizeOperationStates does -- resolve
// ties between equal-priority codes in favour of the higher-ranked source.
// Editing sourceDiagnosticOrder can therefore change the reported code, not
// just the order of the merged message, and that code is both customer-visible
// and emitted as telemetry. Codes of unequal priority are unaffected.
func PickWorstCloudErrorCode(states []*OperationState, provisioningState coreapi.ProvisioningState) string {
	if provisioningState == coreapi.ProvisioningStateSucceeded {
		return ""
	}
	code := coreapi.CloudErrorCodeInternalServerError
	for _, state := range states {
		if state.ProvisioningState != provisioningState || state.CloudErrorCode == "" {
			continue
		}
		if cloudErrorCodePriority(state.CloudErrorCode) < cloudErrorCodePriority(code) {
			code = state.CloudErrorCode
		}
	}
	return code
}

func cloudErrorCodePriority(code string) int {
	switch {
	case strings.HasPrefix(code, "Invalid"):
		return 0
	case code == coreapi.CloudErrorCodeInternalServerError:
		return 2
	default:
		return 1
	}
}

// provisioningStatePriority is a logical merge order that decides what the most important state to return is.
// For instance, if one check is succeeded, one is failed, and one is accepted, then failed is the most
// reasonable state for the operation.
var provisioningStatePriority = map[coreapi.ProvisioningState]int{
	"":                                      -1, // causes an error
	coreapi.ProvisioningStateFailed:         0,
	coreapi.ProvisioningStateCanceled:       10,
	coreapi.ProvisioningStateDeleting:       20,
	coreapi.ProvisioningStateProvisioning:   30,
	coreapi.ProvisioningStateAwaitingSecret: 35,
	coreapi.ProvisioningStateUpdating:       40,
	coreapi.ProvisioningStateAccepted:       50,
	coreapi.ProvisioningStateSucceeded:      100,
}

// sourceDiagnosticOrder lists status sources from most to least diagnostic, and
// is the order their messages appear in a merged operation message.
//
// When an operation stalls, most checks report that they are still waiting. Only
// a few of them explain *why*: the rest are describing state that is simply
// derived from the blocked step and could not possibly be populated yet. Sorting
// the merged message alphabetically (the previous behaviour) buried the
// explanation behind the consequences, so a stalled create surfaced to ARM as
// "[cosmosCluster] .api.url is empty; ..." with the actual blocker
// ("[clusterServiceClusterStatus] cluster service is pending") fifth in the
// list. That repeatedly sent triage to the wrong component.
//
// The tiers below are ordered by how close a source sits to a root cause:
//
//  1. Gates that must clear before provisioning can even be attempted:
//     admission, placement, and the preconditions the Cluster Service create
//     controller enforces before it will POST (see SyncOnce in
//     backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go).
//     While one of these is unsatisfied nothing downstream can start, so it is
//     always the whole story. Critically, Cluster Service is never called at
//     all, so clusterServiceClusterStatus reports "cluster service has not been
//     successfully created" — a consequence that would bury the real blocker if
//     it sorted first.
//  2. The external systems that do the provisioning work, Cluster Service
//     before HyperShift because CS provisioning precedes HyperShift
//     convergence. CS state is also what tells a reader whether HyperShift is
//     even worth looking at yet.
//  3. Work that the above drive but that can independently lag or fail, so it
//     is worth reporting but is rarely the first thing to check. Note that
//     roleAssignments belongs here and not in tier 1: it reports on the
//     cluster's own role assignments, which are not a Cluster Service creation
//     precondition. The similarly named mock-FPA precondition in that
//     controller reads a separate DeploymentStackDesire and has no status
//     source of its own.
//  4. State mirrored from a healthy control plane. These are pure consequences:
//     they cannot be satisfied before the tiers above are, and on their own
//     they say nothing about what went wrong.
//
// Sources absent from this list sort after every listed source. Adding a source
// without ranking it is therefore safe, but prefer to place it.
var sourceDiagnosticOrder = []string{
	// 1. gates that block provisioning from starting, in pipeline order
	"clusterValidation",
	"diskEncryptionSetPermissionsValidation",
	"placement",
	"controlPlaneDesiredVersionResolution",
	"nodePoolDesiredVersionResolution",
	"dataPlaneOIDCFederation",

	// 2. the provisioning systems themselves
	"clusterServiceClusterStatus",
	"clusterServiceClusterSpec",
	"clusterServiceNodePoolStatus",
	"clusterServiceNodePoolSpec",
	"clusterServiceExternalAuthSpec",
	"externalAuthClusterServiceCreate",
	"clusterServiceDeletion",
	"clusterServiceStatus",
	"hypershiftHostedCluster",
	"hostedCluster",
	"hypershiftNodePool",
	"hypershiftHostedClusterExternalAuth",
	"hypershiftControlPlaneClusterAutoscaler",

	// 3. driven by the above, but can lag independently
	"roleAssignments",
	"descendantResources",
	"resourceTeardown",

	// 4. state mirrored from a healthy control plane
	"cosmosCluster",
	"servingCABundle",
	"tlsCertificates",
	"defaultIngressServingCertificate",
}

// sourceDiagnosticRank indexes sourceDiagnosticOrder for lookup.
var sourceDiagnosticRank = func() map[string]int {
	ranks := make(map[string]int, len(sourceDiagnosticOrder))
	for rank, source := range sourceDiagnosticOrder {
		ranks[source] = rank
	}
	return ranks
}()

// diagnosticRank reports how informative a source is about a stalled operation,
// lower being more informative. Unranked sources sort after every ranked one.
func diagnosticRank(source string) int {
	if rank, ok := sourceDiagnosticRank[source]; ok {
		return rank
	}
	return len(sourceDiagnosticOrder)
}

// IsSourceRanked reports whether a status source has been placed in
// sourceDiagnosticOrder. An unranked source still works, it just reports last
// in a merged message, which is wrong for anything that explains a stall.
// Operation packages assert this over their registered sources so that a new
// check cannot silently end up at the bottom.
func IsSourceRanked(source string) bool {
	_, ok := sourceDiagnosticRank[source]
	return ok
}

func CompareOperationState(lhs, rhs *OperationState) int {
	if lhs == nil && rhs == nil {
		return 0
	}
	if lhs == nil {
		return -1
	}
	if rhs == nil {
		return 1
	}

	if provisioningStatePriority[lhs.ProvisioningState] < provisioningStatePriority[rhs.ProvisioningState] {
		return -1
	}
	if provisioningStatePriority[lhs.ProvisioningState] > provisioningStatePriority[rhs.ProvisioningState] {
		return 1
	}
	// Within one provisioning state, lead with the source most likely to explain
	// the operation's current state. Message order is the fallback so that
	// equally ranked sources stay deterministic.
	if lhsRank, rhsRank := diagnosticRank(lhs.Source), diagnosticRank(rhs.Source); lhsRank != rhsRank {
		return cmp.Compare(lhsRank, rhsRank)
	}
	return strings.Compare(lhs.Message, rhs.Message)
}

// DeadlineExceededMessage returns deadlineSentence, appending remainingChecks
// when it is non-empty.
func DeadlineExceededMessage(deadlineSentence, remainingChecks string) string {
	if remainingChecks == "" {
		return deadlineSentence
	}
	return deadlineSentence + "; " + remainingChecks
}

// SummarizeOperationStates retains successfully observed state even when another
// observation failed. Callers may use those diagnostics if monitoring expires.
func SummarizeOperationStates(states []*OperationState, observationErrors ...error) (*OperationState, error) {
	observationErr := errors.Join(observationErrors...)
	if len(states) == 0 {
		return nil, errors.Join(observationErr, errors.New("no operation states"))
	}
	slices.SortStableFunc(states, CompareOperationState)
	if states[0] == nil {
		return nil, errors.Join(observationErr, errors.New("nil operation state"))
	}
	state, err := PickWorstOperationState(states)
	return state, errors.Join(observationErr, err)
}

// ApplyOperationDeadline uses the observations already collected for normal
// monitoring. Fully observed terminal outcomes win; observation errors remain
// retryable before expiry but cannot prevent a timeout afterwards.
// Whnen the state is non terminal and the deadline has not yet been reached we return the state and observationErr as the error.
func ApplyOperationDeadline(state *OperationState, observationErr error, deadline *metav1.Time, now time.Time, message string) (*OperationState, error) {
	if observationErr == nil && state != nil && state.ProvisioningState.IsTerminal() {
		return state, nil
	}
	if deadline == nil || !now.After(deadline.Time) {
		return state, observationErr
	}
	detail := ""
	code := coreapi.CloudErrorCodeDeadlineExceeded
	if state != nil {
		detail = state.Message
		if state.CloudErrorCode != "" && state.CloudErrorCode != coreapi.CloudErrorCodeInternalServerError {
			code = state.CloudErrorCode
		}
	}
	if observationErr != nil {
		// Reconcile errors can contain internal implementation details. Do not
		// expose their raw text in the ARM error.
		detail = DeadlineExceededMessage("Some operation states could not be determined", detail)
	}
	return NewFailedOperationState(code, DeadlineExceededMessage(message, detail), nil), nil
}

// PickWorstOperationState expects states pre-sorted and returns the worst state with merged messages.
//
// Only sources that report an actual message are included in the merged message: a source tied
// for the worst provisioning state with no message of its own has nothing blocking to report (e.g.
// it is simply still in progress), so it is omitted rather than rendered as a confusing "<no_message>"
// placeholder that reads like an error.
//
// Customer-safe errors from failed states are collected independently of their messages.
// No errors yields nil; one retains its message and details; multiple are wrapped
// in a combined error with the original errors in Details. The resulting error
// uses the worst code from all states with the selected provisioning state.
func PickWorstOperationState(states []*OperationState) (*OperationState, error) {
	if len(states) == 0 {
		return nil, errors.New("no operation states")
	}
	worstProvisioningState := states[0].ProvisioningState
	if len(worstProvisioningState) == 0 {
		return nil, errors.New("empty provisioning state")
	}
	var messageParts []string
	var operationErrors []coreapi.CloudErrorBody
	for _, s := range states {
		if s.ProvisioningState != worstProvisioningState {
			break
		}
		if s.Error != nil {
			operationErrors = append(operationErrors, *s.Error)
		}
		if s.Message == "" {
			continue
		}
		currentSource := "<no_source>"
		if s.Source != "" {
			currentSource = s.Source
		}
		messageParts = append(messageParts, fmt.Sprintf("[%s] %s", currentSource, s.Message))
	}
	message := strings.Join(messageParts, "; ")
	code := PickWorstCloudErrorCode(states, worstProvisioningState)
	if worstProvisioningState == coreapi.ProvisioningStateFailed {
		operationError := coreapi.NewCloudErrorBodyFromSlice(operationErrors, "Operation failed due to multiple errors")
		if operationError != nil {
			operationError.Code = code
		}
		return NewFailedOperationState(code, message, operationError), nil
	}
	return NewOperationState(worstProvisioningState, message).WithCloudErrorCode(code), nil
}
