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

package framework

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

func conflictError(code string) error {
	return &azcore.ResponseError{StatusCode: http.StatusConflict, ErrorCode: code}
}

func TestIsInFlightProvisioningState(t *testing.T) {
	for state, want := range map[string]bool{
		"":               false,
		"Accepted":       true,
		"provisioning":   true,
		"Updating":       true,
		"Succeeded":      false,
		"Failed":         false,
		"Canceled":       false,
		"Deleting":       false,
		"AwaitingSecret": false,
	} {
		if got := isInFlightProvisioningState(state); got != want {
			t.Errorf("isInFlightProvisioningState(%q) = %v, want %v", state, got, want)
		}
	}
}

func TestIsDeploymentActiveError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "non-Azure error", err: errors.New("boom"), want: false},
		{name: "409 DeploymentActive", err: conflictError("DeploymentActive"), want: true},
		{name: "wrapped 409 DeploymentActive", err: fmt.Errorf("outer: %w", conflictError("DeploymentActive")), want: true},
		{name: "409 other code", err: conflictError("Conflict"), want: false},
		{name: "400 DeploymentActive", err: &azcore.ResponseError{StatusCode: http.StatusBadRequest, ErrorCode: "DeploymentActive"}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDeploymentActiveError(tc.err); got != tc.want {
				t.Errorf("isDeploymentActiveError() = %v, want %v", got, tc.want)
			}
		})
	}
}

type fakeResource struct {
	Name string
}

// sequenceGetter returns the given states in order, repeating the last one.
func sequenceGetter(states ...string) (func(context.Context) (fakeResource, string, error), *int) {
	calls := 0
	return func(context.Context) (fakeResource, string, error) {
		state := states[len(states)-1]
		if calls < len(states) {
			state = states[calls]
		}
		calls++
		return fakeResource{Name: "np-1"}, state, nil
	}, &calls
}

// attemptTracker returns a tracker as requestAttemptTrackerPolicy would leave
// it after attempts tries, where outcomeUnknown says whether any of them ended
// without a definitive answer from the service.
func attemptTracker(attempts int32, outcomeUnknown bool) *requestAttemptTracker {
	tracker := &requestAttemptTracker{}
	tracker.attempts.Store(attempts)
	tracker.outcomeUnknown.Store(outcomeUnknown)
	return tracker
}

func TestResumeInFlightCreateReturnsOriginalError(t *testing.T) {
	notFound := &azcore.ResponseError{StatusCode: http.StatusNotFound}
	tests := []struct {
		name      string
		createErr error
		attempts  *requestAttemptTracker
		state     string
		getErr    error
		wantGets  int
	}{
		{name: "not a conflict", createErr: &azcore.ResponseError{StatusCode: http.StatusServiceUnavailable}, attempts: attemptTracker(2, true), state: "Provisioning", wantGets: 0},
		{name: "conflict on the first attempt", createErr: conflictError("Conflict"), attempts: attemptTracker(1, false), state: "Provisioning", wantGets: 0},
		{name: "conflict after a definitively rejected attempt", createErr: conflictError("Conflict"), attempts: attemptTracker(2, false), state: "Provisioning", wantGets: 0},
		{name: "resource cannot be read", createErr: conflictError("Conflict"), attempts: attemptTracker(2, true), getErr: notFound, wantGets: 1},
		{name: "resource already succeeded", createErr: conflictError("Conflict"), attempts: attemptTracker(2, true), state: "Succeeded", wantGets: 1},
		{name: "resource is deleting", createErr: conflictError("Conflict"), attempts: attemptTracker(2, true), state: "Deleting", wantGets: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gets := 0
			get := func(context.Context) (fakeResource, string, error) {
				gets++
				return fakeResource{}, tc.state, tc.getErr
			}
			poller, err := resumeInFlightCreate(context.Background(), tc.createErr, tc.attempts, "nodepool np-1", get)
			if poller != nil {
				t.Fatalf("resumeInFlightCreate() returned a poller, want nil")
			}
			if err != tc.createErr {
				t.Fatalf("resumeInFlightCreate() error = %v, want the original error %v", err, tc.createErr)
			}
			if gets != tc.wantGets {
				t.Errorf("get called %d times, want %d", gets, tc.wantGets)
			}
		})
	}
}

func TestResumeInFlightCreateWaitsForSuccess(t *testing.T) {
	get, calls := sequenceGetter("Provisioning", "Provisioning", "Succeeded")
	poller, err := resumeInFlightCreate(context.Background(), conflictError("Conflict"), attemptTracker(2, true), "nodepool np-1", get)
	if err != nil {
		t.Fatalf("resumeInFlightCreate() unexpected error: %v", err)
	}

	result, err := poller.PollUntilDone(context.Background(), &runtime.PollUntilDoneOptions{Frequency: time.Second})
	if err != nil {
		t.Fatalf("PollUntilDone() unexpected error: %v", err)
	}
	if result.Name != "np-1" {
		t.Errorf("PollUntilDone() result = %+v, want the resource returned by get", result)
	}
	if *calls != 3 {
		t.Errorf("get called %d times, want 3 (conflict check plus two polls)", *calls)
	}
	if !poller.Done() {
		t.Errorf("poller.Done() = false after PollUntilDone returned")
	}
}

func TestResumeInFlightCreateReportsFailure(t *testing.T) {
	createErr := conflictError("Conflict")
	get, _ := sequenceGetter("Accepted", "Failed")
	poller, err := resumeInFlightCreate(context.Background(), createErr, attemptTracker(2, true), "nodepool np-1", get)
	if err != nil {
		t.Fatalf("resumeInFlightCreate() unexpected error: %v", err)
	}

	_, err = poller.PollUntilDone(context.Background(), &runtime.PollUntilDoneOptions{Frequency: time.Second})
	if err == nil {
		t.Fatalf("PollUntilDone() error = nil, want an error for provisioning state Failed")
	}
	if !strings.Contains(err.Error(), `provisioning state "Failed"`) || !strings.Contains(err.Error(), "nodepool np-1") {
		t.Errorf("PollUntilDone() error = %q, want it to name the resource and the Failed state", err)
	}
	if !errors.Is(err, createErr) {
		t.Errorf("PollUntilDone() error does not wrap the original conflict")
	}
}

func TestResumeInFlightCreatePollReportsFailure(t *testing.T) {
	createErr := conflictError("Conflict")
	get, _ := sequenceGetter("Accepted", "Canceled")
	poller, err := resumeInFlightCreate(context.Background(), createErr, attemptTracker(2, true), "cluster c1", get)
	if err != nil {
		t.Fatalf("resumeInFlightCreate() unexpected error: %v", err)
	}

	// Callers that do not wait for completion only call Poll once.
	_, err = poller.Poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), `provisioning state "Canceled"`) {
		t.Fatalf("Poll() error = %v, want the Canceled terminal state", err)
	}
	if !errors.Is(err, createErr) {
		t.Errorf("Poll() error does not wrap the original conflict")
	}
	if !poller.Done() {
		t.Errorf("poller.Done() = false after a terminal state")
	}
	if _, err := poller.Result(context.Background()); err == nil {
		t.Errorf("Result() error = nil after a terminal failure")
	}
}

func TestWaitForActiveDeployment(t *testing.T) {
	t.Run("returns once the active deployment is terminal", func(t *testing.T) {
		err := waitForActiveDeployment(context.Background(), "deployment d1", "test conflict", func(context.Context) (string, error) {
			return "Failed", nil
		})
		if err != nil {
			t.Fatalf("waitForActiveDeployment() unexpected error: %v", err)
		}
	})

	t.Run("returns once the active deployment is gone", func(t *testing.T) {
		err := waitForActiveDeployment(context.Background(), "deployment d1", "test conflict", func(context.Context) (string, error) {
			return "", &azcore.ResponseError{StatusCode: http.StatusNotFound}
		})
		if err != nil {
			t.Fatalf("waitForActiveDeployment() unexpected error: %v", err)
		}
	})

	t.Run("gives up when the context ends", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		err := waitForActiveDeployment(ctx, "deployment d1", "test conflict", func(context.Context) (string, error) {
			return "Running", nil
		})
		if err == nil {
			t.Fatalf("waitForActiveDeployment() error = nil, want a timeout")
		}
		if !strings.Contains(err.Error(), `last provisioning state "Running"`) {
			t.Errorf("waitForActiveDeployment() error = %q, want it to report the last state", err)
		}
	})
}

// sendAttempts records a PUT's attempts against the tracker in ctx, as
// requestAttemptTrackerPolicy does for each try of a request.
func sendAttempts(ctx context.Context, result putResult) {
	if tracker, ok := ctx.Value(requestAttemptTrackerKey{}).(*requestAttemptTracker); ok {
		tracker.attempts.Add(result.attempts)
		if result.outcomeUnknown {
			tracker.outcomeUnknown.Store(true)
		}
	}
}

// putResult is the outcome of one deployment PUT: how many SDK attempts it
// took, whether any attempt ended with an unknown outcome (a 503, say), its
// error from the submit itself (nil when the PUT was accepted) and its error
// from waiting for the accepted deployment (nil for success).
type putResult struct {
	attempts       int32
	outcomeUnknown bool
	err            error
	waitErr        error
}

// deploymentFailedError builds the error the Azure SDK returns when an accepted
// deployment later fails, with ARM's real reply shape: the operation status GET
// answers 200, the envelope code is DeploymentFailed, details[].code is the
// generic "Conflict" and the provider's own error document is embedded as a
// JSON string inside details[].message.
func deploymentFailedError(t *testing.T, providerCode, providerMessage string) error {
	t.Helper()
	embedded, err := json.Marshal(map[string]any{
		"error": map[string]any{"code": providerCode, "message": providerMessage},
	})
	if err != nil {
		t.Fatalf("failed building the embedded provider error: %v", err)
	}
	body, err := json.Marshal(map[string]any{
		"status": "Failed",
		"error": map[string]any{
			"code":    "DeploymentFailed",
			"message": "At least one resource deployment operation failed. Please list deployment operations for details.",
			"details": []any{map[string]any{"code": "Conflict", "message": string(embedded)}},
		},
	})
	if err != nil {
		t.Fatalf("failed building the deployment error body: %v", err)
	}
	return &azcore.ResponseError{
		StatusCode: http.StatusOK,
		ErrorCode:  "DeploymentFailed",
		RawResponse: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(bytes.NewReader(body)),
		},
	}
}

func TestDeployWithResubmit(t *testing.T) {
	deploymentActive := conflictError("DeploymentActive")
	// AROSLSRE-1569: the re-sent PUT is accepted, both copies run, and the
	// loser's nested deployment is rejected because its twin is still running
	// under the same name. Unlike a rejected submit this only surfaces later,
	// from polling, inside a DeploymentFailed envelope.
	nestedDeploymentActive := deploymentFailedError(t, "DeploymentActive",
		"Unable to edit or replace deployment 'mi-abc': previous deployment from '1/1/2026 0:00:00 AM' is still active.")
	// A vault name Azure refused. This is not a self-collision, so it is
	// returned rather than resubmitted; CreateBicepTemplateAndWait retries it
	// under a different name. See ARO-30683.
	vaultAlreadyExists := deploymentFailedError(t, "VaultAlreadyExists",
		"The vault name 'cust-kv-wj6q6yhws5nsg' is already in use. Vault names are globally unique so it is possible that the name is already taken.")
	// A deployment that failed for a reason of its own, not a collision.
	templateInvalid := deploymentFailedError(t, "InvalidTemplateDeployment", "the template is not valid")
	succeeded := func(context.Context) (string, error) { return "Succeeded", nil }

	tests := []struct {
		name string
		// results[i] is the outcome of the i-th PUT; the last entry repeats.
		results     []putResult
		wantSubmits int
		wantSuccess bool
		wantErrText string
		wantPhase   deploymentPhase
	}{
		{
			name:        "resubmits after an SDK retry was rejected with DeploymentActive",
			results:     []putResult{{attempts: 2, outcomeUnknown: true, err: deploymentActive}, {attempts: 1}},
			wantSubmits: 2,
			wantSuccess: true,
		},
		{
			name:        "resubmits again when the resubmission is also retried into DeploymentActive",
			results:     []putResult{{attempts: 2, outcomeUnknown: true, err: deploymentActive}, {attempts: 2, outcomeUnknown: true, err: deploymentActive}, {attempts: 1}},
			wantSubmits: 3,
			wantSuccess: true,
		},
		{
			name:        "returns DeploymentActive on the first attempt without resubmitting",
			results:     []putResult{{attempts: 1, err: deploymentActive}},
			wantSubmits: 1,
			wantErrText: "DeploymentActive",
			wantPhase:   deploymentPhaseSubmit,
		},
		{
			name:        "returns DeploymentActive after a definitively rejected attempt without resubmitting",
			results:     []putResult{{attempts: 2, err: deploymentActive}},
			wantSubmits: 1,
			wantErrText: "DeploymentActive",
			wantPhase:   deploymentPhaseSubmit,
		},
		{
			name:        "returns other submit errors without resubmitting",
			results:     []putResult{{attempts: 2, outcomeUnknown: true, err: &azcore.ResponseError{StatusCode: http.StatusBadRequest, ErrorCode: "InvalidTemplate"}}},
			wantSubmits: 1,
			wantErrText: "InvalidTemplate",
			wantPhase:   deploymentPhaseSubmit,
		},
		{
			name:        "gives up after the maximum number of resubmissions",
			results:     []putResult{{attempts: 2, outcomeUnknown: true, err: deploymentActive}},
			wantSubmits: maxDeploymentResubmissions + 1,
			wantErrText: fmt.Sprintf("after %d resubmissions", maxDeploymentResubmissions),
			wantPhase:   deploymentPhaseSubmit,
		},
		{
			name:        "resubmits when the accepted deployment collided with a nested deployment of its own twin",
			results:     []putResult{{attempts: 2, outcomeUnknown: true, waitErr: nestedDeploymentActive}, {attempts: 1}},
			wantSubmits: 2,
			wantSuccess: true,
		},
		{
			// The realistic sequence: only the original PUT is re-sent by the
			// SDK. Each resubmission is a single clean attempt, so the
			// duplicate must stay latched or the loop stops after one try.
			name: "keeps resubmitting while the duplicate is still deploying",
			results: []putResult{
				{attempts: 2, outcomeUnknown: true, waitErr: nestedDeploymentActive},
				{attempts: 1, waitErr: nestedDeploymentActive},
				{attempts: 1, waitErr: nestedDeploymentActive},
				{attempts: 1},
			},
			wantSubmits: 4,
			wantSuccess: true,
		},
		{
			// Same latching, but for a resubmission the still-running
			// duplicate rejects the PUT outright rather than failing later.
			name: "keeps resubmitting while the duplicate is still running",
			results: []putResult{
				{attempts: 2, outcomeUnknown: true, waitErr: nestedDeploymentActive},
				{attempts: 1, err: deploymentActive},
				{attempts: 1},
			},
			wantSubmits: 3,
			wantSuccess: true,
		},
		{
			name:        "gives up after the maximum number of resubmissions on a repeated collision",
			results:     []putResult{{attempts: 2, outcomeUnknown: true, waitErr: nestedDeploymentActive}, {attempts: 1, waitErr: nestedDeploymentActive}},
			wantSubmits: maxDeploymentResubmissions + 1,
			wantErrText: fmt.Sprintf("after %d resubmissions", maxDeploymentResubmissions),
			wantPhase:   deploymentPhaseWait,
		},
		{
			name:        "returns a nested collision the SDK never retried into, without resubmitting",
			results:     []putResult{{attempts: 1, waitErr: nestedDeploymentActive}},
			wantSubmits: 1,
			wantErrText: "DeploymentActive",
			wantPhase:   deploymentPhaseWait,
		},
		{
			// ARO-30683. Resubmitting would re-request the refused name, so
			// this is returned even though the SDK did re-send the PUT; the
			// caller retries it under a different name instead.
			name:        "returns a refused vault name without resubmitting",
			results:     []putResult{{attempts: 2, outcomeUnknown: true, waitErr: vaultAlreadyExists}},
			wantSubmits: 1,
			wantErrText: "VaultAlreadyExists",
			wantPhase:   deploymentPhaseWait,
		},
		{
			name:        "returns a deployment failure that is not a collision, without resubmitting",
			results:     []putResult{{attempts: 2, outcomeUnknown: true, waitErr: templateInvalid}},
			wantSubmits: 1,
			wantErrText: "DeploymentFailed",
			wantPhase:   deploymentPhaseWait,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			submits := 0
			submit := func(ctx context.Context) (func(context.Context) (fakeResource, error), error) {
				result := tc.results[len(tc.results)-1]
				if submits < len(tc.results) {
					result = tc.results[submits]
				}
				submits++
				sendAttempts(ctx, result)
				if result.err != nil {
					return nil, result.err
				}
				return func(context.Context) (fakeResource, error) {
					return fakeResource{}, result.waitErr
				}, nil
			}

			_, phase, err := deployWithResubmit(context.Background(), "deployment d1", time.Microsecond, submit, succeeded)
			if submits != tc.wantSubmits {
				t.Errorf("submit called %d times, want %d", submits, tc.wantSubmits)
			}
			if tc.wantSuccess {
				if err != nil {
					t.Fatalf("deployWithResubmit() error = %v, want success", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErrText) {
				t.Fatalf("deployWithResubmit() error = %v, want it to contain %q", err, tc.wantErrText)
			}
			if phase != tc.wantPhase {
				t.Errorf("deployWithResubmit() phase = %v, want %v", phase, tc.wantPhase)
			}
		})
	}

	// ARO-30683. A rejected PUT and a refused vault name can happen to the same
	// deployment: the SDK re-sends a PUT, ARM rejects the re-send with
	// DeploymentActive, the resubmission is accepted and then fails because Key
	// Vault refused the name. The returned error carries both, and the vault
	// error has to stay the one deploymentErrorCodes reads, or
	// CreateBicepTemplateAndWait never deploys again under a fresh name.
	t.Run("surfaces a refused vault name that followed a DeploymentActive conflict", func(t *testing.T) {
		submits := 0
		submit := func(ctx context.Context) (func(context.Context) (fakeResource, error), error) {
			submits++
			if submits == 1 {
				sendAttempts(ctx, putResult{attempts: 2, outcomeUnknown: true})
				return nil, deploymentActive
			}
			sendAttempts(ctx, putResult{attempts: 1})
			return func(context.Context) (fakeResource, error) {
				return fakeResource{}, vaultAlreadyExists
			}, nil
		}

		_, phase, err := deployWithResubmit(context.Background(), "deployment d1", time.Microsecond, submit, succeeded)
		if submits != 2 {
			t.Fatalf("submit called %d times, want 2", submits)
		}
		if phase != deploymentPhaseWait {
			t.Errorf("deployWithResubmit() phase = %v, want %v", phase, deploymentPhaseWait)
		}
		if err == nil || !errors.Is(err, deploymentActive) {
			t.Fatalf("deployWithResubmit() error = %v, want it to carry the earlier DeploymentActive conflict", err)
		}
		if !isKeyVaultNameUnavailableError(err) {
			t.Errorf("deployWithResubmit() error = %v, want the refused vault name to be visible to the fresh-name retry", err)
		}
	})

	t.Run("returns the conflict and the wait error when the active deployment never finishes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		submit := func(ctx context.Context) (func(context.Context) (fakeResource, error), error) {
			sendAttempts(ctx, putResult{attempts: 2, outcomeUnknown: true})
			return nil, deploymentActive
		}
		running := func(context.Context) (string, error) { return "Running", nil }
		_, _, err := deployWithResubmit(ctx, "deployment d1", time.Microsecond, submit, running)
		if err == nil || !errors.Is(err, deploymentActive) || !strings.Contains(err.Error(), "failed waiting for active deployment") {
			t.Fatalf("deployWithResubmit() error = %v, want the conflict joined with the wait timeout", err)
		}
	})
}

// TestBeginDeploymentWithResubmit covers the submit-phase-only helper that
// submitDeploymentWithRetry (ARO-31078, #8430) calls. deployWithResubmit has
// superseded it for this package's own callers, so this is what keeps the
// contract #8430 depends on from drifting.
func TestBeginDeploymentWithResubmit(t *testing.T) {
	deploymentActive := conflictError("DeploymentActive")
	succeeded := func(context.Context) (string, error) { return "Succeeded", nil }

	tests := []struct {
		name string
		// results[i] is the outcome of the i-th PUT; the last entry repeats.
		results     []putResult
		wantBegins  int
		wantSuccess bool
		wantErrText string
	}{
		{
			name:        "resubmits after an SDK retry was rejected with DeploymentActive",
			results:     []putResult{{attempts: 2, outcomeUnknown: true, err: deploymentActive}, {attempts: 1}},
			wantBegins:  2,
			wantSuccess: true,
		},
		{
			name:        "resubmits again when the resubmission is also retried into DeploymentActive",
			results:     []putResult{{attempts: 2, outcomeUnknown: true, err: deploymentActive}, {attempts: 2, outcomeUnknown: true, err: deploymentActive}, {attempts: 1}},
			wantBegins:  3,
			wantSuccess: true,
		},
		{
			name:        "returns DeploymentActive on the first attempt without resubmitting",
			results:     []putResult{{attempts: 1, err: deploymentActive}},
			wantBegins:  1,
			wantErrText: "DeploymentActive",
		},
		{
			name:        "returns DeploymentActive after a definitively rejected attempt without resubmitting",
			results:     []putResult{{attempts: 2, err: deploymentActive}},
			wantBegins:  1,
			wantErrText: "DeploymentActive",
		},
		{
			name:        "returns other errors without resubmitting",
			results:     []putResult{{attempts: 2, outcomeUnknown: true, err: &azcore.ResponseError{StatusCode: http.StatusBadRequest, ErrorCode: "InvalidTemplate"}}},
			wantBegins:  1,
			wantErrText: "InvalidTemplate",
		},
		{
			name:        "gives up after the maximum number of resubmissions",
			results:     []putResult{{attempts: 2, outcomeUnknown: true, err: deploymentActive}},
			wantBegins:  maxDeploymentResubmissions + 1,
			wantErrText: fmt.Sprintf("after %d resubmissions", maxDeploymentResubmissions),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			begins := 0
			begin := func(ctx context.Context) (*runtime.Poller[fakeResource], error) {
				result := tc.results[len(tc.results)-1]
				if begins < len(tc.results) {
					result = tc.results[begins]
				}
				begins++
				sendAttempts(ctx, result)
				if result.err != nil {
					return nil, result.err
				}
				return &runtime.Poller[fakeResource]{}, nil
			}

			poller, err := beginDeploymentWithResubmit(context.Background(), "deployment d1", begin, succeeded)
			if begins != tc.wantBegins {
				t.Errorf("begin called %d times, want %d", begins, tc.wantBegins)
			}
			if tc.wantSuccess {
				if err != nil || poller == nil {
					t.Fatalf("beginDeploymentWithResubmit() = (%v, %v), want a poller and no error", poller, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErrText) {
				t.Fatalf("beginDeploymentWithResubmit() error = %v, want it to contain %q", err, tc.wantErrText)
			}
		})
	}

	t.Run("returns the conflict and the wait error when the active deployment never finishes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		begin := func(ctx context.Context) (*runtime.Poller[fakeResource], error) {
			sendAttempts(ctx, putResult{attempts: 2, outcomeUnknown: true})
			return nil, deploymentActive
		}
		running := func(context.Context) (string, error) { return "Running", nil }
		_, err := beginDeploymentWithResubmit(ctx, "deployment d1", begin, running)
		if err == nil || !errors.Is(err, deploymentActive) || !strings.Contains(err.Error(), "failed waiting for active deployment") {
			t.Fatalf("beginDeploymentWithResubmit() error = %v, want the conflict joined with the wait timeout", err)
		}
	})
}

func TestIsDeploymentSelfCollisionError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			// ARO-30683 looked like a self-collision and is not one: ARM
			// telemetry shows a single PUT and no SDK retry. Resubmitting the
			// same template would only ask for the same refused name, so this
			// is left to the fresh-name retry instead.
			name: "vault name refused by Azure",
			err:  deploymentFailedError(t, "VaultAlreadyExists", "the vault name 'cust-kv-x' is already in use"),
			want: false,
		},
		{
			name: "nested deployment still active",
			err:  deploymentFailedError(t, "DeploymentActive", "another deployment is active"),
			want: true,
		},
		{
			name: "deployment failed for an unrelated reason",
			err:  deploymentFailedError(t, "InvalidTemplateDeployment", "the template is not valid"),
			want: false,
		},
		{
			name: "plain conflict with no response body",
			err:  conflictError("DeploymentActive"),
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDeploymentSelfCollisionError(tc.err); got != tc.want {
				t.Errorf("isDeploymentSelfCollisionError() = %v, want %v", got, tc.want)
			}
		})
	}
}

// nestedDeploymentError builds an ARM error document nested `levels` deep, the
// way a template whose modules deploy further modules reports a failure: each
// level wraps the next as a JSON string inside details[].message. The innermost
// level carries code.
//
// Keep `levels` small. Each level embeds the whole document below it as a JSON
// string, so every quote in it gains a backslash and the serialized size roughly
// doubles per level; a few dozen levels will not fit in memory.
func nestedDeploymentError(t *testing.T, levels int, code string) error {
	t.Helper()
	document := map[string]any{
		"error": map[string]any{"code": code, "message": "the innermost failure"},
	}
	for range levels {
		embedded, err := json.Marshal(document)
		if err != nil {
			t.Fatalf("failed building the nested error document: %v", err)
		}
		document = map[string]any{
			"error": map[string]any{
				"code":    "DeploymentFailed",
				"message": "At least one resource deployment operation failed.",
				"details": []any{map[string]any{"code": "Conflict", "message": string(embedded)}},
			},
		}
	}
	body, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("failed building the nested error body: %v", err)
	}
	return &azcore.ResponseError{
		StatusCode: http.StatusOK,
		ErrorCode:  "DeploymentFailed",
		RawResponse: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(bytes.NewReader(body)),
		},
	}
}

// TestCollectErrorCodesWalksNestedDeployments pins maxDeploymentErrorDepth deep
// enough for the templates we actually deploy. managed-identities deploys
// nested modules, so the code that explains a failure sits several
// message-embedded documents down; at the original limit of 8 it was missed
// entirely and the deployment looked like an ordinary failure.
func TestCollectErrorCodesWalksNestedDeployments(t *testing.T) {
	// Each level costs four steps of depth: the error object, its details
	// array, the element in it, then the document parsed out of that element's
	// message. So a code `n` levels down is recorded at depth 4n+1, and the
	// deepest one maxDeploymentErrorDepth (64) still reaches is at level 15.
	const reachableLevels = 4
	const unreachableLevels = 16

	if !isDeploymentSelfCollisionError(nestedDeploymentError(t, reachableLevels, "DeploymentActive")) {
		t.Errorf("a collision nested %d deployments deep was missed; maxDeploymentErrorDepth (%d) is too small for the templates we deploy",
			reachableLevels, maxDeploymentErrorDepth)
	}

	// The bound still has to bite, or a self-referential document could spin.
	if isDeploymentSelfCollisionError(nestedDeploymentError(t, unreachableLevels, "DeploymentActive")) {
		t.Errorf("a document nested %d deployments deep was walked past maxDeploymentErrorDepth (%d)",
			unreachableLevels, maxDeploymentErrorDepth)
	}
}
