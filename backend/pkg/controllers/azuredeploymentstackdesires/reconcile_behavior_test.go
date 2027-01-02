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
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/azureresourcesapihelpers"
)

// failOnAzureRequest is a transport for syncs that must not call Azure.
func failOnAzureRequest(t *testing.T) stackTransport {
	return func(request *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected Azure request %s %s", request.Method, request.URL)
		return nil, errors.New("unexpected Azure request")
	}
}

func TestSyncOnceRecordsEffectiveReconcileBehaviorOnSubmission(t *testing.T) {
	calls := 0
	controller, storage, _ := setup(t, func(request *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return httpResponse(request, http.StatusNotFound, `{"error":{"code":"ResourceNotFound"}}`), nil
		case 2:
			return httpResponse(request, http.StatusCreated, `{"properties":{"provisioningState":"deploying","correlationId":"ours"}}`), nil
		default:
			t.Fatalf("unexpected Azure request %d: %s %s", calls, request.Method, request.URL)
			return nil, errors.New("unexpected Azure request")
		}
	})

	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "sync failed")
	require.Equal(t, 2, calls, "expected a GET of the absent stack followed by an Apply")
	require.Equal(t, 1, storage.writes, "expected one status write for the Apply submission")
	require.Equal(t, ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted), storage.doc.Status.ReconcileBehavior,
		"the submission status must record the effective reconcile behavior")
}

func TestSyncOnceRecordsStaleReconcileBehaviorWithoutObservingAzure(t *testing.T) {
	controller, storage, clk := setup(t, failOnAzureRequest(t))
	// A settled, successful Apply recorded before the effective behavior was tracked.
	storage.doc = withApplySubmission(t, newDesire(), observedDeploymentStack("succeeded", "ours"), testNow)
	require.Nil(t, storage.doc.Status.ReconcileBehavior, "fixture must start without a recorded reconcile behavior")
	clk.SetTime(testNow.Add(time.Minute)) // within the reconcile cooldown, so Azure is not observed
	statusBefore := storage.doc.Status.DeepCopy()

	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "sync failed")
	require.Equal(t, 1, storage.writes, "a stale reconcile behavior must be written even though nothing else changed")
	require.Equal(t, ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted), storage.doc.Status.ReconcileBehavior,
		"the effective reconcile behavior must be recorded")
	statusAfter := storage.doc.Status.DeepCopy()
	statusAfter.ReconcileBehavior = nil
	require.Equal(t, statusBefore, statusAfter, "only the reconcile behavior may change in the status")

	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "second sync failed")
	require.Equal(t, 1, storage.writes, "an already recorded reconcile behavior must not be written again")
}

func TestSyncOnceRecordsInvalidReconcileBehaviorAsSuspended(t *testing.T) {
	controller, storage, _ := setup(t, failOnAzureRequest(t))
	storage.doc.Spec.ReconcileBehavior = ""

	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "sync failed")
	require.Equal(t, 1, storage.writes, "the local validation failure must be written")
	require.Equal(t, ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehaviorSuspended), storage.doc.Status.ReconcileBehavior,
		"a desire that fails local validation is not processed, so its effective behavior is Suspended")
	condition := meta.FindStatusCondition(storage.doc.Status.Conditions, azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied)
	require.NotNil(t, condition, "expected the desired condition to be recorded")
	require.Equal(t, "PreCheckFailed", condition.Reason, "expected the local validation failure to be reported")
}

// withReconcileBehavior returns a copy of desire with the given action and producer and admin
// reconcile behaviors.
func withReconcileBehavior(desire *azureresourcesapi.DeploymentStackDesire, action azureresourcesapi.DeploymentStackDesireActionType,
	producer azureresourcesapi.DeploymentStackDesireReconcileBehavior, admin *azureresourcesapi.DeploymentStackDesireReconcileBehavior) *azureresourcesapi.DeploymentStackDesire {
	updated := desire.DeepCopy()
	updated.Spec.Action = action
	updated.Spec.ReconcileBehavior = producer
	updated.Spec.AdminOverrides.ReconcileBehavior = admin
	return updated
}

// withRecordedStatus returns a copy of desire with status persisted, as a status write would.
func withRecordedStatus(desire *azureresourcesapi.DeploymentStackDesire, status *azureresourcesapi.DeploymentStackDesireStatus) *azureresourcesapi.DeploymentStackDesire {
	updated := desire.DeepCopy()
	updated.Status = *status.DeepCopy()
	return updated
}

func specHash(t *testing.T, desire *azureresourcesapi.DeploymentStackDesire) string {
	t.Helper()
	hash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec)
	require.NoError(t, err, "failed to hash the desire spec")
	return hash
}

func desiredConditionTypeFor(action azureresourcesapi.DeploymentStackDesireActionType) string {
	if action == azureresourcesapi.DeploymentStackDesireActionTypeDelete {
		return azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyDeleted
	}
	return azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied
}

// requireConditions checks the desired condition and Degraded recorded in status.
func requireConditions(t *testing.T, status *azureresourcesapi.DeploymentStackDesireStatus, desiredConditionType string,
	desiredStatus metav1.ConditionStatus, desiredReason, degradedReason string) {
	t.Helper()
	require.NotNil(t, status, "expected a status to be recorded")
	desired := meta.FindStatusCondition(status.Conditions, desiredConditionType)
	require.NotNil(t, desired, "expected the %s condition", desiredConditionType)
	require.Equal(t, desiredStatus, desired.Status, "unexpected %s status", desiredConditionType)
	require.Equal(t, desiredReason, desired.Reason, "unexpected %s reason", desiredConditionType)
	degraded := meta.FindStatusCondition(status.Conditions, azureresourcesapi.DeploymentStackDesireConditionTypeDegraded)
	require.NotNil(t, degraded, "expected the Degraded condition")
	require.Equal(t, metav1.ConditionFalse, degraded.Status, "a restricted reconcile behavior is not degraded")
	require.Equal(t, degradedReason, degraded.Reason, "unexpected Degraded reason")
}

func TestReconcileBehaviorAllowsAction(t *testing.T) {
	apply, del := azureresourcesapi.DeploymentStackDesireActionTypeApply, azureresourcesapi.DeploymentStackDesireActionTypeDelete
	for _, test := range []struct {
		behavior                  azureresourcesapi.DeploymentStackDesireReconcileBehavior
		allowsApply, allowsDelete bool
	}{
		{behavior: azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted, allowsApply: true, allowsDelete: true},
		{behavior: azureresourcesapi.DeploymentStackDesireReconcileBehaviorApplyBlocked, allowsApply: false, allowsDelete: true},
		{behavior: azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly, allowsApply: false, allowsDelete: false},
		{behavior: azureresourcesapi.DeploymentStackDesireReconcileBehaviorSuspended, allowsApply: false, allowsDelete: false},
		{behavior: "Unknown", allowsApply: false, allowsDelete: false},
	} {
		t.Run(string(test.behavior), func(t *testing.T) {
			require.Equal(t, test.allowsApply, reconcileBehaviorAllowsAction(test.behavior, apply), "unexpected Apply permission")
			require.Equal(t, test.allowsDelete, reconcileBehaviorAllowsAction(test.behavior, del), "unexpected Delete permission")
		})
	}
}

func TestDecideSuspendedDoesNotCallAzure(t *testing.T) {
	unrestricted := azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted
	suspended := azureresourcesapi.DeploymentStackDesireReconcileBehaviorSuspended
	for _, action := range []azureresourcesapi.DeploymentStackDesireActionType{azureresourcesapi.DeploymentStackDesireActionTypeApply, azureresourcesapi.DeploymentStackDesireActionTypeDelete} {
		for name, behaviors := range map[string]struct {
			producer azureresourcesapi.DeploymentStackDesireReconcileBehavior
			admin    *azureresourcesapi.DeploymentStackDesireReconcileBehavior
		}{
			"producer suspended": {producer: suspended},
			"admin suspended":    {producer: unrestricted, admin: ptr.To(suspended)},
		} {
			t.Run(string(action)+"/"+name, func(t *testing.T) {
				stack := observedDeploymentStack("succeeded", "ours")
				// Start from a settled Apply so the suspension visibly replaces a recorded outcome.
				desire := withApplySubmission(t, newDesire(), stack, testNow)
				desire = withReconcileBehavior(desire, action, behaviors.producer, behaviors.admin)

				result := checkedDecide(t, desire, stack, nil, testNow.Add(time.Minute), 0)
				require.Equal(t, decisionKindUpdateDesireStatus, result.kind, "the suspension must be recorded")
				require.Equal(t, specHash(t, desire), result.status.ObservedSpecHash, "the suspension must be recorded for the current spec")
				require.Nil(t, result.status.Stack, "a suspended desire observes nothing")
				require.Nil(t, result.status.Error, "a suspended desire records no Azure error")
				requireConditions(t, result.status, desiredConditionTypeFor(action), metav1.ConditionFalse, reasonReconcileSuspended, reasonReconcileSuspended)

				next := checkedDecide(t, withRecordedStatus(desire, result.status), stack, nil, testNow.Add(2*time.Minute), 0)
				require.Equal(t, decisionKindNoOp, next.kind, "a recorded suspension must not be written again")
				require.Zero(t, next.requeue, "a suspended desire needs no polling")
			})
		}
	}
}

func TestDecideObserveOnlyBlocksApply(t *testing.T) {
	for _, test := range []struct {
		name    string
		stack   *armdeploymentstacks.DeploymentStack
		settled bool
	}{
		{name: "absent stack", stack: nil, settled: true},
		{name: "settled stack", stack: observedDeploymentStack("succeeded", "theirs"), settled: true},
		{name: "running stack", stack: observedDeploymentStack("deploying", "theirs"), settled: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			desire := withReconcileBehavior(newDesire(), azureresourcesapi.DeploymentStackDesireActionTypeApply,
				azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted, ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly))

			result := checkedDecide(t, desire, test.stack, nil, testNow, 1)
			require.Equal(t, decisionKindUpdateDesireStatus, result.kind, "the stack must be observed and the blocked Apply recorded, never submitted")
			require.Equal(t, specHash(t, desire), result.status.ObservedSpecHash, "the observation must be recorded for the current spec")
			require.Equal(t, test.stack, result.status.Stack, "the observed stack must be recorded")
			requireConditions(t, result.status, azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, metav1.ConditionFalse, reasonBlockedByReconcileBehavior, reasonBlockedByReconcileBehavior)

			recorded := withRecordedStatus(desire, result.status)
			if test.settled {
				next := checkedDecide(t, recorded, test.stack, nil, testNow.Add(time.Minute), 0)
				require.Equal(t, decisionKindNoOp, next.kind, "a settled observation waits for the reconcile cooldown")
				require.Zero(t, next.requeue, "a settled observation needs no polling")

				afterCooldown := checkedDecide(t, recorded, test.stack, nil, testNow.Add(defaultInterval+time.Minute), 1)
				require.Equal(t, decisionKindNoOp, afterCooldown.kind, "an unchanged observation after the cooldown must not submit or write")
				return
			}
			next := checkedDecide(t, recorded, test.stack, nil, testNow.Add(time.Minute), 1)
			require.Equal(t, decisionKindNoOp, next.kind, "an unchanged running observation must not submit or write")
			require.Equal(t, pendingInterval, next.requeue, "a running operation must keep being observed")
		})
	}
}

func TestDecideObserveOnlyDelete(t *testing.T) {
	desire := withReconcileBehavior(newDesire(), azureresourcesapi.DeploymentStackDesireActionTypeDelete,
		azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly, nil)

	absent := checkedDecide(t, desire, nil, nil, testNow, 1)
	require.Equal(t, decisionKindUpdateDesireStatus, absent.kind, "an absent stack must confirm the Delete intent")
	requireConditions(t, absent.status, azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyDeleted, metav1.ConditionTrue, "StackAbsent", "AsExpected")

	present := checkedDecide(t, desire, observedDeploymentStack("succeeded", "theirs"), nil, testNow, 1)
	require.Equal(t, decisionKindUpdateDesireStatus, present.kind, "a present stack must be observed, never deleted")
	requireConditions(t, present.status, azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyDeleted, metav1.ConditionFalse, reasonBlockedByReconcileBehavior, reasonBlockedByReconcileBehavior)
}

func TestDecideApplyBlocked(t *testing.T) {
	applyBlocked := azureresourcesapi.DeploymentStackDesireReconcileBehaviorApplyBlocked
	stack := observedDeploymentStack("succeeded", "theirs")

	apply := withReconcileBehavior(newDesire(), azureresourcesapi.DeploymentStackDesireActionTypeApply, applyBlocked, nil)
	blocked := checkedDecide(t, apply, stack, nil, testNow, 1)
	require.Equal(t, decisionKindUpdateDesireStatus, blocked.kind, "Apply must be blocked")
	requireConditions(t, blocked.status, azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, metav1.ConditionFalse, reasonBlockedByReconcileBehavior, reasonBlockedByReconcileBehavior)

	del := withReconcileBehavior(newDesire(), azureresourcesapi.DeploymentStackDesireActionTypeDelete, applyBlocked, nil)
	allowed := checkedDecide(t, del, stack, nil, testNow, 1)
	require.Equal(t, decisionKindDeleteStack, allowed.kind, "ApplyBlocked must still delete the stack")
}

func TestDecideLiftingRestrictionResubmits(t *testing.T) {
	// The stack completed an operation (with correlation "ours") that was observed while the
	// admin restricted the desire to ObserveOnly.
	stack := observedDeploymentStack("succeeded", "ours")
	restricted := withReconcileBehavior(newDesire(), azureresourcesapi.DeploymentStackDesireActionTypeApply,
		azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted, ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly))
	observed := checkedDecide(t, restricted, stack, nil, testNow, 1)
	require.Equal(t, decisionKindUpdateDesireStatus, observed.kind, "the restricted observation must be recorded")

	// The admin lifts the restriction. The recorded observation is not a submission of ours,
	// so it must not be taken as a successful Apply of the new spec: the stack is applied.
	lifted := withRecordedStatus(restricted, observed.status)
	lifted.Spec.AdminOverrides.ReconcileBehavior = nil
	result := checkedDecide(t, lifted, stack, nil, testNow.Add(time.Minute), 1)
	require.Equal(t, decisionKindApplyStack, result.kind, "lifting a restriction must submit the current spec")
}

func TestSyncOnceObserveOnlyNeverSubmits(t *testing.T) {
	gets := 0
	controller, storage, clk := setup(t, func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet {
			t.Fatalf("unexpected Azure %s request under ObserveOnly", request.Method)
			return nil, errors.New("unexpected Azure request")
		}
		gets++
		return httpResponse(request, http.StatusNotFound, `{"error":{"code":"ResourceNotFound"}}`), nil
	})
	storage.doc.Spec.AdminOverrides.ReconcileBehavior = ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly)

	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "sync failed")
	require.Equal(t, 1, gets, "the stack must be observed")
	require.Equal(t, 1, storage.writes, "the blocked Apply must be recorded")
	require.Equal(t, ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly), storage.doc.Status.ReconcileBehavior,
		"the effective reconcile behavior must be recorded")
	requireConditions(t, &storage.doc.Status, azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, metav1.ConditionFalse, reasonBlockedByReconcileBehavior, reasonBlockedByReconcileBehavior)

	clk.Step(time.Minute)
	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "second sync failed")
	require.Equal(t, 1, gets, "a settled observation must not be refreshed before the reconcile cooldown")
	require.Equal(t, 1, storage.writes, "nothing changed, so nothing must be written")
}

func TestSubmissionSpecAppliesBypassOverride(t *testing.T) {
	t.Run("admin false replaces producer true without touching the stored spec", func(t *testing.T) {
		desire := newDesire()
		desire.Spec.Stack.Properties.BypassStackOutOfSyncError = ptr.To(true)
		desire.Spec.AdminOverrides.ByPassOutOfSyncError = ptr.To(false)
		before := desire.Spec.DeepCopy()

		submitted := submissionSpec(desire.Spec)
		require.Equal(t, ptr.To(false), submitted.Stack.Properties.BypassStackOutOfSyncError, "the admin override must be submitted")
		require.Equal(t, before, &desire.Spec, "the stored spec must not change")
		require.Equal(t, desire.Spec.Stack.Properties.Template, submitted.Stack.Properties.Template, "the rest of the stack must be submitted unchanged")
	})
	t.Run("admin true creates the stack properties when the producer has none", func(t *testing.T) {
		desire := newDesire()
		desire.Spec.Stack = nil
		desire.Spec.AdminOverrides.ByPassOutOfSyncError = ptr.To(true)

		submitted := submissionSpec(desire.Spec)
		require.NotNil(t, submitted.Stack, "the submitted stack must exist to carry the override")
		require.Equal(t, ptr.To(true), submitted.Stack.Properties.BypassStackOutOfSyncError, "the admin override must be submitted")
		require.Nil(t, desire.Spec.Stack, "the stored spec must not change")
	})
	t.Run("without an admin override the producer spec is submitted as is", func(t *testing.T) {
		desire := newDesire()
		desire.Spec.Stack.Properties.BypassStackOutOfSyncError = ptr.To(true)
		require.Equal(t, desire.Spec, submissionSpec(desire.Spec), "the producer spec must be submitted unchanged")
	})
}

func TestSyncOnceSubmitsAdminBypassOnApply(t *testing.T) {
	calls := 0
	controller, storage, _ := setup(t, func(request *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return httpResponse(request, http.StatusNotFound, `{"error":{"code":"ResourceNotFound"}}`), nil
		case 2:
			require.Equal(t, http.MethodPut, request.Method, "expected an Apply")
			var submitted armdeploymentstacks.DeploymentStack
			require.NoError(t, json.NewDecoder(request.Body).Decode(&submitted), "failed to decode the Apply body")
			require.NotNil(t, submitted.Properties, "the Apply body must have properties")
			require.Equal(t, ptr.To(true), submitted.Properties.BypassStackOutOfSyncError, "the Apply must carry the admin bypass override")
			return httpResponse(request, http.StatusCreated, `{"properties":{"provisioningState":"deploying","correlationId":"ours"}}`), nil
		default:
			t.Fatalf("unexpected Azure request %d: %s %s", calls, request.Method, request.URL)
			return nil, errors.New("unexpected Azure request")
		}
	})
	storage.doc.Spec.AdminOverrides.ByPassOutOfSyncError = ptr.To(true)

	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "sync failed")
	require.Equal(t, 2, calls, "expected a GET of the absent stack followed by an Apply")
	require.Nil(t, storage.doc.Spec.Stack.Properties.BypassStackOutOfSyncError, "the override must not be written into the producer's stack")
	require.Equal(t, ptr.To(true), storage.doc.Status.SubmittedBypassStackOutOfSyncError, "the submitted value must be recorded in status")
}

func TestSyncOnceSubmitsAdminBypassOnDelete(t *testing.T) {
	calls := 0
	controller, storage, _ := setup(t, func(request *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return httpResponse(request, http.StatusOK, `{"properties":{"provisioningState":"succeeded","correlationId":"theirs"}}`), nil
		case 2:
			require.Equal(t, http.MethodDelete, request.Method, "expected a Delete")
			require.Equal(t, "false", request.URL.Query().Get("bypassStackOutOfSyncError"), "the Delete must carry the admin bypass override, not the producer value")
			return httpResponse(request, http.StatusAccepted, ""), nil
		default:
			t.Fatalf("unexpected Azure request %d: %s %s", calls, request.Method, request.URL)
			return nil, errors.New("unexpected Azure request")
		}
	})
	storage.doc.Spec.Action = azureresourcesapi.DeploymentStackDesireActionTypeDelete
	storage.doc.Spec.Stack.Properties.BypassStackOutOfSyncError = ptr.To(true)
	storage.doc.Spec.AdminOverrides.ByPassOutOfSyncError = ptr.To(false)

	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "sync failed")
	require.Equal(t, 2, calls, "expected a GET of the stack followed by a Delete")
	require.Equal(t, ptr.To(true), storage.doc.Spec.Stack.Properties.BypassStackOutOfSyncError, "the producer's value must stay stored as is")
	require.Equal(t, ptr.To(false), storage.doc.Status.SubmittedBypassStackOutOfSyncError, "the submitted admin value must be recorded in status")
}

func TestSyncOnceKeepsSubmittedBypassUntilTheNextSubmission(t *testing.T) {
	calls := 0
	controller, storage, clk := setup(t, func(request *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return httpResponse(request, http.StatusNotFound, `{"error":{"code":"ResourceNotFound"}}`), nil
		case 2:
			require.Equal(t, http.MethodPut, request.Method, "expected an Apply")
			return httpResponse(request, http.StatusCreated, `{"properties":{"provisioningState":"deploying","correlationId":"ours"}}`), nil
		case 3:
			require.Equal(t, http.MethodGet, request.Method, "expected an observation of the running Apply")
			return httpResponse(request, http.StatusOK, `{"properties":{"provisioningState":"succeeded","correlationId":"ours"}}`), nil
		default:
			t.Fatalf("unexpected Azure request %d: %s %s", calls, request.Method, request.URL)
			return nil, errors.New("unexpected Azure request")
		}
	})
	storage.doc.Spec.AdminOverrides.ByPassOutOfSyncError = ptr.To(true)

	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "submission sync failed")
	require.Equal(t, ptr.To(true), storage.doc.Status.SubmittedBypassStackOutOfSyncError, "the submitted value must be recorded")

	clk.Step(time.Second)
	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "observation sync failed")
	require.Equal(t, 3, calls, "expected the running Apply to be observed")
	require.Equal(t, 2, storage.writes, "expected the completed Apply to be recorded")
	require.Equal(t, ptr.To(true), storage.doc.Status.SubmittedBypassStackOutOfSyncError,
		"an observation must keep the value of the submission it observes")
}

func TestSyncOnceReplacesSubmittedBypassOnTheNextSubmission(t *testing.T) {
	controller, storage, _ := setup(t, func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodGet {
			return httpResponse(request, http.StatusNotFound, `{"error":{"code":"ResourceNotFound"}}`), nil
		}
		return httpResponse(request, http.StatusCreated, `{"properties":{"provisioningState":"deploying","correlationId":"ours"}}`), nil
	})
	// A previous submission sent the admin override, which has since been cleared, and the
	// producer sets no value.
	storage.doc.Status.SubmittedBypassStackOutOfSyncError = ptr.To(true)

	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "sync failed")
	require.Equal(t, 1, storage.writes, "expected the new submission to be recorded")
	require.Nil(t, storage.doc.Status.SubmittedBypassStackOutOfSyncError,
		"a submission that sends no value must replace the previously recorded one")
}

func TestSyncOnceSubmittedBypassDoesNotCauseRewrites(t *testing.T) {
	gets := 0
	controller, storage, clk := setup(t, func(request *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, request.Method, "ObserveOnly must only observe")
		gets++
		return httpResponse(request, http.StatusOK, `{"properties":{"provisioningState":"deploying","correlationId":"theirs"}}`), nil
	})
	storage.doc.Spec.AdminOverrides.ReconcileBehavior = ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly)
	storage.doc.Status.SubmittedBypassStackOutOfSyncError = ptr.To(true)

	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "first sync failed")
	require.Equal(t, 1, storage.writes, "the blocked observation must be recorded")
	require.Equal(t, ptr.To(true), storage.doc.Status.SubmittedBypassStackOutOfSyncError, "a write without a submission must keep the recorded value")

	clk.Step(time.Second)
	require.NoError(t, controller.SyncOnce(t.Context(), testKey), "second sync failed")
	require.Equal(t, 2, gets, "a running operation must be observed again")
	require.Equal(t, 1, storage.writes, "an unchanged observation must not be rewritten because of the recorded submitted value")
}
