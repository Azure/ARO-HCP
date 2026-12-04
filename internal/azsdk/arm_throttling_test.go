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

// What a throttled attempt reports. These call logThrottledAttempt directly
// with a recording logger, so they observe the exact event the call emits
// without a transport, retry policy, SDK client, or slog serialization in the
// way. The policy's behaviour inside a real pipeline is covered by
// arm_throttling_pipeline_test.go.
//
// Running inside the azsdk package means every frame on the stack belongs to
// the instrumentation, which is deliberately skipped, so these events carry no
// source location. Source attribution is covered by arm_throttling_source_test.go.

package azsdk

import (
	"bytes"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

// Some parts of arm_throttling.go are tested in arm_throttling_pipeline_test.go (which is on a higher integrational level)

// recordingSink captures the arguments of the single Info call made on a logger
type recordingSink struct {
	logr.LogSink
	message string
	arm     map[string]any
}

func (s *recordingSink) Init(logr.RuntimeInfo) {}
func (s *recordingSink) Enabled(int) bool      { return true }

func (s *recordingSink) Info(_ int, msg string, keysAndValues ...any) {
	s.message = msg
	for i := 0; i+1 < len(keysAndValues); i += 2 {
		if keysAndValues[i] == "arm" {
			s.arm, _ = keysAndValues[i+1].(map[string]any)
		}
	}
}

const (
	observedSubscription = "64f0619f-ebc2-4156-9d91-c4c781de7e54"
	observedTenant       = "00000000-0000-0000-0000-000000000003"
	observedActor        = "6096f642-63a0-4dd6-958d-715a87f33535"
	identityURL          = "https://management.azure.com/subscriptions/" + observedSubscription +
		"/resourceGroups/rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/mi"
)

// observedBody returns one of the ARM 429 response bodies captured from INT
// West US 3 and production East US 2 on 2026-12-01/02, stored verbatim under
// testdata/arm429 with identifiers anonymized. Substituting wire-format GUIDs
// for those placeholders lets the parser see what Azure actually returns.
func observedBody(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile("testdata/arm429/" + name)
	require.NoError(t, err)
	return strings.NewReplacer(
		"<subscription-id>", observedSubscription,
		"<tenant-id>", observedTenant,
		"<actor-id>", observedActor,
	).Replace(string(body))
}

// throttledAttempt is one 429 exchange: what the client sent and what ARM
// answered. The zero value is a GET for a managed identity with an empty body.
type throttledAttempt struct {
	method          string
	url             string
	body            string
	requestHeaders  map[string]string
	responseHeaders map[string]string
}

// recorder returns a logger that captures the event the call under test emits,
// along with the sink holding it.
func recorder() (logr.Logger, *recordingSink) {
	sink := &recordingSink{}
	return logr.New(sink), sink
}

// request builds just the request and response, with a plain context carrying
// no logger. Used by tests that drive their own logger or output stream.
func (a throttledAttempt) request(t *testing.T) (*policy.Request, *http.Response) {
	t.Helper()
	method, url := a.method, a.url
	if method == "" {
		method = http.MethodGet
	}
	if url == "" {
		url = identityURL
	}
	req, err := azruntime.NewRequest(t.Context(), method, url)
	require.NoError(t, err)
	for name, value := range a.requestHeaders {
		req.Raw().Header.Set(name, value)
	}

	resp := &http.Response{
		Request:    req.Raw(),
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(a.body)),
	}
	for name, value := range a.responseHeaders {
		resp.Header.Set(name, value)
	}
	return req, resp
}

func TestARMClientOptionsIsolation(t *testing.T) {
	t.Parallel()
	// Give the caller spare capacity, so an append without cloning would
	// cause two independently constructed clients to share a policy slot.
	base := &azcorearm.ClientOptions{DisableRPRegistration: true}
	base.PerRetryPolicies = make([]policy.Policy, 0, 2)
	first := WithARMThrottlingLogging(base)
	second := WithARMThrottlingLogging(first)
	require.Empty(t, base.PerRetryPolicies)
	require.Len(t, second.PerRetryPolicies, 1)
	require.True(t, second.DisableRPRegistration)
	second.PerRetryPolicies[0] = nil
	require.Equal(t, armThrottlingPolicy{}, first.PerRetryPolicies[0])
}

// Each optional field comes from a different source and can be absent on its
// own. Pinning the key set in both directions catches a field that silently
// disappears and one emitted empty instead of omitted.
func TestThrottledAttemptFieldSet(t *testing.T) {
	t.Parallel()
	const always = "attempt method status_code error_message_throttle_scope"
	for _, tc := range []struct {
		name     string
		attempt  throttledAttempt
		wantKeys string
	}{
		{
			name: "every source contributes",
			attempt: throttledAttempt{
				body:           observedBody(t, "subscription-actor.json"),
				requestHeaders: map[string]string{"x-ms-client-request-id": "client-request"},
				responseHeaders: map[string]string{
					"x-ms-request-id":             "azure-request",
					"x-ms-correlation-request-id": "azure-correlation",
					"Retry-After":                 "30",
				},
			},
			wantKeys: always + " targetUrl target_subscription_id target_resource_id target_resource_type" +
				" client_request_id request_id correlation_request_id" +
				" error_code error_message error_message_throttle_scope_id retry_after_seconds",
		},
		{
			name:     "collection route names no resource",
			attempt:  throttledAttempt{url: "https://management.azure.com/subscriptions/" + observedSubscription + "/providers/Microsoft.Compute/virtualMachines"},
			wantKeys: always + " targetUrl target_subscription_id target_resource_type",
		},
		{
			name:     "unclassifiable body keeps the message only",
			attempt:  throttledAttempt{body: observedBody(t, "storage.json")},
			wantKeys: always + " targetUrl target_subscription_id target_resource_id target_resource_type error_code error_message",
		},
		{
			// A reference-only 429 on an unparseable route: nothing but the
			// request itself is known.
			name:     "no evidence beyond the attempt",
			attempt:  throttledAttempt{url: "https://management.azure.com/", body: observedBody(t, "compute.txt")},
			wantKeys: always + " targetUrl",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger, sink := recorder()
			req, resp := tc.attempt.request(t)

			logThrottledAttempt(logger, req, resp, 1)

			require.Equal(t, ARMThrottlingEventName, sink.message)
			event := sink.arm
			require.ElementsMatch(t, strings.Fields(tc.wantKeys), slices.Collect(maps.Keys(event)))
			for key, value := range event {
				require.NotEmpty(t, value, key)
			}
		})
	}
}

func TestThrottledAttemptReportsRequestAndResponse(t *testing.T) {
	t.Parallel()
	logger, sink := recorder()
	req, resp := throttledAttempt{
		method: http.MethodPatch,
		body:   observedBody(t, "subscription-actor.json"),
		requestHeaders: map[string]string{
			"x-ms-client-request-id": "client-request",
			"Authorization":          "Bearer secret-token",
		},
		responseHeaders: map[string]string{
			"x-ms-request-id":             "azure-request",
			"x-ms-correlation-request-id": "azure-correlation",
			"x-ms-routing-request-id":     "azure-routing",
			"Retry-After-Ms":              "1500",
		},
	}.request(t)

	logThrottledAttempt(logger, req, resp, 2)

	const wantMessage = "Number of 'read' requests for subscription '" + observedSubscription +
		"' actor '" + observedActor + "' exceeded. Please try again after '10' seconds" +
		" after additional tokens are available. Refer to [redacted-url] for additional information."

	require.Equal(t, ARMThrottlingEventName, sink.message)
	require.Equal(t, map[string]any{
		"attempt":                         2,
		"method":                          http.MethodPatch,
		"status_code":                     429,
		"targetUrl":                       identityURL,
		"target_subscription_id":          observedSubscription,
		"target_resource_id":              "/subscriptions/" + observedSubscription + "/resourcegroups/rg/providers/microsoft.managedidentity/userassignedidentities/mi",
		"target_resource_type":            "microsoft.managedidentity/userassignedidentities",
		"client_request_id":               "client-request",
		"request_id":                      "azure-request",
		"correlation_request_id":          "azure-correlation",
		"error_code":                      "SubscriptionRequestsThrottled",
		"error_message":                   wantMessage,
		"error_message_throttle_scope":    "subscription",
		"error_message_throttle_scope_id": observedSubscription,
		// 1500ms rounds up to 2 seconds.
		"retry_after_seconds": int64(2),
	}, sink.arm)
}

func TestThrottledAttemptOmitsSecrets(t *testing.T) {
	t.Parallel()
	// Secrets must stay out of the serialized record, so this asserts over
	// real slog output rather than the recorded fields.
	logs := &bytes.Buffer{}
	logger := logr.FromSlogHandler(slog.NewJSONHandler(logs, nil))
	req, resp := throttledAttempt{
		url: identityURL + "?api-version=2024-01-01&sig=secret-query#secret-fragment",
		// The Storage body cites a documentation URL.
		body:           observedBody(t, "storage.json"),
		requestHeaders: map[string]string{"Authorization": "Bearer secret-token"},
	}.request(t)
	req.Raw().URL.User = url.UserPassword("secret-user", "secret-password")

	logThrottledAttempt(logger, req, resp, 1)

	require.Contains(t, logs.String(), ARMThrottlingEventName)
	for _, secret := range []string{
		"secret-token", "secret-query", "secret-fragment", "secret-user", "secret-password",
		"https://aka.ms/srpthrottlinglimits",
	} {
		require.NotContains(t, logs.String(), secret)
	}
}
