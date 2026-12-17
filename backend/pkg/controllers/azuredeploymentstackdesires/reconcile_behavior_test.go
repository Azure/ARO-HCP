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
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/utils/ptr"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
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
