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
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"

	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
)

var defaultTagConflictBackoff = wait.Backoff{
	Duration: 2 * time.Second,
	Factor:   2.0,
	Steps:    6,
	Cap:      20 * time.Second,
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

// isRetryableTagConflictError reports whether err is a transient HTTP 409
// Conflict caused by an in-progress operation locking the target resource
// (OperationNotAllowed, either directly or nested inside ARM's ProviderError).
// Authorization/deny-assignment errors (e.g. HTTP 403) and other 409 conflicts
// return false so they surface immediately without retrying.
func isRetryableTagConflictError(err error) bool {
	var azErr *azcore.ResponseError
	if !errors.As(err, &azErr) {
		return false
	}
	if azErr.StatusCode != http.StatusConflict {
		return false
	}
	if azErr.ErrorCode == "OperationNotAllowed" {
		return true
	}
	if azErr.ErrorCode != "ProviderError" {
		return false
	}

	if azErr.RawResponse != nil && azErr.RawResponse.Body != nil {
		body, readErr := runtime.Payload(azErr.RawResponse)
		if readErr == nil && nestedARMErrorCode(body) == "OperationNotAllowed" {
			return true
		}
	}

	// Fallback for ResponseErrors without a RawResponse (e.g. unmarshaled errors)
	// whose Error() output still carries the JSON response body.
	errText := azErr.Error()
	if start := strings.IndexByte(errText, '{'); start >= 0 {
		if end := strings.LastIndexByte(errText, '}'); end > start {
			if nestedARMErrorCode([]byte(errText[start:end+1])) == "OperationNotAllowed" {
				return true
			}
		}
	}
	return false
}

func retryOnTagConflict(
	ctx context.Context,
	operation string,
	scope string,
	backoff wait.Backoff,
	fn func(context.Context) error,
) error {
	logger := ginkgo.GinkgoLogr
	var attempt int
	var lastRetryableErr error
	retryErr := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		attempt++
		err := fn(ctx)
		if err == nil {
			return true, nil
		}
		if isRetryableTagConflictError(err) {
			lastRetryableErr = err
			logger.Info("retrying tag operation due to transient 409 OperationNotAllowed conflict",
				"operation", operation,
				"scope", scope,
				"attempt", attempt,
				"error", azureFailureError(err))
			return false, nil
		}
		return false, err
	})

	if retryErr != nil {
		if wait.Interrupted(retryErr) && lastRetryableErr != nil {
			return fmt.Errorf("%s at scope %q failed after %d attempts, last error: %w", operation, scope, attempt, lastRetryableErr)
		}
		return fmt.Errorf("%s at scope %q failed: %w", operation, scope, retryErr)
	}
	return nil
}

// CreateOrUpdateTagsAtScope creates or updates tags on the given ARM resource
// scope, retrying transient 409 OperationNotAllowed conflicts while the target
// resource is busy with another operation. Authorization/deny-assignment errors
// (such as HTTP 403) are returned immediately without retrying.
func CreateOrUpdateTagsAtScope(
	ctx context.Context,
	tagsClient *armresources.TagsClient,
	scope string,
	parameters armresources.TagsResource,
) (armresources.TagsClientCreateOrUpdateAtScopeResponse, error) {
	return createOrUpdateTagsAtScopeWithBackoff(ctx, tagsClient, scope, parameters, defaultTagConflictBackoff)
}

func createOrUpdateTagsAtScopeWithBackoff(
	ctx context.Context,
	tagsClient *armresources.TagsClient,
	scope string,
	parameters armresources.TagsResource,
	backoff wait.Backoff,
) (armresources.TagsClientCreateOrUpdateAtScopeResponse, error) {
	var resp armresources.TagsClientCreateOrUpdateAtScopeResponse
	err := retryOnTagConflict(ctx, "create/update tags", scope, backoff, func(ctx context.Context) error {
		var callErr error
		resp, callErr = tagsClient.CreateOrUpdateAtScope(ctx, scope, parameters, nil)
		return callErr
	})
	return resp, err
}

// DeleteTagsAtScope deletes tags on the given ARM resource scope, retrying
// transient 409 OperationNotAllowed conflicts while the target resource is busy
// with another operation. Authorization/deny-assignment errors (such as HTTP 403)
// are returned immediately without retrying.
func DeleteTagsAtScope(
	ctx context.Context,
	tagsClient *armresources.TagsClient,
	scope string,
) error {
	return deleteTagsAtScopeWithBackoff(ctx, tagsClient, scope, defaultTagConflictBackoff)
}

func deleteTagsAtScopeWithBackoff(
	ctx context.Context,
	tagsClient *armresources.TagsClient,
	scope string,
	backoff wait.Backoff,
) error {
	return retryOnTagConflict(ctx, "delete tags", scope, backoff, func(ctx context.Context) error {
		_, callErr := tagsClient.DeleteAtScope(ctx, scope, nil)
		return callErr
	})
}
