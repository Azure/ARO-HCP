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
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/tooling/templatize/pkg/azclient"
)

const frontendHost = "my-frontend.example.com:8443"

type fakeTransport struct {
	do func(*http.Request) (*http.Response, error)
}

func (f *fakeTransport) Do(req *http.Request) (*http.Response, error) {
	return f.do(req)
}

func newTestPipelineWithPolicies(pol policy.Policy, transport *fakeTransport, policies []policy.Policy) runtime.Pipeline {
	perCall := append([]policy.Policy{pol}, policies...)
	return runtime.NewPipeline("test", "v0.0.0",
		runtime.PipelineOptions{
			PerCall: perCall,
		},
		&policy.ClientOptions{
			Transport: transport,
			// MaxRetries: -1 disables the SDK's built-in retry (0 is "use default 3")
			Retry: policy.RetryOptions{MaxRetries: -1},
		},
	)
}

func newTestPipeline(pol policy.Policy, transport *fakeTransport) runtime.Pipeline {
	return runtime.NewPipeline("test", "v0.0.0",
		runtime.PipelineOptions{
			PerCall: []policy.Policy{pol},
		},
		&policy.ClientOptions{
			Transport: transport,
			// MaxRetries: -1 disables the SDK's built-in retry (0 is "use default 3")
			Retry: policy.RetryOptions{MaxRetries: -1},
		},
	)
}

func okResponse() (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       http.NoBody,
	}, nil
}

func TestParseResourceGroupFromPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		path       string
		wantSubID  string
		wantRGName string
	}{
		{
			name:       "standard ARM path",
			path:       "/subscriptions/sub-id/resourceGroups/rg-name/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/my-cluster",
			wantSubID:  "sub-id",
			wantRGName: "rg-name",
		},
		{
			name:       "uppercase segments",
			path:       "/SUBSCRIPTIONS/sub-id/RESOURCEGROUPS/rg-name/providers/foo",
			wantSubID:  "sub-id",
			wantRGName: "rg-name",
		},
		{
			name:       "mixed case segments",
			path:       "/Subscriptions/sub-id/ResourceGroups/rg-name",
			wantSubID:  "sub-id",
			wantRGName: "rg-name",
		},
		{
			name:       "no resourceGroups segment",
			path:       "/subscriptions/sub-id/providers/Microsoft.RedHatOpenShift",
			wantSubID:  "sub-id",
			wantRGName: "",
		},
		{
			name:       "no subscriptions segment",
			path:       "/resourceGroups/rg-name/providers/foo",
			wantSubID:  "",
			wantRGName: "rg-name",
		},
		{
			name:       "empty path",
			path:       "",
			wantSubID:  "",
			wantRGName: "",
		},
		{
			name:       "root path",
			path:       "/",
			wantSubID:  "",
			wantRGName: "",
		},
		{
			name:       "subscriptions keyword without trailing value",
			path:       "/subscriptions",
			wantSubID:  "",
			wantRGName: "",
		},
		{
			name:       "subscriptions keyword with trailing slash only",
			path:       "/subscriptions/",
			wantSubID:  "",
			wantRGName: "",
		},
		{
			name:       "UUID subscription ID",
			path:       "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/my-rg",
			wantSubID:  "00000000-0000-0000-0000-000000000000",
			wantRGName: "my-rg",
		},
		{
			name:       "resourceGroups keyword without trailing value",
			path:       "/subscriptions/sub-id/resourceGroups",
			wantSubID:  "sub-id",
			wantRGName: "",
		},
		{
			name:       "resourceGroups keyword with trailing slash only",
			path:       "/subscriptions/sub-id/resourceGroups/",
			wantSubID:  "sub-id",
			wantRGName: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			subID, rgName := parseResourceGroupFromPath(tt.path)
			assert.Equal(t, tt.wantSubID, subID)
			assert.Equal(t, tt.wantRGName, rgName)
		})
	}
}

func TestArmSystemDataPolicy(t *testing.T) {
	t.Setenv("FRONTEND_ADDRESS", "https://"+frontendHost)

	pol := &armSystemDataPolicy{}

	t.Run("sets headers for frontend requests", func(t *testing.T) {
		var capturedHeaders http.Header
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				capturedHeaders = r.Header.Clone()
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://"+frontendHost+"/subscriptions/sub-id/resourceGroups/rg")
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		systemData := capturedHeaders.Get(coreapi.HeaderNameARMResourceSystemData)
		assert.NotEmpty(t, systemData)
		assert.Contains(t, systemData, `"createdBy": "e2e-test"`)
		assert.Contains(t, systemData, `"createdByType": "Application"`)
		assert.Contains(t, systemData, `"createdAt":`)

		identityURL := capturedHeaders.Get(coreapi.HeaderNameIdentityURL)
		assert.Equal(t, "https://dummyhost.identity.azure.net", identityURL)
	})

	t.Run("does not set headers for non-frontend requests", func(t *testing.T) {
		var capturedHeaders http.Header
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				capturedHeaders = r.Header.Clone()
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://other-host.example.com/foo")
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Empty(t, capturedHeaders.Get(coreapi.HeaderNameARMResourceSystemData))
		assert.Empty(t, capturedHeaders.Get(coreapi.HeaderNameIdentityURL))
	})
}

type fakeResourceGroupClient struct {
	err error
}

func (f *fakeResourceGroupClient) Get(_ context.Context, _, _ string) error {
	return f.err
}

func TestResourceGroupValidationPreflightDoesNotConsumeCallerAttemptTracker(t *testing.T) {
	t.Setenv("FRONTEND_ADDRESS", "https://"+frontendHost)

	// Serve the resource group GET once as 503 so the Azure SDK retries it; the second attempt gets 200. The preflight validation policy runs before a PUT carries its own attempt tracker, so the tracker installed on the caller's context must not record any of those attempts.
	tracker := &requestAttemptTracker{}
	ctx := context.WithValue(context.Background(), requestAttemptTrackerKey{}, tracker)

	calls := 0
	transport := &fakeTransport{
		do: func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				body := io.NopCloser(strings.NewReader(`{"error":{"code":"ServiceUnavailable"}}`))
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: body, Request: r}, nil
			}
			// ARM's resource group GET returns 200 with properties once the RG exists. content-type
			// does not matter for the retry policy.
			return okResponse()
		},
	}

	opts := StandaloneARMClientOptions()
	opts.Transport = transport
	opts.Retry = policy.RetryOptions{MaxRetries: 2, RetryDelay: time.Millisecond, MaxRetryDelay: 5 * time.Millisecond}

	pol := &armResourceGroupValidationPolicy{rgClient: &defaultResourceGroupClient{cred: &azfake.TokenCredential{}, options: opts}}

	putTracker := &requestAttemptTracker{}
	putAttempts := 0
	pipeline := newTestPipelineWithPolicies(pol, &fakeTransport{do: func(r *http.Request) (*http.Response, error) {
		putAttempts++
		return &http.Response{
			StatusCode: http.StatusConflict,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"Conflict"}}`)),
			Request:    r,
		}, nil
	}}, []policy.Policy{&requestAttemptTrackerPolicy{}})
	putCtx := context.WithValue(ctx, requestAttemptTrackerKey{}, putTracker)
	req, err := runtime.NewRequest(putCtx, http.MethodPut, "https://"+frontendHost+"/subscriptions/sub-id/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster")
	require.NoError(t, err)

	resp, err := pipeline.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	conflictErr := &azcore.ResponseError{StatusCode: resp.StatusCode, ErrorCode: "Conflict"}
	got, err := resumeInFlightCreate(context.Background(), conflictErr, putTracker, "cluster", func(context.Context) (fakeResource, string, error) {
		return fakeResource{Name: "cluster-1"}, "Provisioning", nil
	})
	if !errors.Is(err, conflictErr) {
		t.Fatalf("resumeInFlightCreate() error = %v, want the original conflict error", err)
	}
	if got != nil {
		t.Fatalf("resumeInFlightCreate returned a poller for a PUT rejected on its first attempt: %T", got)
	}

	// With the preflight isolated, the caller's tracker is untouched and it cannot report a
	// RetriedAfterUnknownOutcome caused only by validation traffic.
	if tracker.Attempts() != 0 {
		t.Fatalf("caller attempt tracker recorded %d attempts from the preflight, want 0", tracker.Attempts())
	}
	if tracker.RetriedAfterUnknownOutcome() {
		t.Fatal("caller attempt tracker reported RetriedAfterUnknownOutcome from the preflight")
	}
	if calls < 2 {
		t.Fatalf("preflight validation made %d call(s), want at least 2 (503 then 200) to exercise the retry path", calls)
	}
	if putAttempts != 1 {
		t.Fatalf("expected the PUT transport to run exactly once, got %d", putAttempts)
	}
}

func TestArmResourceGroupValidationPolicy(t *testing.T) {
	t.Setenv("FRONTEND_ADDRESS", "https://"+frontendHost)

	tests := []struct {
		name string
		url  string
	}{
		{
			name: "passes through for non-frontend host",
			url:  "https://other.example.com/subscriptions/sub-id/resourceGroups/rg-name",
		},
		{
			name: "passes through when path has no resource group",
			url:  "https://" + frontendHost + "/providers/Microsoft.RedHatOpenShift",
		},
		{
			name: "passes through when path has subscription but no resource group",
			url:  "https://" + frontendHost + "/subscriptions/sub-id/providers/Microsoft.RedHatOpenShift",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pol := &armResourceGroupValidationPolicy{rgClient: &fakeResourceGroupClient{}}
			called := false
			transport := &fakeTransport{
				do: func(r *http.Request) (*http.Response, error) {
					called = true
					return okResponse()
				},
			}
			pipeline := newTestPipeline(pol, transport)
			req, err := runtime.NewRequest(context.Background(), http.MethodGet, tt.url)
			require.NoError(t, err)

			resp, err := pipeline.Do(req)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.True(t, called, "transport should have been called")
		})
	}

	t.Run("returns 404 CloudError when resource group does not exist", func(t *testing.T) {
		pol := &armResourceGroupValidationPolicy{
			rgClient: &fakeResourceGroupClient{
				err: &azcore.ResponseError{
					StatusCode: http.StatusNotFound,
					ErrorCode:  coreapi.CloudErrorCodeResourceGroupNotFound,
				},
			},
		}
		called := false
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				called = true
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://"+frontendHost+"/subscriptions/sub-id/resourceGroups/nonexistent-rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster")
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.False(t, called, "transport should not have been called")
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

		var cloudErr coreapi.CloudError
		err = json.NewDecoder(resp.Body).Decode(&cloudErr)
		require.NoError(t, err)
		assert.Equal(t, coreapi.CloudErrorCodeResourceGroupNotFound, cloudErr.Code)
		assert.Contains(t, cloudErr.Message, "nonexistent-rg")
	})

	t.Run("propagates non-ResourceGroupNotFound errors from resource group client", func(t *testing.T) {
		pol := &armResourceGroupValidationPolicy{
			rgClient: &fakeResourceGroupClient{
				err: &azcore.ResponseError{
					StatusCode: http.StatusForbidden,
					ErrorCode:  "AuthorizationFailed",
				},
			},
		}
		called := false
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				called = true
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://"+frontendHost+"/subscriptions/sub-id/resourceGroups/some-rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster")
		require.NoError(t, err)

		_, err = pipeline.Do(req)
		assert.Error(t, err)
		assert.False(t, called, "transport should not have been called")

		var respErr *azcore.ResponseError
		require.ErrorAs(t, err, &respErr)
		assert.Equal(t, http.StatusForbidden, respErr.StatusCode)
	})
}

func TestRequestIDPolicy(t *testing.T) {
	t.Setenv("FRONTEND_ADDRESS", "https://"+frontendHost)

	pol := &requestIDPolicy{}

	t.Run("generates UUIDs when headers are absent", func(t *testing.T) {
		var capturedHeaders http.Header
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				capturedHeaders = r.Header.Clone()
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://"+frontendHost+"/foo")
		require.NoError(t, err)

		_, err = pipeline.Do(req)
		require.NoError(t, err)

		correlationID := capturedHeaders.Get(coreapi.HeaderNameCorrelationRequestID)
		assert.NotEmpty(t, correlationID)
		_, uuidErr := uuid.Parse(correlationID)
		assert.NoError(t, uuidErr, "correlation ID should be a valid UUID")

		clientRequestID := capturedHeaders.Get(coreapi.HeaderNameClientRequestID)
		assert.NotEmpty(t, clientRequestID)
		_, uuidErr = uuid.Parse(clientRequestID)
		assert.NoError(t, uuidErr, "client request ID should be a valid UUID")

		assert.NotEqual(t, correlationID, clientRequestID, "correlation ID and client request ID should be different UUIDs")
	})

	t.Run("preserves existing headers", func(t *testing.T) {
		existingCorrelationID := "existing-correlation-id"
		existingClientRequestID := "existing-client-request-id"
		var capturedHeaders http.Header
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				capturedHeaders = r.Header.Clone()
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://"+frontendHost+"/foo")
		require.NoError(t, err)
		req.Raw().Header.Set(coreapi.HeaderNameCorrelationRequestID, existingCorrelationID)
		req.Raw().Header.Set(coreapi.HeaderNameClientRequestID, existingClientRequestID)

		_, err = pipeline.Do(req)
		require.NoError(t, err)

		assert.Equal(t, existingCorrelationID, capturedHeaders.Get(coreapi.HeaderNameCorrelationRequestID))
		assert.Equal(t, existingClientRequestID, capturedHeaders.Get(coreapi.HeaderNameClientRequestID))
	})

	t.Run("does not add headers for non-frontend requests", func(t *testing.T) {
		var capturedHeaders http.Header
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				capturedHeaders = r.Header.Clone()
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://other.example.com/foo")
		require.NoError(t, err)

		_, err = pipeline.Do(req)
		require.NoError(t, err)

		assert.Empty(t, capturedHeaders.Get(coreapi.HeaderNameCorrelationRequestID))
		assert.Empty(t, capturedHeaders.Get(coreapi.HeaderNameClientRequestID))
	})
}

func TestSanitizeAuthHeaderPolicy(t *testing.T) {
	t.Parallel()

	pol := &sanitizeAuthHeaderPolicy{}

	t.Run("redacts Authorization header on response", func(t *testing.T) {
		t.Parallel()
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{},
					Body:       http.NoBody,
					Request: &http.Request{
						Header: http.Header{
							"Authorization": []string{"Bearer super-secret-token"},
						},
					},
				}, nil
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://example.com/foo")
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.NotNil(t, resp.Request)
		assert.Equal(t, []string{"redacted"}, resp.Request.Header["Authorization"])
	})

	t.Run("handles nil response from transport error", func(t *testing.T) {
		t.Parallel()
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("connection refused")
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://example.com/foo")
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		assert.Error(t, err)
		assert.Nil(t, resp)
	})

	t.Run("handles response with nil Request", func(t *testing.T) {
		t.Parallel()
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{},
					Body:       http.NoBody,
					Request:    nil,
				}, nil
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://example.com/foo")
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Nil(t, resp.Request)
	})
}

func TestLROPollerRetryPolicy(t *testing.T) {
	t.Parallel()

	lroPath := "/subscriptions/sub-id/resourceGroups/rg/providers/Microsoft.Resources/deployments/my-deploy/operationStatuses/op-id"
	deploymentNotFoundResponse := func() (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(
				`{"error":{"code":"DeploymentNotFound","message":"Deployment could not be found."}}`,
			)),
		}, nil
	}
	unauthorizedResponse := func() (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header: http.Header{
				"Content-Type":     {"application/json"},
				"WWW-Authenticate": {`Bearer error="invalid_token"`},
			},
			Body: io.NopCloser(strings.NewReader(
				`{"error":{"code":"AuthenticationFailed","message":"Authentication failed."}}`,
			)),
		}, nil
	}
	newPolicyForTest := func(steps int) policy.Policy {
		return azclient.NewLROPollerRetryPolicy(&azclient.LROPollerRetryPolicyOptions{
			Backoff: &wait.Backoff{
				Duration: time.Millisecond,
				Factor:   2,
				Steps:    steps,
			},
		})
	}

	t.Run("passes through non-GET requests", func(t *testing.T) {
		t.Parallel()
		pol := azclient.NewLROPollerRetryPolicy(nil)
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodPost, "https://management.azure.com"+lroPath)
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("passes through non-matching paths", func(t *testing.T) {
		t.Parallel()
		pol := azclient.NewLROPollerRetryPolicy(nil)
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)

		t.Run("no deployments segment", func(t *testing.T) {
			req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://management.azure.com/subscriptions/sub-id/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm")
			require.NoError(t, err)

			resp, err := pipeline.Do(req)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})

		t.Run("no operationStatuses segment", func(t *testing.T) {
			req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://management.azure.com/subscriptions/sub-id/resourceGroups/rg/providers/Microsoft.Resources/deployments/my-deploy")
			require.NoError(t, err)

			resp, err := pipeline.Do(req)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})
	})

	t.Run("returns success on first attempt", func(t *testing.T) {
		t.Parallel()
		pol := newPolicyForTest(6)
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://management.azure.com"+lroPath)
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("retries DeploymentNotFound then succeeds", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := newPolicyForTest(6)
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				if callCount <= 2 {
					return deploymentNotFoundResponse()
				}
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://management.azure.com"+lroPath)
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, 3, callCount)
	})

	t.Run("exhausts retries on persistent DeploymentNotFound", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := newPolicyForTest(4)
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				return deploymentNotFoundResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://management.azure.com"+lroPath)
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		var responseErr *azcore.ResponseError
		require.ErrorAs(t, runtime.NewResponseError(resp), &responseErr)
		assert.Equal(t, "DeploymentNotFound", responseErr.ErrorCode)
		assert.Equal(t, 4, callCount)
	})

	t.Run("does not retry other 404 errors", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := newPolicyForTest(6)
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(
						`{"error":{"code":"ResourceGroupNotFound","message":"Resource group could not be found."}}`,
					)),
				}, nil
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://management.azure.com"+lroPath)
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Equal(t, 1, callCount)
	})

	t.Run("does not retry non-DeploymentNotFound errors", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := newPolicyForTest(6)
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				return nil, &azcore.ResponseError{
					StatusCode: http.StatusInternalServerError,
					ErrorCode:  "InternalServerError",
				}
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://management.azure.com"+lroPath)
		require.NoError(t, err)

		_, err = pipeline.Do(req)
		assert.Error(t, err)
		assert.Equal(t, 1, callCount)
	})

	t.Run("retries 401 Unauthorized then succeeds", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := newPolicyForTest(6)
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				if callCount == 1 {
					return unauthorizedResponse()
				}
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://management.azure.com"+lroPath)
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, 2, callCount)
	})

	t.Run("exhausts auth retries on persistent 401", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := newPolicyForTest(6)
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				return unauthorizedResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://management.azure.com"+lroPath)
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		var responseErr *azcore.ResponseError
		require.ErrorAs(t, runtime.NewResponseError(resp), &responseErr)
		assert.Equal(t, "AuthenticationFailed", responseErr.ErrorCode)
		assert.Equal(t, 2, callCount)
	})

	t.Run("retries mixed transient responses", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := newPolicyForTest(4)
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				switch callCount {
				case 1:
					return unauthorizedResponse()
				case 2, 3:
					return deploymentNotFoundResponse()
				}
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://management.azure.com"+lroPath)
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, 4, callCount)
	})

	t.Run("does not retry 401 on non-matching paths", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := azclient.NewLROPollerRetryPolicy(nil)
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				return nil, &azcore.ResponseError{
					StatusCode: http.StatusUnauthorized,
					ErrorCode:  "AuthenticationFailed",
				}
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://management.azure.com/subscriptions/sub-id/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm")
		require.NoError(t, err)

		_, err = pipeline.Do(req)
		assert.Error(t, err)
		assert.Equal(t, 1, callCount)
	})

	t.Run("respects context cancellation", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		pol := newPolicyForTest(10)
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				cancel()
				return deploymentNotFoundResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(ctx, http.MethodGet, "https://management.azure.com"+lroPath)
		require.NoError(t, err)

		_, err = pipeline.Do(req)
		assert.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})

}

func versionNotFoundError() (*http.Response, error) {
	body := `{"error":{"code":"InvalidRequestContent","message":"Version 'openshift-v4.17.1-candidate' doesn't exist"}}`
	return nil, &azcore.ResponseError{
		StatusCode: http.StatusBadRequest,
		ErrorCode:  "InvalidRequestContent",
		RawResponse: &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		},
	}
}

func newRetryVersionPolicyForTest() *retryVersionNotFoundPolicy {
	return &retryVersionNotFoundPolicy{
		MaxRetries:     5,
		BaseBackoff:    time.Millisecond,
		MaxBackoff:     5 * time.Millisecond,
		MaxRetryWindow: time.Second,
	}
}

const clusterPath = "/subscriptions/sub-id/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/my-cluster"

func TestRetryVersionNotFoundPolicy(t *testing.T) {
	t.Parallel()

	t.Run("passes through GET requests", func(t *testing.T) {
		t.Parallel()
		pol := newRetryVersionPolicyForTest()
		transport := &fakeTransport{do: func(r *http.Request) (*http.Response, error) { return okResponse() }}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodGet, "https://management.azure.com"+clusterPath)
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("passes through DELETE requests", func(t *testing.T) {
		t.Parallel()
		pol := newRetryVersionPolicyForTest()
		transport := &fakeTransport{do: func(r *http.Request) (*http.Response, error) { return okResponse() }}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodDelete, "https://management.azure.com"+clusterPath)
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("passes through node pool requests", func(t *testing.T) {
		t.Parallel()
		pol := newRetryVersionPolicyForTest()
		transport := &fakeTransport{do: func(r *http.Request) (*http.Response, error) { return okResponse() }}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodPut, "https://management.azure.com"+clusterPath+"/nodePools/np-1")
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("passes through unparseable paths", func(t *testing.T) {
		t.Parallel()
		pol := newRetryVersionPolicyForTest()
		transport := &fakeTransport{do: func(r *http.Request) (*http.Response, error) { return okResponse() }}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodPut, "https://management.azure.com/foo/bar")
		require.NoError(t, err)

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("returns success on first attempt", func(t *testing.T) {
		t.Parallel()
		pol := newRetryVersionPolicyForTest()
		transport := &fakeTransport{do: func(r *http.Request) (*http.Response, error) { return okResponse() }}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodPut, "https://management.azure.com"+clusterPath)
		require.NoError(t, err)
		require.NoError(t, req.SetBody(streaming.NopCloser(strings.NewReader(`{}`)), "application/json"))

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("retries version not found on PUT then succeeds", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := newRetryVersionPolicyForTest()
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				if callCount <= 2 {
					return versionNotFoundError()
				}
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodPut, "https://management.azure.com"+clusterPath)
		require.NoError(t, err)
		require.NoError(t, req.SetBody(streaming.NopCloser(strings.NewReader(`{}`)), "application/json"))

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, 3, callCount)
	})

	t.Run("retries version not found on PATCH then succeeds", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := newRetryVersionPolicyForTest()
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				if callCount <= 1 {
					return versionNotFoundError()
				}
				return okResponse()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodPatch, "https://management.azure.com"+clusterPath)
		require.NoError(t, err)
		require.NoError(t, req.SetBody(streaming.NopCloser(strings.NewReader(`{}`)), "application/json"))

		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, 2, callCount)
	})

	t.Run("exhausts retries on persistent version not found", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := &retryVersionNotFoundPolicy{
			MaxRetries:     3,
			BaseBackoff:    time.Millisecond,
			MaxBackoff:     5 * time.Millisecond,
			MaxRetryWindow: time.Second,
		}
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				return versionNotFoundError()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodPut, "https://management.azure.com"+clusterPath)
		require.NoError(t, err)
		require.NoError(t, req.SetBody(streaming.NopCloser(strings.NewReader(`{}`)), "application/json"))

		_, err = pipeline.Do(req)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "max retries or max retry window reached")
		assert.Equal(t, 4, callCount)
	})

	t.Run("does not retry non-version-not-found errors", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := newRetryVersionPolicyForTest()
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				return nil, &azcore.ResponseError{
					StatusCode: http.StatusBadRequest,
					ErrorCode:  "InvalidRequestContent",
					RawResponse: &http.Response{
						StatusCode: http.StatusBadRequest,
						Header:     http.Header{},
						Body:       http.NoBody,
					},
				}
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodPut, "https://management.azure.com"+clusterPath)
		require.NoError(t, err)
		require.NoError(t, req.SetBody(streaming.NopCloser(strings.NewReader(`{}`)), "application/json"))

		_, err = pipeline.Do(req)
		assert.Error(t, err)
		assert.Equal(t, 1, callCount)
	})

	t.Run("does not retry other error codes", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		pol := newRetryVersionPolicyForTest()
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				callCount++
				return nil, &azcore.ResponseError{
					StatusCode: http.StatusInternalServerError,
					ErrorCode:  "InternalServerError",
				}
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(context.Background(), http.MethodPut, "https://management.azure.com"+clusterPath)
		require.NoError(t, err)
		require.NoError(t, req.SetBody(streaming.NopCloser(strings.NewReader(`{}`)), "application/json"))

		_, err = pipeline.Do(req)
		assert.Error(t, err)
		assert.Equal(t, 1, callCount)
	})

	t.Run("respects context cancellation", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		pol := &retryVersionNotFoundPolicy{
			MaxRetries:     10,
			BaseBackoff:    time.Millisecond,
			MaxBackoff:     5 * time.Millisecond,
			MaxRetryWindow: 10 * time.Second,
		}
		transport := &fakeTransport{
			do: func(r *http.Request) (*http.Response, error) {
				cancel()
				return versionNotFoundError()
			},
		}
		pipeline := newTestPipeline(pol, transport)
		req, err := runtime.NewRequest(ctx, http.MethodPut, "https://management.azure.com"+clusterPath)
		require.NoError(t, err)
		require.NoError(t, req.SetBody(streaming.NopCloser(strings.NewReader(`{}`)), "application/json"))

		_, err = pipeline.Do(req)
		assert.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("backoff respects bounds", func(t *testing.T) {
		t.Parallel()
		pol := &retryVersionNotFoundPolicy{
			BaseBackoff: 2 * time.Second,
			MaxBackoff:  10 * time.Second,
		}

		for attempt := 0; attempt < 10; attempt++ {
			d := pol.backoff(attempt)
			expectedSleep := min(pol.BaseBackoff<<uint(attempt), pol.MaxBackoff)
			assert.GreaterOrEqual(t, d, expectedSleep,
				"attempt %d: backoff should be at least the base sleep", attempt)
			assert.Less(t, d, expectedSleep+pol.BaseBackoff/2,
				"attempt %d: backoff should be less than base sleep + max jitter", attempt)
		}
	})
}
