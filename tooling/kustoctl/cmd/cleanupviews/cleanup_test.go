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

package cleanupviews

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
)

type testCredential struct{}

func (testCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "test-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newTestClient(t *testing.T, transport transportFunc) *armresources.Client {
	t.Helper()
	client, err := armresources.NewClient("test-subscription", testCredential{}, &azcorearm.ClientOptions{
		ClientOptions: azcore.ClientOptions{
			Transport: transport,
			Retry:     policy.RetryOptions{MaxRetries: -1},
			Cloud: cloud.Configuration{
				Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
					cloud.ResourceManager: {Endpoint: "https://arm.example.test", Audience: "https://arm.example.test"},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func response(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func testOptions() *options {
	return &options{
		subscriptionID: "test-subscription",
		resourceGroup:  "test-rg",
		cluster:        "test-cluster",
		database:       "AllAroHcpLogs",
		enabled:        true,
	}
}

func TestCleanupWaitsForDeletionBeforeDeletingNextScript(t *testing.T) {
	var pending bool
	var deleted, polled int
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		switch req.Method {
		case http.MethodDelete:
			if pending {
				return nil, errors.New("started another deletion before the previous deletion finished")
			}
			expectedPrefix := "/subscriptions/test-subscription/resourceGroups/test-rg/providers/Microsoft.Kusto/clusters/test-cluster/databases/AllAroHcpLogs/scripts/"
			if !strings.HasPrefix(req.URL.Path, expectedPrefix) {
				return nil, fmt.Errorf("deletion escaped the configured script scope: %s", req.URL.Path)
			}
			if path.Base(req.URL.Path) == "hcpContainerLogsView-script" {
				return nil, errors.New("attempted to delete the retained consolidated script")
			}
			if req.URL.Query().Get("api-version") != "2024-04-13" {
				return nil, fmt.Errorf("unexpected script API version: %s", req.URL.RawQuery)
			}
			pending = true
			deleted++
			resp := response(req, http.StatusAccepted, `{"status":"InProgress"}`)
			resp.Header.Set("Azure-AsyncOperation", "https://arm.example.test/operations/delete-view")
			return resp, nil
		case http.MethodGet:
			if req.URL.Path != "/operations/delete-view" || !pending {
				return nil, fmt.Errorf("unexpected polling request: %s", req.URL.Path)
			}
			pending = false
			polled++
			return response(req, http.StatusOK, `{"status":"Succeeded"}`), nil
		default:
			return nil, fmt.Errorf("unexpected request method: %s", req.Method)
		}
	})

	if err := cleanup(t.Context(), testOptions(), client); err != nil {
		t.Fatal(err)
	}
	if deleted != 11 || polled != deleted || pending {
		t.Fatalf("expected 11 completed, sequential deletions; deleted=%d polled=%d pending=%v", deleted, polled, pending)
	}
}

func TestCleanupContinuesWhenScriptsAreAlreadyAbsent(t *testing.T) {
	var calls int
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodDelete {
			return nil, fmt.Errorf("unexpected request method: %s", req.Method)
		}
		calls++
		return response(req, http.StatusNotFound, `{"error":{"code":"ResourceNotFound","message":"Already absent"}}`), nil
	})
	if err := cleanup(t.Context(), testOptions(), client); err != nil {
		t.Fatal(err)
	}
	if calls != 11 {
		t.Fatalf("expected cleanup to check all 11 obsolete registrations, got %d requests", calls)
	}
}

func TestCleanupStopsOnAuthorizationFailure(t *testing.T) {
	var calls int
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return response(req, http.StatusNotFound, `{"error":{"code":"ResourceNotFound"}}`), nil
		}
		return response(req, http.StatusForbidden, `{"error":{"code":"AuthorizationFailed","message":"Denied"}}`), nil
	})
	err := cleanup(t.Context(), testOptions(), client)
	var responseError *azcore.ResponseError
	if !errors.As(err, &responseError) || responseError.StatusCode != http.StatusForbidden {
		t.Fatalf("expected authorization failure, got %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected cleanup to stop after the failed deletion, got %d requests", calls)
	}
}

func TestCleanupStopsOnAsynchronousDeletionFailure(t *testing.T) {
	var deleted int
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodDelete {
			deleted++
			resp := response(req, http.StatusAccepted, `{"status":"InProgress"}`)
			resp.Header.Set("Azure-AsyncOperation", "https://arm.example.test/operations/delete-view")
			return resp, nil
		}
		return response(req, http.StatusOK, `{"status":"Failed","error":{"code":"DeletionFailed","message":"Deletion did not finish"}}`), nil
	})
	err := cleanup(t.Context(), testOptions(), client)
	if err == nil || !strings.Contains(err.Error(), "DeletionFailed") {
		t.Fatalf("expected asynchronous deletion failure, got %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected cleanup to stop after the failed operation, got %d deletions", deleted)
	}
}

func TestCleanupDryRunDoesNotUseAzure(t *testing.T) {
	opts := testOptions()
	opts.dryRun = true
	if err := cleanup(t.Context(), opts, nil); err != nil {
		t.Fatal(err)
	}
}

func TestUnmanagedInstanceDoesNotUseAzure(t *testing.T) {
	if err := (&options{enabled: false}).run(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestValidateRejectsScopeTraversal(t *testing.T) {
	opts := testOptions()
	opts.database = "../ServiceLogs"
	if err := opts.validate(); err == nil {
		t.Fatal("expected invalid database path to be rejected")
	}
}
