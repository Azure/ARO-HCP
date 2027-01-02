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

// ClusterValidationFailureTimeout is the grace period for both a failing
// validation and any evidence used to attribute that failure. A validation
// can fail before the overall create deadline. Reaching that deadline does
// not shorten the evidence required to attribute a newly missing grant.
const ClusterValidationFailureTimeout = 10 * time.Minute

type OperationState struct {
	// Source is a name that identifies the source of the operation state.
	Source            string                    `json:"source"`
	ProvisioningState coreapi.ProvisioningState `json:"provisioningState"`
	Message           string                    `json:"message"`

	// CloudErrorCode defaults to InternalServerError for non-successful states.
	CloudErrorCode string `json:"cloudErrorCode"`

	// Error is the customer-safe error for a failed operation
	Error        *coreapi.CloudErrorBody `json:"error,omitempty"`
	FailureCause FailureCause            `json:"-"`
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
// InternalServerError; equal priorities keep the first code.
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
	failed := NewFailedOperationState(code, DeadlineExceededMessage(message, detail), nil)
	// Incomplete observations cannot justify customer attribution. Retain a
	// confirmed service failure even when another check could not run.
	if state != nil && state.ProvisioningState == coreapi.ProvisioningStateFailed && state.FailureCause.isServiceFailure() {
		failed.FailureCause = state.FailureCause
	}
	return failed, nil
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
		failed := NewFailedOperationState(code, message, operationError)
		failed.FailureCause = mergedFailureCause(states)
		return failed, nil
	}
	return NewOperationState(worstProvisioningState, message).WithCloudErrorCode(code), nil
}
