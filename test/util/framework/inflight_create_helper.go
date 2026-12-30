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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"

	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

// The Azure SDK clients retry a PUT that fails with a retryable status such as
// 503. When the first attempt was actually accepted and only its response was
// lost (for example a 503 from the Azure front-end edge or ARM after the request
// had already been applied), the retry arrives while that first operation is
// still running and the service rejects it with 409 Conflict. The helpers in
// this file recognise that situation, using the attempts recorded by
// requestAttemptTrackerPolicy, and wait for the in-flight operation instead of
// failing the test on a conflict with its own earlier request.

// isConflictError reports whether err is an Azure 409 Conflict response.
func isConflictError(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusConflict
}

// isTerminalProvisioningState reports whether an ARM provisioning state is final.
func isTerminalProvisioningState(state string) bool {
	switch strings.ToLower(state) {
	case "succeeded", "failed", "canceled":
		return true
	}
	return false
}

// isInFlightProvisioningState reports whether a resource in this provisioning
// state has an operation that was accepted and has not finished. RP operations,
// creates and updates alike, start in Accepted. States such as AwaitingSecret
// are excluded because they do not finish on their own.
func isInFlightProvisioningState(state string) bool {
	switch strings.ToLower(state) {
	case "accepted", "provisioning", "updating":
		return true
	}
	return false
}

// resumeInFlightCreate is called when a create or update PUT for an RP resource
// fails. If the failure is a 409 Conflict, the Azure SDK re-sent the PUT after
// an attempt whose outcome was unknown (a transport error, 408, or 5xx), and the
// resource exists with an operation still in flight, it returns a poller that
// tracks that operation to completion by reading the resource, so the caller
// can continue exactly as if its own PUT had been accepted. Otherwise it
// returns createErr unchanged.
//
// Requiring a retry after an unknown outcome limits this to a conflict with an
// earlier attempt of the same call that the service may have applied. A 409 on
// the first attempt, or after attempts the service definitively rejected, is
// always returned.
//
// get must return the resource wrapped in the create response type T, together
// with the resource's current provisioning state.
func resumeInFlightCreate[T any](
	ctx context.Context,
	createErr error,
	attempts *requestAttemptTracker,
	resourceDescription string,
	get func(ctx context.Context) (T, string, error),
) (*runtime.Poller[T], error) {
	if !isConflictError(createErr) || !attempts.RetriedAfterUnknownOutcome() {
		return nil, createErr
	}

	logger := ginkgo.GinkgoLogr
	_, state, err := get(ctx)
	if err != nil {
		logger.Info("create request was rejected with 409 Conflict and the resource could not be read to check for an in-flight operation",
			"resource", resourceDescription, "attempts", attempts.Attempts(), "error", err.Error())
		return nil, createErr
	}
	if !isInFlightProvisioningState(state) {
		return nil, createErr
	}

	logger.Info("create request was rejected with 409 Conflict by an Azure SDK retry because the earlier attempt of the same request was accepted; waiting for that operation instead of failing",
		"resource", resourceDescription, "attempts", attempts.Attempts(), "provisioningState", state, "conflict", createErr.Error())

	return runtime.NewPoller(nil, runtime.Pipeline{}, &runtime.NewPollerOptions[T]{
		Handler: &inFlightCreateHandler[T]{
			resourceDescription: resourceDescription,
			conflictErr:         createErr,
			get:                 get,
		},
	})
}

// inFlightCreateHandler is a runtime.PollingHandler that follows an operation
// through the resource's provisioning state, for when the operation's own
// polling URL is unknown because the response that carried it was lost.
type inFlightCreateHandler[T any] struct {
	resourceDescription string
	conflictErr         error
	get                 func(ctx context.Context) (T, string, error)

	done   bool
	result T
	err    error
}

func (h *inFlightCreateHandler[T]) Done() bool {
	return h.done
}

// Poll reads the resource once. A terminal failure is returned from Poll as
// well as from Result, so callers that only Poll, without waiting for the
// result, still see it.
func (h *inFlightCreateHandler[T]) Poll(ctx context.Context) (*http.Response, error) {
	resource, state, err := h.get(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed reading %s while waiting for its in-flight operation: %w", h.resourceDescription, err)
	}
	if isTerminalProvisioningState(state) {
		h.done = true
		h.result = resource
		if !strings.EqualFold(state, "succeeded") {
			h.err = fmt.Errorf("in-flight operation on %s, resumed after the create request was rejected with 409 Conflict, ended in provisioning state %q (the operation's own error is not available because its response was lost; see the resource's operations for details); original conflict: %w",
				h.resourceDescription, state, h.conflictErr)
			return nil, h.err
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
}

func (h *inFlightCreateHandler[T]) Result(_ context.Context, out *T) error {
	if !h.done {
		return fmt.Errorf("in-flight operation on %s has not completed", h.resourceDescription)
	}
	if h.err != nil {
		return h.err
	}
	*out = h.result
	return nil
}

// isDeploymentActiveError reports whether err is the 409 ARM returns when a
// deployment PUT would overwrite a deployment of the same name that is still
// running.
func isDeploymentActiveError(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusConflict && respErr.ErrorCode == "DeploymentActive"
}

// deploymentSelfCollisionCodes are the error codes a deployment reports when it
// lost a race against another copy of itself, created when the Azure SDK re-sent
// a PUT that had already been applied. Both copies run the same template, so
// they contend for the same deterministically named resources.
//
// Add to this list only codes that mean "this name is already taken by work
// that is in flight", never codes that can also mean a genuine, permanent
// failure, because a match here causes the deployment to be sent again.
// VaultAlreadyExists deliberately is not in this list. It looked like a member:
// vault names are globally unique, so a twin holding the name would report
// exactly that. ARM telemetry for ARO-30683, "[CIHealth][PROD/DEV] E2E
// customer-infra deployment fails: Key Vault name already in use
// (VaultAlreadyExists)", ruled that out. The failing runs show one deployment
// PUT, one vault PUT and no SDK retry at all, so there was never a twin. The
// race is inside the Key Vault RP, against Azure DNS, and resubmitting the same
// template asks for the same refused name again. It is handled by redeploying
// under a fresh name instead; see shouldRetryWithFreshKeyVaultName.
var deploymentSelfCollisionCodes = map[string]struct{}{
	// ARM rejects a nested deployment whose name is still running. This is how
	// the race surfaced in AROSLSRE-1569, "e2e managed-identities deploy fails
	// with DeploymentActive: ARM 503 client-retry re-submits an already-applied
	// PUT".
	"deploymentactive": {},
}

// maxDeploymentErrorDepth bounds how deep collectErrorCodes walks, so a
// malformed or self-referential error document cannot spin.
const maxDeploymentErrorDepth = 64

// collectErrorCodes walks a decoded ARM error document and records every "code"
// it finds, lowercased. It follows nested "details" arrays and also the error
// documents that resource providers embed as a JSON *string* in a "message",
// which is where the real code lives for a failed deployment: ARM reports
// details[].code as "Conflict" and puts the provider's own
// {"error":{"code":"VaultAlreadyExists"}} inside details[].message.
func collectErrorCodes(node any, depth int, out map[string]struct{}) {
	if depth > maxDeploymentErrorDepth || node == nil {
		return
	}
	switch value := node.(type) {
	case map[string]any:
		if code, ok := value["code"].(string); ok && code != "" {
			out[strings.ToLower(code)] = struct{}{}
		}
		if message, ok := value["message"].(string); ok {
			var embedded any
			if json.Unmarshal([]byte(message), &embedded) == nil {
				collectErrorCodes(embedded, depth+1, out)
			}
		}
		for key, child := range value {
			if key == "code" || key == "message" {
				continue
			}
			collectErrorCodes(child, depth+1, out)
		}
	case []any:
		for _, child := range value {
			collectErrorCodes(child, depth+1, out)
		}
	}
}

// isDeploymentSelfCollisionError reports whether a deployment failed because it
// collided with another copy of the same PUT. Unlike isDeploymentActiveError
// this is not a rejection of the PUT: the PUT was accepted and the failure
// arrives later, from polling, as DeploymentFailed carrying a nested conflict.
func isDeploymentSelfCollisionError(err error) bool {
	for code := range deploymentErrorCodes(err) {
		if _, ok := deploymentSelfCollisionCodes[code]; ok {
			return true
		}
	}
	return false
}

// deploymentErrorCodes returns every error code, lowercased, in the ARM error
// document carried by err, or nil if err carries no readable document.
// runtime.Payload caches the body on the response, so reading it here does not
// stop anything else from reading it too.
func deploymentErrorCodes(err error) map[string]struct{} {
	var respErr *azcore.ResponseError
	if !errors.As(err, &respErr) || respErr.RawResponse == nil {
		return nil
	}
	body, bodyErr := runtime.Payload(respErr.RawResponse)
	if bodyErr != nil || len(body) == 0 {
		return nil
	}
	var document any
	if json.Unmarshal(body, &document) != nil {
		return nil
	}
	codes := map[string]struct{}{}
	collectErrorCodes(document, 0, codes)
	return codes
}

// waitForActiveDeployment waits for the deployment that an Azure SDK retry
// collided with to reach a terminal state, so the PUT can be sent again. The
// deployment it collided with is the earlier attempt of the same PUT. It is
// waited for and the PUT re-sent, rather than adopted, so the caller always gets
// the result of a deployment it submitted and observed.
func waitForActiveDeployment(
	ctx context.Context,
	deploymentDescription string,
	reason string,
	getProvisioningState func(ctx context.Context) (string, error),
) error {
	logger := ginkgo.GinkgoLogr
	logger.Info("deployment collided with an earlier attempt of the same request that the service had already accepted; waiting for that deployment to finish before deploying again",
		"deployment", deploymentDescription, "reason", reason)

	var lastState string
	var lastErr error
	err := wait.PollUntilContextCancel(ctx, StandardPollInterval, true, func(ctx context.Context) (bool, error) {
		state, err := getProvisioningState(ctx)
		if err != nil {
			var respErr *azcore.ResponseError
			if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
				lastState, lastErr = "NotFound", nil
				return true, nil
			}
			lastErr = err
			return false, nil
		}
		lastState, lastErr = state, nil
		return isTerminalProvisioningState(state), nil
	})
	if err != nil {
		return fmt.Errorf("failed waiting for active deployment %s to finish (last provisioning state %q, last error: %v), caused by: %w, error: %w",
			deploymentDescription, lastState, lastErr, context.Cause(ctx), err)
	}
	logger.Info("active deployment finished, deploying again", "deployment", deploymentDescription, "provisioningState", lastState)
	return nil
}

// maxDeploymentResubmissions bounds how many times deployWithResubmit sends a
// deployment PUT again after it collided with another copy of itself.
const maxDeploymentResubmissions = 3

// deploymentResubmitBackoff is the base delay before resubmitting a deployment
// that failed because a duplicate copy of it won a contended resource name. It
// is multiplied by the resubmission number, so the duplicate gets 30s, then
// 60s, then 90s to finish. Creating the e2e customer Key Vault takes well under
// a minute, so the first wait is usually enough.
const deploymentResubmitBackoff = 30 * time.Second

// deploymentPhase says which stage of a deployment failed, so callers can keep
// their own wording for each. The wording matters beyond readability: the CI
// failure-pattern classifier in tooling/cifailurepatterns matches on it.
type deploymentPhase int

const (
	// deploymentPhaseSubmit is the PUT that starts the deployment.
	deploymentPhaseSubmit deploymentPhase = iota
	// deploymentPhaseWait is waiting for the accepted deployment to finish.
	deploymentPhaseWait
)

// deployWithResubmit submits a deployment and waits for it, resubmitting when
// the deployment collided with another copy of itself. That happens when the
// Azure SDK re-sends a PUT whose outcome was unknown (a 503 from the Azure edge,
// say) but which the service had in fact already applied, leaving two copies
// running the same template.
//
// The collision surfaces in two different places, and both are handled here:
//
//   - The re-sent PUT is rejected outright with DeploymentActive, so submit
//     fails.
//   - The re-sent PUT is accepted, both copies run, and one of their nested
//     module deployments is rejected because its twin is already running under
//     the same deployment name. Nothing fails until polling returns
//     DeploymentFailed with that DeploymentActive nested inside it.
//
// Only the codes in deploymentSelfCollisionCodes count as a collision. A
// contended *resource* name is deliberately not one of them: a refused Key
// Vault name is returned to the caller, which deploys again under a different
// name rather than re-requesting the one Azure just refused. See
// shouldRetryWithFreshKeyVaultName and ARO-30683.
//
// In either case the PUT is sent again, at most maxDeploymentResubmissions
// times, once the duplicate has had a chance to finish: by then it owns the
// contended resources, so the resubmission is an idempotent no-op over them and
// succeeds. How that chance is given differs by phase. A rejected PUT means the
// duplicate is still running under this deployment name and can be waited for
// directly. A failed deployment means the name now holds our own terminal
// record, so there is nothing left to observe and the only option is to back
// off for resubmitBackoff, lengthening on each attempt.
//
// Resubmitting is deliberately gated on the SDK having re-sent a PUT whose
// outcome was unknown: without that, a DeploymentActive raised by somebody
// else's deployment running under the same name would be retried too, hiding
// a real failure behind slow, repeated attempts. Any error the gate does not
// explain is returned as-is.
//
// submit must return a wait function for the deployment it started. Only submit
// runs under the attempt tracker, so waiting does not disturb the record of how
// the PUT itself was sent.
func deployWithResubmit[T any](
	ctx context.Context,
	deploymentDescription string,
	resubmitBackoff time.Duration,
	submit func(ctx context.Context) (func(context.Context) (T, error), error),
	getProvisioningState func(ctx context.Context) (string, error),
) (T, deploymentPhase, error) {
	var zero T
	var conflicts []error
	// Latched, not re-read each iteration. The duplicate copy is created by the
	// very first PUT the SDK re-sent, and it outlives that iteration: a
	// resubmission is normally sent once, cleanly, so its own tracker reports no
	// retry even while the duplicate is still holding the contended name.
	// Gating on the per-iteration tracker would therefore stop after a single
	// resubmission, which is the case this function exists to survive.
	duplicateMayExist := false

	for resubmissions := 0; ; resubmissions++ {
		submitCtx, attempts := withRequestAttemptTracker(ctx)
		pollDone, err := submit(submitCtx)
		if attempts.RetriedAfterUnknownOutcome() {
			duplicateMayExist = true
		}

		phase := deploymentPhaseSubmit
		if err == nil {
			if pollDone == nil {
				return zero, phase, fmt.Errorf("deployment %s was submitted without returning a way to wait for it", deploymentDescription)
			}
			phase = deploymentPhaseWait
			var result T
			result, err = pollDone(ctx)
			if err == nil {
				return result, phase, nil
			}
		}

		collided := isDeploymentActiveError(err)
		if phase == deploymentPhaseWait {
			collided = isDeploymentSelfCollisionError(err)
		}
		if !collided || !duplicateMayExist {
			if collided {
				// Say so explicitly. Without this line a recurrence of the
				// race is indistinguishable in CI logs from a name that is
				// genuinely taken, and the next occurrence cannot tell us
				// whether this guard simply did not apply.
				ginkgo.GinkgoLogr.Info("deployment failed with an error that can mean a collision with a duplicate of itself, but no Azure SDK retry of this request was recorded, so it is not being resubmitted",
					"deployment", deploymentDescription, "error", err.Error())
			}
			// The error that ended this attempt goes first, ahead of the
			// conflicts that preceded it. deploymentErrorCodes reads the first
			// *azcore.ResponseError that errors.As reaches, so joining in
			// arrival order would let an earlier DeploymentActive shadow a
			// terminal VaultAlreadyExists and cost the caller its fresh-name
			// retry. The earlier conflicts are still carried, for the record.
			return zero, phase, errors.Join(append([]error{err}, conflicts...)...)
		}

		conflicts = append(conflicts, err)
		if resubmissions == maxDeploymentResubmissions {
			return zero, phase, fmt.Errorf("deployment %s still collided with another copy of itself after %d resubmissions: %w",
				deploymentDescription, maxDeploymentResubmissions, errors.Join(conflicts...))
		}

		if phase == deploymentPhaseSubmit {
			// The PUT was rejected by a deployment that is still running under
			// this name, so it can be observed and waited for directly.
			if waitErr := waitForActiveDeployment(ctx, deploymentDescription, err.Error(), getProvisioningState); waitErr != nil {
				return zero, phase, errors.Join(append(conflicts, waitErr)...)
			}
			continue
		}

		// The deployment ran and failed, so the name now holds a terminal
		// record: our own. The copy that won the contended resource cannot be
		// observed through it, and getProvisioningState would return "Failed"
		// at once. Back off instead, giving the winner time to release or
		// finish claiming what it took, before trying again.
		if backoffErr := sleepBeforeResubmit(ctx, deploymentDescription, resubmitBackoff, resubmissions, err); backoffErr != nil {
			return zero, phase, errors.Join(append(conflicts, backoffErr)...)
		}
	}
}

// sleepBeforeResubmit waits, for longer on each successive resubmission, before
// a deployment that lost a race with its own duplicate is sent again. It
// returns an error if ctx ends first.
func sleepBeforeResubmit(ctx context.Context, deploymentDescription string, backoff time.Duration, resubmissions int, cause error) error {
	delay := backoff * time.Duration(resubmissions+1)
	ginkgo.GinkgoLogr.Info("deployment failed after colliding with another copy of itself; waiting before deploying again",
		"deployment", deploymentDescription, "delay", delay.String(), "reason", cause.Error())

	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("failed waiting %s to resubmit deployment %s: %w", delay, deploymentDescription, context.Cause(ctx))
	}
}

// beginDeploymentWithResubmit sends a deployment PUT through begin. When an
// Azure SDK retry of that PUT, sent after an attempt whose outcome was unknown,
// is rejected with DeploymentActive because that earlier attempt was accepted,
// it waits for the active deployment to finish and sends the PUT again, at most
// maxDeploymentResubmissions times. Any other error, and DeploymentActive that
// no unknown-outcome attempt of this PUT can explain, is returned without
// resubmitting.
//
// This handles the submit phase only, and hands the caller a poller to wait on
// itself. deployWithResubmit supersedes it for callers that can give up the
// poller, because a collision also surfaces from polling and only a function
// that owns both phases can see that. It is kept because submitDeploymentWithRetry
// (ARO-31078, #8430) needs the poller in order to classify a terminal failure
// from the deployment's operations before deciding to resubmit, which cannot be
// expressed through deployWithResubmit's submit-and-wait shape.
//
// The two resubmission layers should be unified once both have landed; doing it
// in either PR would mean editing a file the other one owns.
func beginDeploymentWithResubmit[T any](
	ctx context.Context,
	deploymentDescription string,
	begin func(ctx context.Context) (*runtime.Poller[T], error),
	getProvisioningState func(ctx context.Context) (string, error),
) (*runtime.Poller[T], error) {
	var conflicts []error
	for resubmissions := 0; ; resubmissions++ {
		createCtx, attempts := withRequestAttemptTracker(ctx)
		poller, err := begin(createCtx)
		if err == nil {
			return poller, nil
		}
		if !isDeploymentActiveError(err) || !attempts.RetriedAfterUnknownOutcome() {
			return nil, errors.Join(append(conflicts, err)...)
		}
		conflicts = append(conflicts, err)
		if resubmissions == maxDeploymentResubmissions {
			return nil, fmt.Errorf("deployment %s was still rejected with DeploymentActive after %d resubmissions: %w",
				deploymentDescription, maxDeploymentResubmissions, errors.Join(conflicts...))
		}
		if waitErr := waitForActiveDeployment(ctx, deploymentDescription, err.Error(), getProvisioningState); waitErr != nil {
			return nil, errors.Join(append(conflicts, waitErr)...)
		}
	}
}

// provisioningStateString returns an SDK provisioning state enum as a string,
// or "" if it is unset.
func provisioningStateString[S ~string](state *S) string {
	if state == nil {
		return ""
	}
	return string(*state)
}
