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
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
)

func assignmentScopeTestClient(t *testing.T, handler func(*http.Request) (*http.Response, error)) *armresources.ResourceGroupsClient {
	t.Helper()
	client, err := armresources.NewResourceGroupsClient(fakeSubscriptionID, &azfake.TokenCredential{}, &azcorearm.ClientOptions{
		ClientOptions: azcore.ClientOptions{
			Transport: &fakeTransport{do: handler},
			Retry:     policy.RetryOptions{MaxRetries: -1},
			Cloud: cloud.Configuration{
				ActiveDirectoryAuthorityHost: "https://login.microsoftonline.com/",
				Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
					cloud.ResourceManager: {
						Audience: "https://management.fake.example.com/.default",
						Endpoint: "https://management.fake.example.com",
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func assignmentScopeJSONResponse(status int, code string) (*http.Response, error) {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"` + code + `","message":"offline stub"}}`)),
	}, nil
}

// TestAssignmentScopeGone covers the scope-existence oracle that classifies
// 403s from role-assignment deletes: cleanup deletes a resource group after
// the assignments scoped inside it are gone, and ARM answers those deletes
// with 403 AuthorizationFailed instead of 404.
func TestAssignmentScopeGone(t *testing.T) {
	t.Parallel()

	const (
		kvScopedAssignmentID  = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg-scoped/providers/Microsoft.KeyVault/vaults/cust-kv-abc/providers/Microsoft.Authorization/roleAssignments/11111111-1111-1111-1111-111111111111"
		subScopedAssignmentID = "/subscriptions/00000000-0000-0000-0000-000000000000/providers/Microsoft.Authorization/roleAssignments/22222222-2222-2222-2222-222222222222"
	)

	t.Run("resource group deleted with the scope", func(t *testing.T) {
		var gotPath string
		client := assignmentScopeTestClient(t, func(req *http.Request) (*http.Response, error) {
			gotPath = req.URL.Path
			return assignmentScopeJSONResponse(http.StatusNotFound, "ResourceGroupNotFound")
		})
		gone, err := assignmentScopeGone(context.Background(), client, kvScopedAssignmentID)
		require.NoError(t, err)
		require.True(t, gone, "an assignment under a deleted resource group is already deleted")
		require.Contains(t, strings.ToLower(gotPath), "/resourcegroups/rg-scoped", "the existence check must target the assignment's resource group")
	})

	t.Run("resource group still exists", func(t *testing.T) {
		client := assignmentScopeTestClient(t, func(*http.Request) (*http.Response, error) {
			return assignmentScopeJSONResponse(http.StatusOK, "OK")
		})
		gone, err := assignmentScopeGone(context.Background(), client, kvScopedAssignmentID)
		require.NoError(t, err)
		require.False(t, gone, "a live scope means the 403 is a real authorization failure")
	})

	t.Run("subscription scope is never checked", func(t *testing.T) {
		client := assignmentScopeTestClient(t, func(req *http.Request) (*http.Response, error) {
			t.Fatalf("subscription-scoped assignments must not trigger an API call, got %s", req.URL.Path)
			return nil, nil
		})
		gone, err := assignmentScopeGone(context.Background(), client, subScopedAssignmentID)
		require.NoError(t, err)
		require.False(t, gone, "a subscription scope cannot disappear")
	})

	t.Run("existence check failure propagates", func(t *testing.T) {
		client := assignmentScopeTestClient(t, func(*http.Request) (*http.Response, error) {
			return assignmentScopeJSONResponse(http.StatusInternalServerError, "InternalServerError")
		})
		gone, err := assignmentScopeGone(context.Background(), client, kvScopedAssignmentID)
		require.Error(t, err)
		require.False(t, gone, "an inconclusive check must not classify the assignment as deleted")
	})

	t.Run("unparseable assignment id", func(t *testing.T) {
		client := assignmentScopeTestClient(t, func(*http.Request) (*http.Response, error) {
			t.Fatal("an unparseable ID must fail before any API call")
			return nil, nil
		})
		gone, err := assignmentScopeGone(context.Background(), client, "not-an-arm-id")
		require.Error(t, err)
		require.False(t, gone)
	})
}
