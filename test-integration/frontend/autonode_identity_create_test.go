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

package frontend

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/internal/apitesting/coreapitesting"
	"github.com/Azure/ARO-HCP/internal/utils"
	"github.com/Azure/ARO-HCP/test-integration/utils/databasemutationhelpers"
	"github.com/Azure/ARO-HCP/test-integration/utils/integrationutils"
)

// TestCreateClusterRejectsAutoNodeIdentityWhenDisabled pins that a create
// supplying the "auto-node" data plane identity with AutoNode disabled is
// rejected before anything is persisted.
func TestCreateClusterRejectsAutoNodeIdentityWhenDisabled(t *testing.T) {
	defer integrationutils.VerifyNoNewGoLeaks(t)
	integrationutils.WithAndWithoutCosmos(t, testCreateClusterRejectsAutoNodeIdentityWhenDisabled)
}

func testCreateClusterRejectsAutoNodeIdentityWhenDisabled(t *testing.T, withMock bool) {
	ctx, cancel := context.WithCancel(t.Context())
	ctx = utils.ContextWithLogger(ctx, integrationutils.DefaultLogger(t))

	testInfo, err := integrationutils.NewIntegrationTestInfoFromEnv(ctx, t, withMock)
	require.NoError(t, err)

	frontendErrCh := make(chan error, 1)
	go func() {
		frontendErrCh <- testInfo.Frontend.Run(ctx)
	}()
	defer func() {
		cancel()
		require.NoError(t, <-frontendErrCh)
		testInfo.Cleanup(context.Background())
	}()

	err = integrationutils.WaitForHTTPReady(ctx, testInfo.FrontendURL+"/healthz")
	require.NoError(t, err)

	const scenarioDir = "artifacts/VersionCompliance/Cluster/autonode-enabled/"
	const subscriptionID = "6b690bec-0c16-4ecb-8f67-781caf40bba7"
	const clusterName = "autonode-disabled-identity"
	const resourceGroupName = "resourceGroupName"
	resourceID := clusterResourceID(clusterName)

	subscriptionJSON := metadataapi.Must(artifacts.ReadFile(scenarioDir + "subscription.json"))
	accessor := databasemutationhelpers.NewVersionedHTTPTestAccessor(testInfo.FrontendURL, v20270201)
	require.NoError(t, accessor.CreateOrUpdate(ctx, "/subscriptions/"+subscriptionID, subscriptionJSON))
	require.NoError(t, testInfo.WaitForFrontendCaches(ctx))

	var payload map[string]any
	require.NoError(t, json.Unmarshal(metadataapi.Must(artifacts.ReadFile(scenarioDir+"request.json")), &payload))
	payload["name"] = clusterName
	properties, ok := payload["properties"].(map[string]any)
	require.True(t, ok, "the request fixture must have a properties object")
	properties["autoNode"] = map[string]any{"mode": "Disabled"}
	platform, ok := properties["platform"].(map[string]any)
	require.True(t, ok, "the request fixture must have a properties.platform object")
	operatorsAuthentication, ok := platform["operatorsAuthentication"].(map[string]any)
	require.True(t, ok, "the request fixture must have a properties.platform.operatorsAuthentication object")
	userAssignedIdentities, ok := operatorsAuthentication["userAssignedIdentities"].(map[string]any)
	require.True(t, ok, "the request fixture must have a properties.platform.operatorsAuthentication.userAssignedIdentities object")
	dataPlaneOperators, ok := userAssignedIdentities["dataPlaneOperators"].(map[string]any)
	require.True(t, ok, "the request fixture must have a properties.platform.operatorsAuthentication.userAssignedIdentities.dataPlaneOperators object")
	require.Contains(t, dataPlaneOperators, "auto-node",
		"the request fixture must supply the properties.platform.operatorsAuthentication.userAssignedIdentities.dataPlaneOperators[auto-node] identity")
	body, err := json.Marshal(payload)
	require.NoError(t, err)

	request, err := http.NewRequestWithContext(ctx, http.MethodPut, testInfo.FrontendURL+resourceID+"?api-version="+v20270201, bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(coreapi.HeaderNameARMResourceSystemData, "{}")
	request.Header.Set(coreapi.HeaderNameHomeTenantID, coreapitesting.TestTenantID)
	request.Header.Set(coreapi.HeaderNameIdentityURL, coreapitesting.TestManagedIdentitiesDataPlaneIdentityURL)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	responseBody, err := io.ReadAll(response.Body)
	require.NoError(t, response.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, response.StatusCode, "CREATE response: %s", responseBody)
	const autoNodeIdentityTarget = "properties.platform.operatorsAuthentication.userAssignedIdentities.dataPlaneOperators[auto-node]"
	var armError struct {
		Error *coreapi.CloudErrorBody `json:"error"`
	}
	require.NoError(t, json.Unmarshal(responseBody, &armError), "CREATE response: %s", responseBody)
	require.NotNil(t, armError.Error, "the CREATE response must carry an ARM error body: %s", responseBody)
	errorBodies := append([]coreapi.CloudErrorBody{*armError.Error}, armError.Error.Details...)
	var autoNodeError *coreapi.CloudErrorBody
	for i := range errorBodies {
		if errorBodies[i].Target == autoNodeIdentityTarget {
			autoNodeError = &errorBodies[i]
			break
		}
	}
	require.NotNil(t, autoNodeError, "the CREATE error must target %s, got: %s", autoNodeIdentityTarget, responseBody)
	require.Contains(t, autoNodeError.Message, "must not be supplied when its feature is disabled",
		"the CREATE error at %s must explain the disabled-feature rejection, got: %s", autoNodeIdentityTarget, responseBody)

	_, err = testInfo.ResourcesDBClient().HCPClusters(subscriptionID, resourceGroupName).Get(ctx, clusterName)
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "a rejected CREATE must not persist the cluster, got: %v", err)

	iterator := testInfo.ResourcesDBClient().Operations(subscriptionID).ListActiveOperations(&corecosmosstorage.ResourcesDBClientListActiveOperationDocsOptions{
		ExternalID:      metadataapi.Must(azcorearm.ParseResourceID(resourceID)),
		IncludeTerminal: true,
	})
	var operationIDs []string
	for id := range iterator.Items(ctx) {
		operationIDs = append(operationIDs, id)
	}
	require.NoError(t, iterator.GetError())
	require.Empty(t, operationIDs, "a rejected CREATE must not persist an operation")
}
