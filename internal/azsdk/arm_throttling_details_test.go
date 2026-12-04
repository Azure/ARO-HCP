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
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

// Pad a captured body with JSON whitespace to test the parser budget without
// changing the provider's error message.
func TestARMErrorSizeLimit(t *testing.T) {
	body, err := os.ReadFile("testdata/arm429/storage.json")
	require.NoError(t, err)
	atLimit := string(body) + strings.Repeat(" ", maxErrorBodyBytes-len(body))

	parsed := parseARMError(&http.Response{Body: io.NopCloser(strings.NewReader(atLimit))})
	require.Equal(t, "TooManyRequests", parsed.Code)

	parsed = parseARMError(&http.Response{Body: io.NopCloser(strings.NewReader(atLimit + ` `))})
	require.Empty(t, parsed)
}

func TestConflictingQuotaEvidence(t *testing.T) {
	// Combine two observed explanations to exercise ambiguity; this is not
	// an additional captured Azure response.
	var messages []string
	for _, file := range []string{"msi-subscription.json", "msi-tenant.json"} {
		data, err := os.ReadFile("testdata/arm429/" + file)
		require.NoError(t, err)
		var body armErrorBody
		require.NoError(t, json.Unmarshal(data, &body))
		message := strings.NewReplacer("<subscription-id>", "00000000-0000-0000-0000-000000000001", "<tenant-id>", "00000000-0000-0000-0000-000000000002").Replace(body.Error.Message)
		require.NotEmpty(t, classifyThrottling(message).ID)
		messages = append(messages, message)
	}

	result := classifyThrottling(strings.Join(messages, " "))

	require.Equal(t, throttleClassification{Scope: throttleScopeUnknown}, result)
}

func TestRedactingMessagePreservesQuotaEvidence(t *testing.T) {
	data, err := os.ReadFile("testdata/arm429/msi-tenant.json")
	require.NoError(t, err)
	var body armErrorBody
	require.NoError(t, json.Unmarshal(data, &body))
	const tenant = "00000000-0000-0000-0000-000000000002"
	// Inject a credential marker into the captured message to exercise the
	// redaction path without weakening the free-text redactor.
	body.Error.Message = strings.ReplaceAll(body.Error.Message, "<tenant-id>", tenant) + " Bearer test-secret"
	data, err = json.Marshal(body)
	require.NoError(t, err)

	result := parseARMError(&http.Response{Body: io.NopCloser(bytes.NewReader(data))})

	require.Equal(t, "[redacted]", result.Message)
	require.Equal(t, throttleClassification{Scope: "tenant", ID: tenant}, result.Limit)
}

// Bodies observed in INT West US 3 and production East US 2, Dec 1-2 2026.
// Each captured fixture must parse to the code, limiting scope, and limiting ID
// that its message names, or stay unknown when it names none. An unparseable
// body yields an empty failure;
func TestParseARMErrorClassifiesObservedBodies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		fixture, code, scope, limitID, messageFragment string
	}{
		{"compute.txt", "", "", "", ""},
		{"msi-subscription.json", "429", "subscription", observedSubscription, "issued too many requests"},
		{"msi-tenant.json", "429", "tenant", observedTenant, "issued too many requests"},
		{"network-capitalized.json", "RetryableError", "subscription", observedSubscription, "The call can be retried in 14 seconds."},
		{"network-details.json", "RetryableError", "subscription", observedSubscription, "The call can be retried in 5 seconds."},
		{"storage.json", "TooManyRequests", "unknown", "", "Read_ObservationWindow_00:05:00"},
		{"subscription-actor.json", "SubscriptionRequestsThrottled", "subscription", observedSubscription, "actor '" + observedActor + "'"},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			t.Parallel()

			failure := parseARMError(&http.Response{Body: io.NopCloser(strings.NewReader(observedBody(t, tc.fixture)))})

			require.Equal(t, tc.code, failure.Code)
			require.Equal(t, tc.scope, failure.Limit.Scope)
			require.Equal(t, tc.limitID, failure.Limit.ID)
			if tc.messageFragment == "" {
				require.Empty(t, failure.Message)
			} else {
				require.Contains(t, failure.Message, tc.messageFragment)
			}
		})
	}
}

// retry_after_seconds normalizes the server-advised delay from whichever
// throttling header is present, honoring the same header precedence as the Azure
// SDK, rounding sub-second values up, and never parsing the delay out of the
// error message.
func TestRetryAfterSeconds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    int64
	}{
		{"seconds header", map[string]string{"Retry-After": "30"}, 30},
		{"surrounding whitespace", map[string]string{"Retry-After": " 30 "}, 30},
		// Millisecond headers round up: 1500ms -> 2s, a bare 1ms -> 1s.
		{"retry-after-ms rounds up", map[string]string{"Retry-After-Ms": "1500"}, 2},
		{"x-ms-retry-after-ms rounds up", map[string]string{"x-ms-retry-after-ms": "2001"}, 3},
		{"whole-second ms value", map[string]string{"Retry-After-Ms": "2000"}, 2},
		{"sub-second ms value", map[string]string{"x-ms-retry-after-ms": "1"}, 1},
		// Preference order: a valid ms header wins over the seconds header.
		{
			name:    "ms header preferred over seconds",
			headers: map[string]string{"Retry-After-Ms": "1500", "Retry-After": "30"},
			want:    2,
		},
		// An invalid higher-preference header is skipped for the next one.
		{
			name:    "falls through an invalid higher-preference header",
			headers: map[string]string{"Retry-After-Ms": "nope", "x-ms-retry-after-ms": "2500"},
			want:    3,
		},
		{"absent", nil, 0},
		{"non-numeric", map[string]string{"Retry-After": "soon"}, 0},
		{"zero", map[string]string{"Retry-After": "0"}, 0},
		{"negative", map[string]string{"Retry-After": "-5"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := &http.Response{Header: http.Header{}}
			for name, value := range tc.headers {
				resp.Header.Set(name, value)
			}
			require.Equal(t, tc.want, retryAfterSeconds(resp))
		})
	}

	// The Retry-After header also accepts an HTTP-date, measured as the delay
	// from now;
	future := &http.Response{Header: http.Header{"Retry-After": {time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)}}}
	result := retryAfterSeconds(future)
	require.Positive(t, result)
	require.LessOrEqual(t, result, int64(time.Hour/time.Second))

	past := &http.Response{Header: http.Header{"Retry-After": {time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)}}}
	result = retryAfterSeconds(past)
	require.Zero(t, result)

	// A body whose message advises "Retry after 5 seconds" still yields nothing
	// without a header, confirming the message is never parsed for the delay.
	bodied := &http.Response{
		Header: http.Header{},
		Body:   io.NopCloser(strings.NewReader(observedBody(t, "msi-subscription.json"))),
	}
	require.Contains(t, parseARMError(bodied).Message, "Retry after 5 seconds")
	require.Zero(t, retryAfterSeconds(bodied))
}

func TestARMTargetURL(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ rawURL, want string }{
		{"https://management.azure.com/subscriptions/sub", "https://management.azure.com/subscriptions/sub"},
		{"https://management.azure.com/subscriptions/sub?sig=secret", "https://management.azure.com/subscriptions/sub"},
		{"https://management.azure.com/subscriptions/sub#secret", "https://management.azure.com/subscriptions/sub"},
	} {
		parsed, err := url.Parse(tc.rawURL)
		require.NoError(t, err)

		result := armTargetURL(parsed)
		require.Equal(t, tc.want, result)
	}

	result := armTargetURL(nil)
	require.Empty(t, result)

	result = armTargetURL(&url.URL{Scheme: "https", Path: "/no-host"})
	require.Empty(t, result)

	// A raw query smuggled into the path cannot be split off safely.
	result = armTargetURL(&url.URL{Scheme: "https", Host: "management.azure.com", Path: "/subscriptions/sub?sig=secret"})
	require.Equal(t, "https://management.azure.com/[redacted]", result)
}

// The target subscription comes from the request path alone.
func TestParseARMTargetSubscription(t *testing.T) {
	t.Parallel()
	const sub = "00000000-0000-0000-0000-000000000001"
	for _, tc := range []struct {
		name, path, wantSub string
	}{
		{"subscription route", "/subscriptions/" + sub + "/providers/Microsoft.Example/operations", sub},
		{"escaped child keeps the subscription prefix", "/subscriptions/" + sub + "/providers/Microsoft.Example/operations/a%2Fb", sub},
		{"no subscription in the route", "/providers/Microsoft.Example/operations", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parsed, err := url.Parse("https://management.azure.com" + tc.path)
			require.NoError(t, err)

			result := parseARMTarget(parsed, http.MethodGet)

			require.Equal(t, tc.wantSub, result.SubscriptionID)
		})
	}

	result := parseARMTarget(nil, http.MethodGet)
	require.Empty(t, result.SubscriptionID)
}

// Collection reads, actions, and polling must yield a resource type without
// inventing a resource the request did not name. Only a route that addresses a
// single resource reports a target_resource_id
func TestParseARMTargetRoutes(t *testing.T) {
	t.Parallel()
	base := "https://management.azure.com/subscriptions/" + observedSubscription
	for _, tc := range []struct {
		name, method, url, wantType, wantResource string
	}{
		{
			name:     "collection read",
			url:      base + "/resourceGroups/rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities",
			wantType: "microsoft.managedidentity/userassignedidentities",
		},
		{
			name:     "action on a resource",
			method:   http.MethodPost,
			url:      base + "/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm/restart",
			wantType: "microsoft.compute/virtualmachines",
		},
		{
			name:         "nested resource",
			url:          base + "/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/subnet",
			wantType:     "microsoft.network/virtualnetworks/subnets",
			wantResource: "/subscriptions/" + observedSubscription + "/resourcegroups/rg/providers/microsoft.network/virtualnetworks/vnet/subnets/subnet",
		},
		{
			name:     "paged list",
			url:      base + "/providers/Microsoft.Compute/virtualMachines?$skiptoken=opaque",
			wantType: "microsoft.compute/virtualmachines",
		},
		{
			// The polling URL names the operation, not the resource being
			// provisioned, so no original target is claimed.
			name:         "operation status polling",
			url:          base + "/providers/Microsoft.Compute/locations/westus/operations/operation-id",
			wantType:     "microsoft.compute/locations/operations",
			wantResource: "/subscriptions/" + observedSubscription + "/providers/microsoft.compute/locations/westus/operations/operation-id",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			method := tc.method
			if method == "" {
				method = http.MethodGet
			}
			parsed, err := url.Parse(tc.url)
			require.NoError(t, err)

			target := parseARMTarget(parsed, method)
			require.Equal(t, observedSubscription, target.SubscriptionID)
			require.Equal(t, tc.wantType, target.ResourceType)
			require.Equal(t, tc.wantResource, target.ResourceID)
		})
	}
}

func TestTruncateText(t *testing.T) {
	t.Parallel()
	result := truncateText("short", 10)
	require.Equal(t, "short", result)

	result = truncateText(strings.Repeat("a", maxErrorMessageBytes*2), maxErrorMessageBytes)
	require.Len(t, result, maxErrorMessageBytes)
	require.True(t, strings.HasSuffix(result, truncationSuffix))

	// Cutting mid-rune would emit invalid UTF-8.
	result = truncateText(strings.Repeat("ä", 40), 41)
	require.True(t, utf8.ValidString(result))

	result = truncateText("abc", 1)
	require.Equal(t, truncationSuffix, result)
}
