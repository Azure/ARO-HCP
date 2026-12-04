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
	"cmp"
	"log/slog"
	"net/http"
	"os"
	"slices"

	"github.com/go-logr/logr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

// ARMThrottlingEventName is the stable log message identifying a single
// throttled ARM request attempt. Queries filter on this value instead of
// parsing formatted controller errors.
const ARMThrottlingEventName = "arm_request_throttled"

type armThrottlingPolicy struct{}

// attemptState counts attempts within a single SDK pipeline request. The
// SDK carries operation values across retries of the same request, so this
// distinguishes an initial attempt from a retry without identifying a request.
type attemptState struct {
	Attempt int
}

// WithARMThrottlingLogging returns a copy of options that logs one diagnostic
// event per ARM response with HTTP status 429, including throttled attempts
// that a later SDK retry turns into a success.
//
// The policy is installed in PerRetryPolicies, so it observes the initial
// attempt and every retry. It never changes retry behavior, request headers,
// response bodies, or returned errors.
func WithARMThrottlingLogging(options *azcorearm.ClientOptions) *azcorearm.ClientOptions {
	var instrumented azcorearm.ClientOptions
	if options != nil {
		instrumented = *options
	}
	instrumented.PerRetryPolicies = slices.Clone(instrumented.PerRetryPolicies)
	for _, p := range instrumented.PerRetryPolicies {
		if _, ok := p.(armThrottlingPolicy); ok {
			return &instrumented
		}
	}
	instrumented.PerRetryPolicies = append(instrumented.PerRetryPolicies, armThrottlingPolicy{})
	return &instrumented
}

func (armThrottlingPolicy) Do(req *policy.Request) (*http.Response, error) {
	var state attemptState
	req.OperationValue(&state)
	state.Attempt++
	req.SetOperationValue(state)

	resp, err := req.Next()
	if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		return resp, err
	}

	logger, loggerErr := logr.FromContext(req.Raw().Context())
	if loggerErr != nil {
		// CLI and startup requests don't always carry a contextual logger.
		logger = logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, nil))
	}
	logThrottledAttempt(logger, req, resp, state.Attempt)

	// Diagnostics must never replace the SDK's own response or error, so the
	// original values are returned unchanged even if extraction finds nothing.
	return resp, err
}

func logThrottledAttempt(logger logr.Logger, req *policy.Request, resp *http.Response, attempt int) {
	raw := req.Raw()

	fields := map[string]any{
		"attempt":     attempt,
		"method":      raw.Method,
		"status_code": resp.StatusCode,
	}

	putNonEmpty(fields, "client_request_id", raw.Header.Get(headerClientRequestID))
	putNonEmpty(fields, "request_id", resp.Header.Get(headerRequestID))
	putNonEmpty(fields, "correlation_request_id", resp.Header.Get(headerCorrelationRequestID))

	if source, ok := callingSource(); ok {
		fields["source_file"] = source.File
		fields["source_line"] = source.Line
	}
	target := parseARMTarget(raw.URL, raw.Method)
	putNonEmpty(fields, "targetUrl", armTargetURL(raw.URL))
	putNonEmpty(fields, "target_subscription_id", target.SubscriptionID)
	putNonEmpty(fields, "target_resource_id", target.ResourceID)
	putNonEmpty(fields, "target_resource_type", target.ResourceType)

	failure := parseARMError(resp)
	putNonEmpty(fields, "error_code", failure.Code)
	putNonEmpty(fields, "error_message", failure.Message)

	fields["error_message_throttle_scope"] = cmp.Or(failure.Limit.Scope, throttleScopeUnknown)
	putNonEmpty(fields, "error_message_throttle_scope_id", failure.Limit.ID)

	if seconds := retryAfterSeconds(resp); seconds > 0 {
		fields["retry_after_seconds"] = seconds
	}

	logger.Info(ARMThrottlingEventName, "arm", fields)
}

func putNonEmpty(fields map[string]any, key, value string) {
	if value != "" {
		fields[key] = value
	}
}
