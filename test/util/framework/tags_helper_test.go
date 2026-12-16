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

	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
)

const providerErrorDiskBusyBody = `{
  "error": {
    "code": "ProviderError",
    "message": "{\"error\":{\"code\":\"OperationNotAllowed\",\"message\":\"Resource e2e-deny-test-disk is being used by another operation.\"}}"
  }
}`

func newHTTPResponseError(statusCode int, body string) error {
	req, _ := http.NewRequest(http.MethodDelete, "https://management.azure.com/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/disks/e2e-deny-test-disk/providers/Microsoft.Resources/tags/default", nil)
	resp := &http.Response{
		StatusCode: statusCode,
		Status:     fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
	return runtime.NewResponseError(resp)
}

func TestIsRetryableTagConflictError(t *testing.T) {
	unmarshaledErr := func() error {
		orig := newHTTPResponseError(http.StatusConflict, providerErrorDiskBusyBody)
		var respErr *azcore.ResponseError
		if !errors.As(orig, &respErr) {
			t.Fatalf("expected *azcore.ResponseError, got %T", orig)
		}
		data, err := json.Marshal(respErr)
		if err != nil {
			t.Fatalf("failed to marshal ResponseError: %v", err)
		}
		var roundTripped azcore.ResponseError
		if err := json.Unmarshal(data, &roundTripped); err != nil {
			t.Fatalf("failed to unmarshal ResponseError: %v", err)
		}
		return &roundTripped
	}()

	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "nil error",
			err:      nil,
			expected: false,
		},
		{
			name:     "non-Azure error",
			err:      errors.New("some random error"),
			expected: false,
		},
		{
			name:     "409 ProviderError wrapping OperationNotAllowed is retryable",
			err:      newHTTPResponseError(http.StatusConflict, providerErrorDiskBusyBody),
			expected: true,
		},
		{
			name:     "wrapped 409 ProviderError wrapping OperationNotAllowed is retryable",
			err:      fmt.Errorf("delete failed: %w", newHTTPResponseError(http.StatusConflict, providerErrorDiskBusyBody)),
			expected: true,
		},
		{
			name:     "unmarshaled 409 ProviderError wrapping OperationNotAllowed without RawResponse is retryable",
			err:      unmarshaledErr,
			expected: true,
		},
		{
			name: "409 direct OperationNotAllowed is retryable",
			err: &azcore.ResponseError{
				StatusCode: http.StatusConflict,
				ErrorCode:  "OperationNotAllowed",
			},
			expected: true,
		},
		{
			name: "409 ProviderError wrapping a different inner code is not retryable",
			err: newHTTPResponseError(http.StatusConflict, `{
				"error": {
					"code": "ProviderError",
					"message": "{\"error\":{\"code\":\"InvalidParameter\",\"message\":\"bad param\"}}"
				}
			}`),
			expected: false,
		},
		{
			name: "409 ProviderError with non-JSON inner message is not retryable",
			err: newHTTPResponseError(http.StatusConflict, `{
				"error": {
					"code": "ProviderError",
					"message": "transient failure without structured inner error"
				}
			}`),
			expected: false,
		},
		{
			name: "409 with different outer error code is not retryable",
			err: &azcore.ResponseError{
				StatusCode: http.StatusConflict,
				ErrorCode:  "ResourceGroupNotFound",
			},
			expected: false,
		},
		{
			name: "403 AuthorizationFailed is not retryable",
			err: newHTTPResponseError(http.StatusForbidden, `{
				"error": {
					"code": "AuthorizationFailed",
					"message": "The client does not have authorization to perform action."
				}
			}`),
			expected: false,
		},
		{
			name: "403 DenyAssignmentAuthorizationFailed is not retryable",
			err: newHTTPResponseError(http.StatusForbidden, `{
				"error": {
					"code": "DenyAssignmentAuthorizationFailed",
					"message": "The client has permission to perform action but the access is denied by deny assignment."
				}
			}`),
			expected: false,
		},
		{
			name:     "403 even with ProviderError/OperationNotAllowed body is not retryable",
			err:      newHTTPResponseError(http.StatusForbidden, providerErrorDiskBusyBody),
			expected: false,
		},
		{
			name: "404 NotFound is not retryable",
			err: &azcore.ResponseError{
				StatusCode: http.StatusNotFound,
				ErrorCode:  "ResourceNotFound",
			},
			expected: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isRetryableTagConflictError(tc.err)
			if got != tc.expected {
				t.Errorf("isRetryableTagConflictError(%v) = %v, want %v", tc.err, got, tc.expected)
			}
		})
	}
}

type stubTransporter func(*http.Request) (*http.Response, error)

func (s stubTransporter) Do(req *http.Request) (*http.Response, error) {
	return s(req)
}

func newTestTagsClient(t *testing.T, fn func(*http.Request) (*http.Response, error)) *armresources.TagsClient {
	t.Helper()
	client, err := armresources.NewTagsClient(fakeSubscriptionID, &azfake.TokenCredential{}, &azcorearm.ClientOptions{
		ClientOptions: policy.ClientOptions{
			Transport: stubTransporter(fn),
			Retry: policy.RetryOptions{
				MaxRetries: -1,
			},
		},
	})
	if err != nil {
		t.Fatalf("failed to create test TagsClient: %v", err)
	}
	return client
}

func TestDeleteTagsAtScopeRetryBehavior(t *testing.T) {
	const testScope = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/disks/e2e-deny-test-disk"
	fastBackoff := wait.Backoff{
		Duration: time.Millisecond,
		Factor:   1.0,
		Steps:    4,
	}

	t.Run("retries 409 ProviderError OperationNotAllowed and succeeds", func(t *testing.T) {
		var attempts int
		client := newTestTagsClient(t, func(req *http.Request) (*http.Response, error) {
			attempts++
			if attempts < 3 {
				return &http.Response{
					StatusCode: http.StatusConflict,
					Status:     "409 Conflict",
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(providerErrorDiskBusyBody)),
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		})

		err := deleteTagsAtScopeWithBackoff(context.Background(), client, testScope, fastBackoff)
		if err != nil {
			t.Fatalf("deleteTagsAtScopeWithBackoff() unexpected error: %v", err)
		}
		if attempts != 3 {
			t.Errorf("expected 3 attempts, got %d", attempts)
		}
	})

	t.Run("does not retry 403 deny assignment error", func(t *testing.T) {
		var attempts int
		client := newTestTagsClient(t, func(req *http.Request) (*http.Response, error) {
			attempts++
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Status:     "403 Forbidden",
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{
					"error": {
						"code": "DenyAssignmentAuthorizationFailed",
						"message": "access denied by deny assignment"
					}
				}`)),
				Request: req,
			}, nil
		})

		err := deleteTagsAtScopeWithBackoff(context.Background(), client, testScope, fastBackoff)
		if err == nil {
			t.Fatal("deleteTagsAtScopeWithBackoff() expected error, got nil")
		}
		if attempts != 1 {
			t.Errorf("expected 1 attempt without retry on 403, got %d", attempts)
		}
		var respErr *azcore.ResponseError
		if !errors.As(err, &respErr) || respErr.StatusCode != http.StatusForbidden {
			t.Errorf("expected wrapped 403 ResponseError, got %v", err)
		}
	})

	t.Run("stops after max backoff steps and returns last conflict error", func(t *testing.T) {
		var attempts int
		client := newTestTagsClient(t, func(req *http.Request) (*http.Response, error) {
			attempts++
			return &http.Response{
				StatusCode: http.StatusConflict,
				Status:     "409 Conflict",
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(providerErrorDiskBusyBody)),
				Request:    req,
			}, nil
		})

		err := deleteTagsAtScopeWithBackoff(context.Background(), client, testScope, fastBackoff)
		if err == nil {
			t.Fatal("deleteTagsAtScopeWithBackoff() expected error after exhausting retries, got nil")
		}
		if attempts != fastBackoff.Steps {
			t.Errorf("expected %d attempts, got %d", fastBackoff.Steps, attempts)
		}
		var respErr *azcore.ResponseError
		if !errors.As(err, &respErr) || respErr.StatusCode != http.StatusConflict {
			t.Errorf("expected wrapped 409 ResponseError, got %v", err)
		}
		if !strings.Contains(err.Error(), fmt.Sprintf("after %d attempts", fastBackoff.Steps)) {
			t.Errorf("expected error to mention attempt count, got %q", err.Error())
		}
	})
}

func TestCreateOrUpdateTagsAtScopeRetryBehavior(t *testing.T) {
	const testScope = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/disks/e2e-deny-test-disk"
	fastBackoff := wait.Backoff{
		Duration: time.Millisecond,
		Factor:   1.0,
		Steps:    4,
	}
	params := armresources.TagsResource{
		Properties: &armresources.Tags{
			Tags: map[string]*string{
				"e2e-deny-test": to.Ptr("test-value"),
			},
		},
	}

	t.Run("retries 409 ProviderError OperationNotAllowed and succeeds", func(t *testing.T) {
		var attempts int
		client := newTestTagsClient(t, func(req *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				return &http.Response{
					StatusCode: http.StatusConflict,
					Status:     "409 Conflict",
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(providerErrorDiskBusyBody)),
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"properties":{"tags":{"e2e-deny-test":"test-value"}}}`)),
				Request:    req,
			}, nil
		})

		resp, err := createOrUpdateTagsAtScopeWithBackoff(context.Background(), client, testScope, params, fastBackoff)
		if err != nil {
			t.Fatalf("createOrUpdateTagsAtScopeWithBackoff() unexpected error: %v", err)
		}
		if attempts != 2 {
			t.Errorf("expected 2 attempts, got %d", attempts)
		}
		if resp.Properties == nil || resp.Properties.Tags["e2e-deny-test"] == nil || *resp.Properties.Tags["e2e-deny-test"] != "test-value" {
			t.Errorf("unexpected response tags: %+v", resp.Properties)
		}
	})

	t.Run("does not retry 403 error", func(t *testing.T) {
		var attempts int
		client := newTestTagsClient(t, func(req *http.Request) (*http.Response, error) {
			attempts++
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Status:     "403 Forbidden",
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{
					"error": {
						"code": "AuthorizationFailed",
						"message": "forbidden"
					}
				}`)),
				Request: req,
			}, nil
		})

		_, err := createOrUpdateTagsAtScopeWithBackoff(context.Background(), client, testScope, params, fastBackoff)
		if err == nil {
			t.Fatal("createOrUpdateTagsAtScopeWithBackoff() expected error, got nil")
		}
		if attempts != 1 {
			t.Errorf("expected 1 attempt without retry on 403, got %d", attempts)
		}
	})
}
