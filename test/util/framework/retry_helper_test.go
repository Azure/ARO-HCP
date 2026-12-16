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

const providerErrorDiskBusyBody = `{
  "error": {
    "code": "ProviderError",
    "message": "{\"error\":{\"code\":\"OperationNotAllowed\",\"message\":\"Resource e2e-deny-test-disk is being used by another operation.\"}}"
  }
}`

func newHTTPResponseError(statusCode int, body string) error {
	req, _ := http.NewRequest(http.MethodDelete, "https://example.test/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/disks/e2e-deny-test-disk/providers/Microsoft.Resources/tags/default", nil)
	resp := &http.Response{
		StatusCode: statusCode,
		Status:     fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
	return runtime.NewResponseError(resp)
}

func TestIsOperationNotAllowedResponse(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		errorCode  string
		body       string
		expected   bool
	}{
		{
			name:       "409 direct OperationNotAllowed is retryable",
			statusCode: http.StatusConflict,
			errorCode:  "OperationNotAllowed",
			expected:   true,
		},
		{
			name:       "409 ProviderError wrapping OperationNotAllowed is retryable",
			statusCode: http.StatusConflict,
			errorCode:  "ProviderError",
			body:       providerErrorDiskBusyBody,
			expected:   true,
		},
		{
			name:       "409 ProviderError wrapping a different inner code is not retryable",
			statusCode: http.StatusConflict,
			errorCode:  "ProviderError",
			body: `{
				"error": {
					"code": "ProviderError",
					"message": "{\"error\":{\"code\":\"InvalidParameter\",\"message\":\"bad param\"}}"
				}
			}`,
			expected: false,
		},
		{
			name:       "409 ProviderError with non-JSON inner message is not retryable",
			statusCode: http.StatusConflict,
			errorCode:  "ProviderError",
			body: `{
				"error": {
					"code": "ProviderError",
					"message": "transient failure without structured inner error"
				}
			}`,
			expected: false,
		},
		{
			name:       "409 with different outer error code is not retryable",
			statusCode: http.StatusConflict,
			errorCode:  "ResourceGroupNotFound",
			expected:   false,
		},
		{
			name:       "403 DenyAssignmentAuthorizationFailed is not retryable",
			statusCode: http.StatusForbidden,
			errorCode:  "DenyAssignmentAuthorizationFailed",
			expected:   false,
		},
		{
			name:       "403 even with ProviderError/OperationNotAllowed body is not retryable",
			statusCode: http.StatusForbidden,
			errorCode:  "ProviderError",
			body:       providerErrorDiskBusyBody,
			expected:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isOperationNotAllowedResponse(tc.statusCode, tc.errorCode, []byte(tc.body))
			if got != tc.expected {
				t.Errorf("isOperationNotAllowedResponse(%d, %q, ...) = %v, want %v", tc.statusCode, tc.errorCode, got, tc.expected)
			}
		})
	}
}

func TestIsOperationNotAllowedConflictWrapped(t *testing.T) {
	wrapped := fmt.Errorf("delete failed: %w", newHTTPResponseError(http.StatusConflict, providerErrorDiskBusyBody))
	if !isOperationNotAllowedConflict(wrapped) {
		t.Errorf("expected wrapped 409 ProviderError/OperationNotAllowed to be classified as retryable")
	}
	if isOperationNotAllowedConflict(errors.New("non-Azure error")) {
		t.Errorf("expected non-Azure error not to be classified as retryable")
	}
}

func TestRetryBackoffDelayForAttempt(t *testing.T) {
	want := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		20 * time.Second,
	}
	for i, wantDelay := range want {
		got := defaultOperationNotAllowedBackoff.delayForAttempt(i + 1)
		if got != wantDelay {
			t.Errorf("delayForAttempt(%d) = %v, want %v", i+1, got, wantDelay)
		}
	}
}

func TestRetryOnOperationNotAllowed(t *testing.T) {
	cappedBackoff := retryBackoff{
		initialDelay: time.Millisecond,
		factor:       2.0,
		maxDelay:     3 * time.Millisecond,
		maxAttempts:  6,
	}

	t.Run("retries 409 ProviderError OperationNotAllowed across delay cap and succeeds", func(t *testing.T) {
		var attempts int
		err := retryOnOperationNotAllowedWithBackoff(context.Background(), "delete tag", cappedBackoff, func(ctx context.Context) error {
			attempts++
			if attempts < 6 {
				return newHTTPResponseError(http.StatusConflict, providerErrorDiskBusyBody)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if attempts != 6 {
			t.Errorf("expected 6 attempts, got %d", attempts)
		}
	})

	t.Run("does not retry 403 deny assignment error", func(t *testing.T) {
		var attempts int
		err := retryOnOperationNotAllowedWithBackoff(context.Background(), "delete tag", cappedBackoff, func(ctx context.Context) error {
			attempts++
			return newHTTPResponseError(http.StatusForbidden, `{
				"error": {
					"code": "DenyAssignmentAuthorizationFailed",
					"message": "access denied by deny assignment"
				}
			}`)
		})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if attempts != 1 {
			t.Errorf("expected 1 attempt without retry on 403, got %d", attempts)
		}
		var respErr *azcore.ResponseError
		if !errors.As(err, &respErr) || respErr.StatusCode != http.StatusForbidden {
			t.Errorf("expected wrapped 403 ResponseError, got %v", err)
		}
	})

	t.Run("runs all configured attempts even after reaching delay cap", func(t *testing.T) {
		var attempts int
		err := retryOnOperationNotAllowedWithBackoff(context.Background(), "delete tag", cappedBackoff, func(ctx context.Context) error {
			attempts++
			return newHTTPResponseError(http.StatusConflict, providerErrorDiskBusyBody)
		})
		if err == nil {
			t.Fatal("expected error after exhausting retries, got nil")
		}
		if attempts != cappedBackoff.maxAttempts {
			t.Errorf("expected %d attempts, got %d", cappedBackoff.maxAttempts, attempts)
		}
		var respErr *azcore.ResponseError
		if !errors.As(err, &respErr) || respErr.StatusCode != http.StatusConflict {
			t.Errorf("expected wrapped 409 ResponseError, got %v", err)
		}
	})
}
