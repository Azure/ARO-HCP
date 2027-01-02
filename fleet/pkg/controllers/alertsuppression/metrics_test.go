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

package alertsuppression

import (
	"errors"
	"net/http"
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/metrics/legacyregistry"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
)

// statusCodeTransport answers every request with the given status code.
type statusCodeTransport struct {
	statusCode int
}

func (t statusCodeTransport) Do(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: t.statusCode,
		Request:    req,
		Body:       http.NoBody,
	}, nil
}

// errorTransport fails every request without an HTTP response.
type errorTransport struct{}

func (errorTransport) Do(*http.Request) (*http.Response, error) {
	return nil, errors.New("transport failure")
}

func TestPublishSuppressionMetrics(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	spec := func(end time.Time) *fleetapi.AlertSuppressionSpec {
		return &fleetapi.AlertSuppressionSpec{
			Start: metav1.Time{Time: now.Add(-time.Hour)},
			End:   metav1.Time{Time: end},
		}
	}
	// Each subtest owns a dedicated alert rule, keeping its series apart
	// from every other (parallel) test publishing to the global gauges.
	expectNone := func(t *testing.T, alertRule string) {
		t.Helper()
		require.Empty(t, gaugeSeries(t, suppressionWindowStart, testScope, alertRule))
		require.Empty(t, gaugeSeries(t, suppressionWindowEnd, testScope, alertRule))
	}

	t.Run("an unended suppression publishes its window", func(t *testing.T) {
		t.Parallel()
		const alertRule = "metrics-publish/Unended"
		end := now.Add(time.Hour)
		publishSuppressionMetrics(testScope, alertRule, spec(end), now)
		require.Equal(t, map[string]float64{"": float64(now.Add(-time.Hour).Unix())}, gaugeSeries(t, suppressionWindowStart, testScope, alertRule))
		require.Equal(t, map[string]float64{"": float64(end.Unix())}, gaugeSeries(t, suppressionWindowEnd, testScope, alertRule))
	})

	t.Run("a re-declaration overwrites the window in place", func(t *testing.T) {
		t.Parallel()
		const alertRule = "metrics-publish/Redeclare"
		end := now.Add(time.Hour)
		newEnd := now.Add(2 * time.Hour)
		publishSuppressionMetrics(testScope, alertRule, spec(end), now)
		publishSuppressionMetrics(testScope, alertRule, spec(newEnd), now)
		require.Equal(t, map[string]float64{"": float64(newEnd.Unix())}, gaugeSeries(t, suppressionWindowEnd, testScope, alertRule),
			"the window series is overwritten in place, with a single current value")
	})

	t.Run("a cleared suppression removes its series", func(t *testing.T) {
		t.Parallel()
		const alertRule = "metrics-publish/Cleared"
		publishSuppressionMetrics(testScope, alertRule, spec(now.Add(time.Hour)), now)
		publishSuppressionMetrics(testScope, alertRule, nil, now)
		expectNone(t, alertRule)
	})

	t.Run("an ended suppression removes its series", func(t *testing.T) {
		t.Parallel()
		const alertRule = "metrics-publish/Ended"
		end := now.Add(time.Hour)
		publishSuppressionMetrics(testScope, alertRule, spec(end), now)
		publishSuppressionMetrics(testScope, alertRule, spec(end), end)
		expectNone(t, alertRule)
	})

	t.Run("an ended suppression publishes nothing", func(t *testing.T) {
		t.Parallel()
		const alertRule = "metrics-publish/AlreadyEnded"
		publishSuppressionMetrics(testScope, alertRule, spec(now.Add(-time.Minute)), now)
		expectNone(t, alertRule)
	})
}

func TestGetResourceType(t *testing.T) {
	t.Parallel()

	const subscription = "/subscriptions/00000000-0000-0000-0000-000000000000"
	tests := []struct {
		name string
		path string
		want string
	}{
		{
			name: "one alert processing rule",
			path: subscription + "/resourceGroups/test-rg/providers/Microsoft.AlertsManagement/actionRules/rule-one",
			want: "actionrules",
		},
		{
			name: "alert processing rules collection",
			path: subscription + "/resourceGroups/test-rg/providers/Microsoft.AlertsManagement/actionRules",
			want: "actionrules",
		},
		{
			name: "one prometheus rule group",
			path: subscription + "/resourceGroups/test-rg/providers/Microsoft.AlertsManagement/prometheusRuleGroups/group-one",
			want: "prometheusrulegroups",
		},
		{
			name: "prometheus rule groups collection",
			path: subscription + "/resourceGroups/test-rg/providers/Microsoft.AlertsManagement/prometheusRuleGroups",
			want: "prometheusrulegroups",
		},
		{
			name: "resource type is lowercased and provider matching is case insensitive",
			path: subscription + "/resourceGroups/test-rg/providers/microsoft.alertsmanagement/actionRules/rule-one",
			want: "actionrules",
		},
		{
			name: "a non-AlertsManagement path falls back to other",
			path: subscription + "/resourceGroups/test-rg/providers/Microsoft.Compute/virtualMachines/vm-one",
			want: "other",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			// getResourceType reads only the URL path; the method is irrelevant.
			req, err := http.NewRequest(http.MethodGet, "https://management.azure.com"+test.path, nil)
			require.NoError(t, err)
			require.Equal(t, test.want, getResourceType(req))
		})
	}
}

func TestWithAPIRequestPolicyCopiesOptions(t *testing.T) {
	t.Parallel()

	// Seed a non-empty slice with spare capacity: appending to it without
	// copying would write into the caller's backing array. An empty slice
	// could not tell the two apart, since appending to a nil slice
	// allocates independently.
	seed := policy.Policy(apiRequestPolicy{})
	policies := make([]policy.Policy, 1, 2)
	policies[0] = seed
	shared := &policy.ClientOptions{PerRetryPolicies: policies}

	armOptions := withAPIRequestPolicy(shared)

	// The returned options carry the seeded policies plus the recorder.
	require.Len(t, armOptions.PerRetryPolicies, 2)
	require.Equal(t, seed, armOptions.PerRetryPolicies[0])
	require.IsType(t, apiRequestPolicy{}, armOptions.PerRetryPolicies[1])

	// The caller's slice is unchanged — and, the part an empty-seeded test
	// cannot see, its spare capacity was not written into: a shared backing
	// array would surface here as the appended policy.
	require.Len(t, shared.PerRetryPolicies, 1)
	require.Nil(t, shared.PerRetryPolicies[:cap(policies)][len(policies)],
		"the caller's backing array must not be shared with the returned options")
}

// TestAPIRequestPolicyRecordsStatusCodes asserts that the policy records
// every request attempt with its HTTP status code: a 404 response, a
// transport failure without a response, and the SDK client's operations
// against the fake server transport. It is deliberately not parallel: the
// API request counter is package-global, and parallel tests would race
// with these delta assertions.
func TestAPIRequestPolicyRecordsStatusCodes(t *testing.T) {
	ctx := t.Context()
	// api is the lowercased ARM resource type; operation is the HTTP method.
	counter := func(method, statusCode string) float64 {
		return promtestutil.ToFloat64(apiRequestsTotal.WithLabelValues("actionrules", method, statusCode))
	}

	const ruleURL = "https://management.azure.com/subscriptions/" + testSubscription +
		"/resourceGroups/" + testResourceGrp + "/providers/Microsoft.AlertsManagement/actionRules/some-rule"
	newPipeline := func(transport policy.Transporter) runtime.Pipeline {
		return runtime.NewPipeline("test", "v0", runtime.PipelineOptions{}, &policy.ClientOptions{
			Transport: transport,
			// Transport failures are retriable by default; pin the
			// attempt count so the delta assertions are exact.
			Retry:            policy.RetryOptions{MaxRetries: -1},
			PerRetryPolicies: []policy.Policy{apiRequestPolicy{}},
		})
	}

	// A 404 response is recorded with its status code. (The fake server
	// transport cannot produce this: its error responders bypass HTTP, so
	// the 404 path is exercised through a raw pipeline.)
	before := counter(http.MethodGet, "404")
	req, err := runtime.NewRequest(ctx, http.MethodGet, ruleURL)
	require.NoError(t, err)
	resp, err := newPipeline(statusCodeTransport{http.StatusNotFound}).Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, before+1, counter(http.MethodGet, "404"))

	// An attempt that fails without an HTTP response is no_response.
	before = counter(http.MethodPut, "no_response")
	req, err = runtime.NewRequest(ctx, http.MethodPut, ruleURL)
	require.NoError(t, err)
	_, err = newPipeline(errorTransport{}).Do(req)
	require.Error(t, err)
	require.Equal(t, before+1, counter(http.MethodPut, "no_response"))

	// The SDK client records every wrapper operation, status codes
	// included, without any telemetry at the call sites.
	apr := newFakeAPRServer()
	client := apr.newAPRClient(t)

	rule := RenderAlertProcessingRule(testScope, testAlertRule, suppressionSpec(t, nil), testAMWResourceID, nil, 0)

	before = counter(http.MethodPut, "200")
	_, err = client.createOrUpdate(ctx, testResourceGrp, rule)
	require.NoError(t, err)
	require.Equal(t, before+1, counter(http.MethodPut, "200"))

	before = counter(http.MethodDelete, "200")
	err = client.delete(ctx, testResourceGrp, *rule.Name)
	require.NoError(t, err)
	require.Equal(t, before+1, counter(http.MethodDelete, "200"))

	before = counter(http.MethodGet, "200")
	_, err = client.listByResourceGroup(ctx, testResourceGrp)
	require.NoError(t, err)
	require.Equal(t, before+1, counter(http.MethodGet, "200"))

	// The policy's samples are exposed through the controller registry.
	count, err := promtestutil.GatherAndCount(legacyregistry.DefaultGatherer, "alertsuppression_api_requests_total")
	require.NoError(t, err)
	require.Positive(t, count)
}
