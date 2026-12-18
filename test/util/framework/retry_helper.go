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
	"time"

	"github.com/onsi/ginkgo/v2"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

type retryBackoff struct {
	initialDelay time.Duration
	factor       float64
	maxDelay     time.Duration
	maxAttempts  int
}

var defaultOperationNotAllowedBackoff = retryBackoff{
	initialDelay: 2 * time.Second,
	factor:       2.0,
	maxDelay:     20 * time.Second,
	maxAttempts:  6,
}

func (b retryBackoff) delayForAttempt(attempt int) time.Duration {
	delay := b.initialDelay
	for i := 1; i < attempt; i++ {
		if b.factor > 1 {
			delay = time.Duration(float64(delay) * b.factor)
		}
		if b.maxDelay > 0 && delay >= b.maxDelay {
			return b.maxDelay
		}
	}
	if b.maxDelay > 0 && delay > b.maxDelay {
		return b.maxDelay
	}
	return delay
}

type armErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Error   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func nestedARMErrorCode(body []byte) string {
	var outer armErrorPayload
	if err := json.Unmarshal(body, &outer); err != nil {
		return ""
	}
	if outer.Error == nil || outer.Error.Message == "" {
		return ""
	}
	var inner armErrorPayload
	if err := json.Unmarshal([]byte(outer.Error.Message), &inner); err != nil {
		return ""
	}
	if inner.Error != nil && inner.Error.Code != "" {
		return inner.Error.Code
	}
	return inner.Code
}

// isOperationNotAllowedResponse is a pure predicate reporting whether an Azure
// HTTP error response is a transient 409 Conflict with OperationNotAllowed,
// either directly or nested inside ARM's JSON-escaped ProviderError message.
// The HTTP 409 check runs first so 403 authorization/deny-assignment errors
// never match regardless of body content.
func isOperationNotAllowedResponse(statusCode int, errorCode string, body []byte) bool {
	if statusCode != http.StatusConflict {
		return false
	}
	if errorCode == "OperationNotAllowed" {
		return true
	}
	return errorCode == "ProviderError" && nestedARMErrorCode(body) == "OperationNotAllowed"
}

func extractResponseErrorDetails(err error) (statusCode int, errorCode string, body []byte, ok bool) {
	var azErr *azcore.ResponseError
	if !errors.As(err, &azErr) {
		return 0, "", nil, false
	}
	if azErr.RawResponse != nil && azErr.RawResponse.Body != nil {
		if payload, readErr := runtime.Payload(azErr.RawResponse); readErr == nil {
			body = payload
		}
	}
	return azErr.StatusCode, azErr.ErrorCode, body, true
}

func isOperationNotAllowedConflict(err error) bool {
	statusCode, errorCode, body, ok := extractResponseErrorDetails(err)
	if !ok {
		return false
	}
	return isOperationNotAllowedResponse(statusCode, errorCode, body)
}

// RetryOnOperationNotAllowed runs fn with bounded exponential backoff while
// Azure returns a transient HTTP 409 OperationNotAllowed conflict (directly or
// nested inside ProviderError). It retries HTTP 409 only and never hides 403
// authorization/deny-assignment errors or other failures.
func RetryOnOperationNotAllowed(
	ctx context.Context,
	operation string,
	fn func(context.Context) error,
) error {
	return retryOnOperationNotAllowedWithBackoff(ctx, operation, defaultOperationNotAllowedBackoff, fn)
}

func retryOnOperationNotAllowedWithBackoff(
	ctx context.Context,
	operation string,
	backoff retryBackoff,
	fn func(context.Context) error,
) error {
	logger := ginkgo.GinkgoLogr
	maxAttempts := max(backoff.maxAttempts, 1)
	var lastRetryableErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		err := fn(ctx)
		if err == nil {
			return nil
		}
		if !isOperationNotAllowedConflict(err) {
			return fmt.Errorf("failed to %s: %w", operation, err)
		}

		lastRetryableErr = err
		if attempt == maxAttempts {
			break
		}

		delay := backoff.delayForAttempt(attempt)
		logger.Info("retrying operation due to transient 409 OperationNotAllowed conflict",
			"operation", operation,
			"attempt", attempt,
			"nextDelay", delay.String(),
			"error", azureFailureError(err))

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("failed to %s after %d attempts, last error: %w", operation, attempt, lastRetryableErr)
		case <-timer.C:
		}
	}

	return fmt.Errorf("failed to %s after %d attempts, last error: %w", operation, maxAttempts, lastRetryableErr)
}
