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
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

const (
	observedSubscription = "64f0619f-ebc2-4156-9d91-c4c781de7e54"
	observedActor        = "6096f642-63a0-4dd6-958d-715a87f33535"
	armTestEndpoint      = "https://arm.example.test"
	identityURL          = armTestEndpoint + "/subscriptions/" + observedSubscription +
		"/resourceGroups/rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/mi"
)

// observedBody returns one of the ARM 429 response bodies captured from INT
// West US 3 and production East US 2 on 2026-12-01/02, stored verbatim under
// testdata/arm429 with identifiers anonymized.
func observedBody(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile("testdata/arm429/" + name)
	require.NoError(t, err)
	return strings.NewReplacer(
		"<subscription-id>", observedSubscription,
		"<actor-id>", observedActor,
	).Replace(string(body))
}

func newThrottledAttempt(t *testing.T, method, rawURL, body string) (*policy.Request, *http.Response) {
	t.Helper()
	req, err := azruntime.NewRequest(t.Context(), method, rawURL)
	require.NoError(t, err)
	resp := &http.Response{
		Request:    req.Raw(),
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	return req, resp
}

func logAttemptJSON(t *testing.T, req *policy.Request, resp *http.Response, attempt int) (string, map[string]any) {
	t.Helper()
	var logs bytes.Buffer
	logger := logr.FromSlogHandler(slog.NewJSONHandler(&logs, nil))
	logThrottledAttempt(logger, req, resp, attempt)

	var event map[string]any
	require.NoError(t, json.Unmarshal(logs.Bytes(), &event))
	return logs.String(), event
}

func TestThrottledAttemptWithoutResponseDetails(t *testing.T) {
	t.Parallel()
	const requestURL = armTestEndpoint + "/"
	req, resp := newThrottledAttempt(t, http.MethodGet, requestURL, observedBody(t, "compute.txt"))

	_, event := logAttemptJSON(t, req, resp, 1)

	require.Equal(t, ARMThrottlingEventName, event["msg"])
	require.Equal(t, map[string]any{
		"attempt":                float64(1),
		"method":                 http.MethodGet,
		"status_code":            float64(http.StatusTooManyRequests),
		"url":                    requestURL,
		"target_subscription_id": "",
		"target_resource_type":   "",
		"error_message":          "",
	}, event["arm"])
}

func TestThrottledAttemptReportsRequestAndResponse(t *testing.T) {
	t.Parallel()
	req, resp := newThrottledAttempt(t, http.MethodPatch, identityURL, observedBody(t, "subscription-actor.json"))
	resp.Header.Set("Retry-After-Ms", "1500")

	_, event := logAttemptJSON(t, req, resp, 2)

	const wantMessage = "Number of 'read' requests for subscription '" + observedSubscription +
		"' actor '" + observedActor + "' exceeded. Please try again after '10' seconds" +
		" after additional tokens are available. Refer to [redacted-url] for additional information."

	require.Equal(t, ARMThrottlingEventName, event["msg"])
	require.Equal(t, map[string]any{
		"attempt":                float64(2),
		"method":                 http.MethodPatch,
		"status_code":            float64(http.StatusTooManyRequests),
		"url":                    strings.ToLower(identityURL),
		"target_subscription_id": observedSubscription,
		"target_resource_type":   "microsoft.managedidentity/userassignedidentities",
		"error_message":          wantMessage,
		// 1500ms rounds up to 2 seconds.
		"retry_after_seconds": float64(2),
	}, event["arm"])
}

func TestThrottledAttemptOmitsSecrets(t *testing.T) {
	t.Parallel()
	rawURL := identityURL + "?api-version=2024-01-01&sig=secret-query#secret-fragment"
	body := `{"error":{"code":"TooManyRequests","message":"See https://aka.ms/srpthrottlinglimits?sig=body-secret"}}`
	req, resp := newThrottledAttempt(t, http.MethodGet, rawURL, body)
	req.Raw().Header.Set("Authorization", "Bearer secret-token")
	req.Raw().URL.User = url.UserPassword("secret-user", "secret-password")

	raw, event := logAttemptJSON(t, req, resp, 1)

	require.Equal(t, ARMThrottlingEventName, event["msg"])
	for _, secret := range []string{
		"secret-token", "secret-query", "secret-fragment", "secret-user", "secret-password",
		"body-secret", "https://aka.ms/srpthrottlinglimits",
	} {
		require.NotContains(t, raw, secret)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func TestARMThrottlingPolicy(t *testing.T) {
	t.Parallel()
	newPipeline := func(transport roundTripFunc, maxRetries int32) azruntime.Pipeline {
		opts := policy.ClientOptions{
			Transport: transport,
			Telemetry: policy.TelemetryOptions{Disabled: true},
			Retry: policy.RetryOptions{
				MaxRetries:    maxRetries,
				RetryDelay:    time.Nanosecond,
				MaxRetryDelay: time.Nanosecond,
			},
			PerRetryPolicies: []policy.Policy{ARMThrottlingPolicy{}},
		}
		return azruntime.NewPipeline("throttling-test", "v0.0.0", azruntime.PipelineOptions{}, &opts)
	}

	t.Run("logs only 429 retries with incrementing attempts and preserves logger context", func(t *testing.T) {
		t.Parallel()
		statuses := []int{http.StatusInternalServerError, http.StatusTooManyRequests, http.StatusTooManyRequests, http.StatusOK}
		calls := 0
		pl := newPipeline(func(req *http.Request) (*http.Response, error) {
			status := statuses[calls]
			calls++
			return &http.Response{Request: req, StatusCode: status, Header: http.Header{}, Body: http.NoBody}, nil
		}, 3)

		var logs bytes.Buffer
		logger := logr.FromSlogHandler(slog.NewJSONHandler(&logs, nil)).WithValues("arm_call_origin", "cosmos_startup_discovery")
		req, err := azruntime.NewRequest(logr.NewContext(t.Context(), logger), http.MethodGet, identityURL)
		require.NoError(t, err)

		resp, err := pl.Do(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, 4, calls)

		dec := json.NewDecoder(&logs)
		for _, wantAttempt := range []float64{2, 3} {
			var event map[string]any
			require.NoError(t, dec.Decode(&event))
			require.Equal(t, ARMThrottlingEventName, event["msg"])
			require.Equal(t, "cosmos_startup_discovery", event["arm_call_origin"])
			require.Equal(t, wantAttempt, event["arm"].(map[string]any)["attempt"])
		}
		require.False(t, dec.More())
	})

	t.Run("preserves response body for caller", func(t *testing.T) {
		t.Parallel()
		body := observedBody(t, "subscription-actor.json")
		pl := newPipeline(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				Request:    req,
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}, -1)

		var logs bytes.Buffer
		req, err := azruntime.NewRequest(logr.NewContext(t.Context(), logr.FromSlogHandler(slog.NewJSONHandler(&logs, nil))), http.MethodGet, identityURL)
		require.NoError(t, err)

		resp, err := pl.Do(req)
		require.NoError(t, err)
		payload, err := azruntime.Payload(resp)
		require.NoError(t, err)
		require.Equal(t, body, string(payload))
	})

	t.Run("preserves transport error without logging", func(t *testing.T) {
		t.Parallel()
		transportErr := errors.New("boom")
		pl := newPipeline(func(*http.Request) (*http.Response, error) { return nil, transportErr }, -1)

		var logs bytes.Buffer
		req, err := azruntime.NewRequest(logr.NewContext(t.Context(), logr.FromSlogHandler(slog.NewJSONHandler(&logs, nil))), http.MethodGet, identityURL)
		require.NoError(t, err)

		_, err = pl.Do(req)
		require.ErrorIs(t, err, transportErr)
		require.Empty(t, logs.String())
	})
}
