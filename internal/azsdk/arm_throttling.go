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

package azsdk

import (
	"net/http"
	"strings"

	"github.com/go-logr/logr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"

	"github.com/Azure/ARO-HCP/internal/utils/apihelpers"
)

// ARMThrottlingEventName is the stable log message identifying a single
// throttled ARM request attempt. Queries filter on this value instead of
// parsing formatted controller errors.
const ARMThrottlingEventName = "arm_request_throttled"

// ARMThrottlingPolicy logs each HTTP 429 response through the request's logger
// when installed in PerRetryPolicies.
type ARMThrottlingPolicy struct{}

// attemptState counts attempts within a single SDK pipeline request. The
// SDK carries operation values across retries of the same request, so this
// distinguishes an initial attempt from a retry without identifying a request.
type attemptState struct {
	Attempt int
}

func (ARMThrottlingPolicy) Do(req *policy.Request) (*http.Response, error) {
	var state attemptState
	req.OperationValue(&state)
	state.Attempt++
	req.SetOperationValue(state)

	resp, err := req.Next()
	if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		return resp, err
	}

	if logger, err := logr.FromContext(req.Raw().Context()); err == nil {
		logThrottledAttempt(logger, req, resp, state.Attempt)
	}

	// Diagnostics must never replace the SDK's own response or error, so the
	// original values are returned unchanged even if extraction finds nothing.
	return resp, err
}

func logThrottledAttempt(logger logr.Logger, req *policy.Request, resp *http.Response, attempt int) {
	raw := req.Raw()

	targetSubscriptionID, targetResourceType := subscriptionIDAndResourceTypeFrom(raw)

	payload, _ := azruntime.Payload(resp)

	fields := map[string]any{
		"attempt":                attempt,
		"method":                 raw.Method,
		"path":                   raw.URL.Path,
		"status_code":            resp.StatusCode,
		"target_subscription_id": targetSubscriptionID,
		"target_resource_type":   targetResourceType,
		"response_payload":       string(payload),
	}
	logger.Info(ARMThrottlingEventName, "arm", fields)
}

func subscriptionIDAndResourceTypeFrom(raw *http.Request) (targetSubscriptionID string, targetResourceType string) {
	if raw == nil || raw.URL == nil {
		return "", ""
	}
	resourceID, err := apihelpers.ParseResourceIDFromPath(raw.URL.Path)
	if err != nil || resourceID == nil {
		return "", ""
	}
	return strings.ToLower(resourceID.SubscriptionID), strings.ToLower(resourceID.ResourceType.String())
}
