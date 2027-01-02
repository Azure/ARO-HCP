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

package deploymentstackdesire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"

	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/azureresourcesapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/azureresourcescosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/azureresourcescosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	testResourceGroup = "rg"
	testDesireName    = "deny-assignments-over-mrg"
	otherDesireName   = "mock-fpa-role-assignments-over-mrg"
)

// testDesireRef identifies one seeded desire.
type testDesireRef struct {
	subscriptionID, resourceGroup, cluster, name string
}

func (r testDesireRef) resourceID() string {
	return metadataapi.Must(azureresourcesapihelpers.ToClusterScopedDeploymentStackDesireResourceID(r.subscriptionID, r.resourceGroup, r.cluster, r.name)).String()
}

var (
	desireA     = testDesireRef{subscriptionID: "00000000-0000-0000-0000-00000000000a", resourceGroup: testResourceGroup, cluster: "cluster-a", name: testDesireName}
	desireB     = testDesireRef{subscriptionID: "00000000-0000-0000-0000-00000000000b", resourceGroup: testResourceGroup, cluster: "cluster-b", name: testDesireName}
	otherDesire = testDesireRef{subscriptionID: "00000000-0000-0000-0000-00000000000a", resourceGroup: testResourceGroup, cluster: "cluster-a", name: otherDesireName}
	// desireC shares desireA's subscription but lives in another resource group. It is only
	// seeded by the AncestorTypeAndName tests.
	desireC = testDesireRef{subscriptionID: "00000000-0000-0000-0000-00000000000a", resourceGroup: "other-rg", cluster: "cluster-c", name: testDesireName}
)

func newTestDesire(ref testDesireRef) *azureresourcesapi.DeploymentStackDesire {
	return &azureresourcesapi.DeploymentStackDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   metadataapi.Must(azureresourcesapihelpers.ToClusterScopedDeploymentStackDesireResourceID(ref.subscriptionID, ref.resourceGroup, ref.cluster, ref.name)),
			PartitionKey: strings.ToLower(ref.subscriptionID),
		},
		Spec: azureresourcesapi.DeploymentStackDesireSpec{
			Action:            azureresourcesapi.DeploymentStackDesireActionTypeApply,
			ReconcileBehavior: azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted,
		},
	}
}

// newTestDB seeds desireA, desireB and otherDesire. desireA starts with a bypass override so
// tests can check that the reconcile behavior endpoint leaves it alone.
func newTestDB(t *testing.T, extra ...testDesireRef) *azureresourcescosmosstoragetesting.MockAzureResourcesDBClient {
	t.Helper()
	a := newTestDesire(desireA)
	a.Spec.AdminOverrides.ByPassOutOfSyncError = ptr.To(true)
	resources := []any{a, newTestDesire(desireB), newTestDesire(otherDesire)}
	for _, ref := range extra {
		resources = append(resources, newTestDesire(ref))
	}
	db, err := azureresourcescosmosstoragetesting.NewMockAzureResourcesDBClientWithResources(testContext(t), resources)
	require.NoError(t, err, "failed to seed the desires")
	return db
}

func testContext(t *testing.T) context.Context {
	return utils.ContextWithLogger(context.Background(), testr.New(t))
}

func getDesire(t *testing.T, db *azureresourcescosmosstoragetesting.MockAzureResourcesDBClient, ref testDesireRef) *azureresourcesapi.DeploymentStackDesire {
	t.Helper()
	crud, err := db.DeploymentStackDesiresForCluster(ref.subscriptionID, ref.resourceGroup, ref.cluster)
	require.NoError(t, err, "failed to get the desire CRUD")
	desire, err := crud.Get(testContext(t), ref.name)
	require.NoError(t, err, "failed to read desire %s", ref.resourceID())
	return desire
}

type servable interface {
	ServeHTTP(http.ResponseWriter, *http.Request) error
}

func serve(t *testing.T, handler servable, query, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/admin/v1/deploymentstackdesires/override"+query, strings.NewReader(body)).WithContext(testContext(t))
	recorder := httptest.NewRecorder()
	return recorder, handler.ServeHTTP(recorder, request)
}

func decodeResponse[T comparable](t *testing.T, recorder *httptest.ResponseRecorder) overrideResponse[T] {
	t.Helper()
	var response overrideResponse[T]
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response), "failed to decode the response: %s", recorder.Body.String())
	return response
}

// resourceIDSelectorJSON returns a ResourceID selector for ref.
func resourceIDSelectorJSON(ref testDesireRef) string {
	return fmt.Sprintf(`{"type":"ResourceID","resourceID":{"id":%q}}`, ref.resourceID())
}

// typeAndNameSelectorJSON returns a ResourceTypeAndName selector for name.
func typeAndNameSelectorJSON(name string) string {
	return fmt.Sprintf(`{"type":"ResourceTypeAndName","resourceTypeAndName":{"resourceType":%q,"name":%q}}`,
		azureresourcesapi.ClusterScopedDeploymentStackDesireResourceType.String(), name)
}

// setBody returns a Set request with the given selector and value.
func setBody(selector, valueField, value string) string {
	return fmt.Sprintf(`{"selector":%s,"action":"Set",%q:%s}`, selector, valueField, value)
}

// clearBody returns a Clear request with the given selector.
func clearBody(selector string) string {
	return fmt.Sprintf(`{"selector":%s,"action":"Clear"}`, selector)
}

func resourceIDBody(ref testDesireRef, valueField, value string) string {
	return setBody(resourceIDSelectorJSON(ref), valueField, value)
}

func typeAndNameBody(name, valueField, value string) string {
	return setBody(typeAndNameSelectorJSON(name), valueField, value)
}

func requireCloudError(t *testing.T, err error, wantStatus int, wantMessage string) {
	t.Helper()
	require.Error(t, err, "expected the request to be rejected")
	var cloudErr *coreapi.CloudError
	require.True(t, errors.As(err, &cloudErr), "expected a CloudError, got %T: %v", err, err)
	require.Equal(t, wantStatus, cloudErr.StatusCode, "unexpected status for error: %v", err)
	require.Contains(t, err.Error(), wantMessage, "unexpected error message")
}

func TestReconcileBehaviorOverrideByResourceID(t *testing.T) {
	db := newTestDB(t)
	handler := NewReconcileBehaviorOverrideHandler(db)

	recorder, err := serve(t, handler, "", resourceIDBody(desireA, "reconcileBehavior", `"ObserveOnly"`))
	require.NoError(t, err, "set request failed")
	require.Equal(t, http.StatusOK, recorder.Code, "unexpected status")
	response := decodeResponse[azureresourcesapi.DeploymentStackDesireReconcileBehavior](t, recorder)
	require.Equal(t, 1, response.MatchedCount, "expected exactly the selected desire")
	require.Equal(t, 1, response.ChangedCount, "expected the desire to change")
	require.Equal(t, resultChanged, response.Results[0].Result, "unexpected result")
	require.Nil(t, response.Results[0].PreviousOverride, "the desire had no reconcile behavior override")
	stored := getDesire(t, db, desireA)
	require.Equal(t, ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly), stored.Spec.AdminOverrides.ReconcileBehavior, "the override must be stored")
	require.Equal(t, ptr.To(true), stored.Spec.AdminOverrides.ByPassOutOfSyncError, "the other override must be left as stored")
	require.Equal(t, azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted, stored.Spec.ReconcileBehavior, "the producer's behavior must be left as stored")
	require.Nil(t, getDesire(t, db, desireB).Spec.AdminOverrides.ReconcileBehavior, "other desires must not change")

	recorder, err = serve(t, handler, "", resourceIDBody(desireA, "reconcileBehavior", `"ObserveOnly"`))
	require.NoError(t, err, "repeated request failed")
	response = decodeResponse[azureresourcesapi.DeploymentStackDesireReconcileBehavior](t, recorder)
	require.Equal(t, resultUnchanged, response.Results[0].Result, "a repeated request must not write")
	require.Equal(t, stored.CosmosETag, getDesire(t, db, desireA).CosmosETag, "a repeated request must not write")

	recorder, err = serve(t, handler, "", clearBody(resourceIDSelectorJSON(desireA)))
	require.NoError(t, err, "clear request failed")
	response = decodeResponse[azureresourcesapi.DeploymentStackDesireReconcileBehavior](t, recorder)
	require.Equal(t, resultChanged, response.Results[0].Result, "clearing must change the desire")
	require.Equal(t, ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly), response.Results[0].PreviousOverride, "the previous override must be reported")
	require.Nil(t, getDesire(t, db, desireA).Spec.AdminOverrides.ReconcileBehavior, "Clear must remove the override")
}

func TestBypassOverrideByResourceTypeAndName(t *testing.T) {
	db := newTestDB(t)
	handler := NewBypassStackOutOfSyncErrorOverrideHandler(db)

	recorder, err := serve(t, handler, "", typeAndNameBody(testDesireName, "bypassStackOutOfSyncError", `false`))
	require.NoError(t, err, "fan-out request failed")
	require.Equal(t, http.StatusOK, recorder.Code, "unexpected status")
	response := decodeResponse[bool](t, recorder)
	require.Equal(t, 2, response.MatchedCount, "expected the desire with that name under both clusters")
	require.Equal(t, 2, response.ChangedCount, "expected both desires to change")
	require.Equal(t, []string{desireA.resourceID(), desireB.resourceID()}, []string{response.Results[0].ResourceID, response.Results[1].ResourceID},
		"results must be sorted by resource ID")
	require.Equal(t, ptr.To(true), response.Results[0].PreviousOverride, "the previous override of desireA must be reported")
	require.Equal(t, ptr.To(false), getDesire(t, db, desireA).Spec.AdminOverrides.ByPassOutOfSyncError, "desireA must be updated")
	require.Equal(t, ptr.To(false), getDesire(t, db, desireB).Spec.AdminOverrides.ByPassOutOfSyncError, "desireB must be updated")
	require.Nil(t, getDesire(t, db, otherDesire).Spec.AdminOverrides.ByPassOutOfSyncError, "a desire with another name must not change")
}

func TestOverrideDryRunDoesNotWrite(t *testing.T) {
	db := newTestDB(t)
	before := getDesire(t, db, desireB)

	recorder, err := serve(t, NewReconcileBehaviorOverrideHandler(db), "?dryRun=true", typeAndNameBody(testDesireName, "reconcileBehavior", `"Suspended"`))
	require.NoError(t, err, "dry run failed")
	response := decodeResponse[azureresourcesapi.DeploymentStackDesireReconcileBehavior](t, recorder)
	require.True(t, response.DryRun, "the response must say it was a dry run")
	require.Equal(t, 2, response.ChangedCount, "the dry run must report what would change")
	for _, result := range response.Results {
		require.Equal(t, resultWouldChange, result.Result, "a dry run must not change %s", result.ResourceID)
	}
	after := getDesire(t, db, desireB)
	require.Equal(t, before.CosmosETag, after.CosmosETag, "a dry run must not write")
	require.Nil(t, after.Spec.AdminOverrides.ReconcileBehavior, "a dry run must not write")
}

func TestOverrideSelectorMatches(t *testing.T) {
	db := newTestDB(t)
	handler := NewBypassStackOutOfSyncErrorOverrideHandler(db)

	missing := testDesireRef{subscriptionID: desireA.subscriptionID, resourceGroup: desireA.resourceGroup, cluster: desireA.cluster, name: "missing"}
	_, err := serve(t, handler, "", resourceIDBody(missing, "bypassStackOutOfSyncError", `true`))
	requireCloudError(t, err, http.StatusNotFound, "not found")

	recorder, err := serve(t, handler, "", typeAndNameBody("missing", "bypassStackOutOfSyncError", `true`))
	require.NoError(t, err, "a fan-out matching nothing must not fail")
	response := decodeResponse[bool](t, recorder)
	require.Zero(t, response.MatchedCount, "nothing must match")
	require.Empty(t, response.Results, "nothing must be reported")
}

func TestOverrideRequestValidation(t *testing.T) {
	desireType := azureresourcesapi.ClusterScopedDeploymentStackDesireResourceType.String()
	for _, test := range []struct {
		name        string
		bypass      bool
		query       string
		body        string
		wantMessage string
	}{
		{name: "not an object", body: `[]`, wantMessage: "invalid JSON body"},
		{name: "null body", body: `null`, wantMessage: "action is required"},
		{name: "trailing data", body: resourceIDBody(desireA, "reconcileBehavior", `"Suspended"`) + `{}`, wantMessage: "trailing data"},
		{name: "unknown field", body: setBody(resourceIDSelectorJSON(desireA), "reconcileBehavior", `"Suspended","reason":"x"`), wantMessage: `unknown field "reason"`},
		{name: "missing action", body: fmt.Sprintf(`{"selector":%s,"reconcileBehavior":"Suspended"}`, resourceIDSelectorJSON(desireA)), wantMessage: "action is required"},
		{name: "unknown action", body: fmt.Sprintf(`{"selector":%s,"action":"Unset"}`, resourceIDSelectorJSON(desireA)), wantMessage: `unknown action "Unset"`},
		{name: "set without a value", body: fmt.Sprintf(`{"selector":%s,"action":"Set"}`, resourceIDSelectorJSON(desireA)), wantMessage: `"reconcileBehavior" is required for action "Set"`},
		{name: "set with a null value", body: resourceIDBody(desireA, "reconcileBehavior", `null`), wantMessage: `"reconcileBehavior" is required for action "Set"`},
		{name: "clear with a value", body: fmt.Sprintf(`{"selector":%s,"action":"Clear","reconcileBehavior":"Suspended"}`, resourceIDSelectorJSON(desireA)), wantMessage: `"reconcileBehavior" must not be set for action "Clear"`},
		{name: "missing selector", body: `{"action":"Set","reconcileBehavior":"Suspended"}`, wantMessage: "selector is required"},
		{name: "unknown selector field", body: setBody(fmt.Sprintf(`{"type":"ResourceID","resourceID":{"id":%q,"extra":1}}`, desireA.resourceID()), "reconcileBehavior", `"Suspended"`), wantMessage: "unknown field"},
		{name: "no selector member", body: setBody(`{"type":"ResourceID"}`, "reconcileBehavior", `"Suspended"`), wantMessage: "exactly one member, got 0"},
		{name: "two selector members", body: setBody(fmt.Sprintf(`{"type":"ResourceID","resourceID":{"id":%q},"resourceTypeAndName":{"resourceType":%q,"name":"x"}}`, desireA.resourceID(), desireType), "reconcileBehavior", `"Suspended"`), wantMessage: "exactly one member, got 2"},
		{name: "member does not match type", body: setBody(fmt.Sprintf(`{"type":"ResourceID","resourceTypeAndName":{"resourceType":%q,"name":"x"}}`, desireType), "reconcileBehavior", `"Suspended"`), wantMessage: "requires the resourceID member"},
		{name: "unknown selector type", body: setBody(`{"type":"Cluster","resourceID":{"id":"x"}}`, "reconcileBehavior", `"Suspended"`), wantMessage: "unknown selector type"},
		{name: "invalid resource ID", body: setBody(`{"type":"ResourceID","resourceID":{"id":"not-an-id"}}`, "reconcileBehavior", `"Suspended"`), wantMessage: "not a valid resource ID"},
		{name: "resource ID of another type", body: setBody(`{"type":"ResourceID","resourceID":{"id":"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/c"}}`, "reconcileBehavior", `"Suspended"`), wantMessage: "must identify a"},
		{name: "resource type of another type", body: setBody(`{"type":"ResourceTypeAndName","resourceTypeAndName":{"resourceType":"Microsoft.RedHatOpenShift/hcpOpenShiftClusters","name":"x"}}`, "reconcileBehavior", `"Suspended"`), wantMessage: "resourceType must be"},
		{name: "empty name", body: setBody(fmt.Sprintf(`{"type":"ResourceTypeAndName","resourceTypeAndName":{"resourceType":%q,"name":" "}}`, desireType), "reconcileBehavior", `"Suspended"`), wantMessage: "name is required"},
		{name: "unrestricted cannot be an override", body: resourceIDBody(desireA, "reconcileBehavior", `"Unrestricted"`), wantMessage: "to remove the override"},
		{name: "unknown reconcile behavior", body: resourceIDBody(desireA, "reconcileBehavior", `"Paused"`), wantMessage: "unsupported reconcileBehavior"},
		{name: "non-boolean bypass", bypass: true, body: resourceIDBody(desireA, "bypassStackOutOfSyncError", `"yes"`), wantMessage: "invalid JSON body"},
		{name: "bypass set without a value", bypass: true, body: fmt.Sprintf(`{"selector":%s,"action":"Set"}`, resourceIDSelectorJSON(desireA)), wantMessage: `"bypassStackOutOfSyncError" is required for action "Set"`},
		{name: "value field of the other endpoint", bypass: true, body: resourceIDBody(desireA, "reconcileBehavior", `"Suspended"`), wantMessage: `unknown field "reconcileBehavior"`},
		{name: "invalid dryRun", query: "?dryRun=maybe", body: resourceIDBody(desireA, "reconcileBehavior", `"Suspended"`), wantMessage: "invalid dryRun"},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := newTestDB(t)
			before := getDesire(t, db, desireA)
			var handler servable = NewReconcileBehaviorOverrideHandler(db)
			if test.bypass {
				handler = NewBypassStackOutOfSyncErrorOverrideHandler(db)
			}
			_, err := serve(t, handler, test.query, test.body)
			requireCloudError(t, err, http.StatusBadRequest, test.wantMessage)
			require.Equal(t, before.CosmosETag, getDesire(t, db, desireA).CosmosETag, "a rejected request must not write")
		})
	}
}

// conflictingDB fails every replace of desires under conflictingCluster with an ETag conflict,
// as if another writer changed them after they were read.
type conflictingDB struct {
	*azureresourcescosmosstoragetesting.MockAzureResourcesDBClient
	conflictingCluster string
}

func (db conflictingDB) DeploymentStackDesiresFor(parent azureresourcescosmosstorage.DeploymentStackDesireScope) (cosmosstorageutils.ResourceCRUD[azureresourcesapi.DeploymentStackDesire, *azureresourcesapi.DeploymentStackDesire], error) {
	crud, err := db.MockAzureResourcesDBClient.DeploymentStackDesiresFor(parent)
	if err != nil || !strings.EqualFold(parent.ResourceID().Name, db.conflictingCluster) {
		return crud, err
	}
	return conflictingCRUD{ResourceCRUD: crud}, nil
}

type conflictingCRUD struct {
	cosmosstorageutils.ResourceCRUD[azureresourcesapi.DeploymentStackDesire, *azureresourcesapi.DeploymentStackDesire]
}

func (conflictingCRUD) Replace(context.Context, *azureresourcesapi.DeploymentStackDesire, *azcosmos.ItemOptions) (*azureresourcesapi.DeploymentStackDesire, error) {
	return nil, &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed}
}

func TestOverrideReportsConflictsPerDesire(t *testing.T) {
	db := newTestDB(t)
	handler := NewReconcileBehaviorOverrideHandler(conflictingDB{MockAzureResourcesDBClient: db, conflictingCluster: desireB.cluster})

	recorder, err := serve(t, handler, "", typeAndNameBody(testDesireName, "reconcileBehavior", `"ApplyBlocked"`))
	require.NoError(t, err, "a per-desire conflict must be reported in the response, not as a request error")
	require.Equal(t, http.StatusConflict, recorder.Code, "a conflict must be reported with 409")
	response := decodeResponse[azureresourcesapi.DeploymentStackDesireReconcileBehavior](t, recorder)
	require.Equal(t, 1, response.ChangedCount, "the desire without a conflict must still change")
	require.Equal(t, 1, response.FailedCount, "the conflicting desire must be reported as failed")
	require.Equal(t, resultChanged, response.Results[0].Result, "desireA must change")
	require.Equal(t, resultFailed, response.Results[1].Result, "desireB must fail")
	require.Equal(t, coreapi.CloudErrorCodeConflict, response.Results[1].Code, "the failure must be a conflict")
	require.Equal(t, ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehaviorApplyBlocked), getDesire(t, db, desireA).Spec.AdminOverrides.ReconcileBehavior, "desireA must be updated")
	require.Nil(t, getDesire(t, db, desireB).Spec.AdminOverrides.ReconcileBehavior, "desireB must not be updated")
}

// TestOverrideSelectorIsCaseInsensitive checks that resource IDs, resource types and names are
// matched case-insensitively, as ARM requires.
func TestOverrideSelectorIsCaseInsensitive(t *testing.T) {
	db := newTestDB(t)
	handler := NewBypassStackOutOfSyncErrorOverrideHandler(db)

	mixedCaseID := strings.ToUpper(desireA.resourceID())
	recorder, err := serve(t, handler, "", setBody(fmt.Sprintf(`{"type":"ResourceID","resourceID":{"id":%q}}`, mixedCaseID), "bypassStackOutOfSyncError", `false`))
	require.NoError(t, err, "an upper-case resource ID must match the desire")
	require.Equal(t, resultChanged, decodeResponse[bool](t, recorder).Results[0].Result, "the desire must change")
	require.Equal(t, ptr.To(false), getDesire(t, db, desireA).Spec.AdminOverrides.ByPassOutOfSyncError, "the desire must be updated")

	mixedCaseType := strings.ToUpper(azureresourcesapi.ClusterScopedDeploymentStackDesireResourceType.String())
	recorder, err = serve(t, handler, "", setBody(fmt.Sprintf(`{"type":"ResourceTypeAndName","resourceTypeAndName":{"resourceType":%q,"name":%q}}`,
		mixedCaseType, strings.ToUpper(testDesireName)), "bypassStackOutOfSyncError", `true`))
	require.NoError(t, err, "an upper-case resource type and name must match")
	response := decodeResponse[bool](t, recorder)
	require.Equal(t, 2, response.MatchedCount, "both desires with that name must match regardless of case")
	require.Equal(t, 2, response.ChangedCount, "both desires must change")
}

// ancestorSelectorJSON returns an AncestorTypeAndName selector.
func ancestorSelectorJSON(ancestorID, name string) string {
	return fmt.Sprintf(`{"type":"AncestorTypeAndName","ancestorTypeAndName":{"ancestorID":%q,"resourceType":%q,"name":%q}}`,
		ancestorID, azureresourcesapi.ClusterScopedDeploymentStackDesireResourceType.String(), name)
}

func TestOverrideByAncestorTypeAndName(t *testing.T) {
	subscriptionA := "/subscriptions/" + desireA.subscriptionID
	for _, test := range []struct {
		name       string
		ancestorID string
		desire     string
		want       []testDesireRef
	}{
		{name: "subscription ancestor matches every cluster of the subscription", ancestorID: subscriptionA, desire: testDesireName, want: []testDesireRef{desireA, desireC}},
		{name: "resource group ancestor matches only its clusters", ancestorID: subscriptionA + "/resourceGroups/" + desireA.resourceGroup, desire: testDesireName, want: []testDesireRef{desireA}},
		{name: "ancestor ID is case-insensitive", ancestorID: strings.ToUpper(subscriptionA + "/resourceGroups/" + desireA.resourceGroup), desire: strings.ToUpper(testDesireName), want: []testDesireRef{desireA}},
		{name: "other names are not matched", ancestorID: subscriptionA, desire: otherDesireName, want: []testDesireRef{otherDesire}},
		{name: "matching nothing is not an error", ancestorID: subscriptionA, desire: "missing", want: nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := newTestDB(t, desireC)
			recorder, err := serve(t, NewReconcileBehaviorOverrideHandler(db), "", setBody(ancestorSelectorJSON(test.ancestorID, test.desire), "reconcileBehavior", `"Suspended"`))
			require.NoError(t, err, "ancestor request failed")
			response := decodeResponse[azureresourcesapi.DeploymentStackDesireReconcileBehavior](t, recorder)
			var gotIDs, wantIDs []string
			for _, result := range response.Results {
				gotIDs = append(gotIDs, strings.ToLower(result.ResourceID))
			}
			for _, ref := range test.want {
				wantIDs = append(wantIDs, strings.ToLower(ref.resourceID()))
			}
			require.ElementsMatch(t, wantIDs, gotIDs, "unexpected matched desires")
			for _, ref := range []testDesireRef{desireA, desireB, desireC, otherDesire} {
				override := getDesire(t, db, ref).Spec.AdminOverrides.ReconcileBehavior
				if slices.Contains(test.want, ref) {
					require.Equal(t, ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehaviorSuspended), override, "matched desire %s must be updated", ref.resourceID())
				} else {
					require.Nil(t, override, "desire %s outside the selection must not change", ref.resourceID())
				}
			}
		})
	}
}

func TestOverrideAncestorValidation(t *testing.T) {
	for _, test := range []struct {
		name        string
		ancestorID  string
		wantMessage string
	}{
		{name: "direct parent", ancestorID: "/subscriptions/" + desireA.subscriptionID + "/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-a", wantMessage: `use the "ResourceID" selector`},
		{name: "resource of another provider", ancestorID: "/subscriptions/" + desireA.subscriptionID + "/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm", wantMessage: "is not an ancestor"},
		{name: "invalid ancestor ID", ancestorID: "not-an-id", wantMessage: "not a valid resource ID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := newTestDB(t)
			_, err := serve(t, NewReconcileBehaviorOverrideHandler(db), "", setBody(ancestorSelectorJSON(test.ancestorID, testDesireName), "reconcileBehavior", `"Suspended"`))
			requireCloudError(t, err, http.StatusBadRequest, test.wantMessage)
		})
	}
}
