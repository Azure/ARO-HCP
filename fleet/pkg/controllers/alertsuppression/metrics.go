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
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"k8s.io/component-base/metrics/legacyregistry"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
)

const (
	taskReconcile     = "reconcile"
	taskResultSuccess = "success"
	taskResultError   = "error"
)

var (
	suppressionWindowStart = promauto.With(legacyregistry.Registerer()).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "alertsuppression_window_start_timestamp_seconds",
			Help: "Start of the declared suppression window of the alert rule, as a Unix timestamp. Present while the window has not ended.",
		},
		[]string{"scope", "alert_rule"},
	)
	suppressionWindowEnd = promauto.With(legacyregistry.Registerer()).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "alertsuppression_window_end_timestamp_seconds",
			Help: "End of the declared suppression window of the alert rule, as a Unix timestamp. Present while the window has not ended.",
		},
		[]string{"scope", "alert_rule"},
	)

	actualRules = promauto.With(legacyregistry.Registerer()).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "alertsuppression_actual_rules",
			Help: "Controller-owned suppression rule resources present in the suppression mechanism.",
		},
		[]string{"mechanism", "subscription"},
	)

	stuckRules = promauto.With(legacyregistry.Registerer()).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "alertsuppression_stuck_rules",
			Help: "Rendered suppression rules persisting past their window or after their suppression was cleared.",
		},
		[]string{"mechanism", "subscription"},
	)

	catalogRules = promauto.With(legacyregistry.Registerer()).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "alertsuppression_catalog_rules",
			Help: "Prometheus alert rules discovered per Azure Monitor Workspace.",
		},
		[]string{"scope"},
	)

	reconcileTotal = promauto.With(legacyregistry.Registerer()).NewCounterVec(
		prometheus.CounterOpts{
			Name: "alertsuppression_reconcile_total",
			Help: "Total number of alert suppression reconcile cycles per task and result.",
		},
		[]string{"task", "result"},
	)

	reconcileErrors = promauto.With(legacyregistry.Registerer()).NewCounterVec(
		prometheus.CounterOpts{
			Name: "alertsuppression_reconcile_errors_total",
			Help: "Failed alert suppression reconcile cycles per task and error class.",
		},
		[]string{"task", "error_class"},
	)

	// We use this instead of workqueue metrics to adjust the bucket sizes.
	reconcileDuration = promauto.With(legacyregistry.Registerer()).NewHistogramVec(
		prometheus.HistogramOpts{
			Name: "alertsuppression_reconcile_duration_seconds",
			Help: "Duration of alert suppression reconcile tasks.",
			Buckets: []float64{
				0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600,
			},
		},
		[]string{"task"},
	)

	apiRequestsTotal = promauto.With(legacyregistry.Registerer()).NewCounterVec(
		prometheus.CounterOpts{
			Name: "alertsuppression_api_requests_total",
			Help: "Total number of Azure API request attempts issued by the alert suppression controller, by HTTP status code.",
		},
		[]string{"api", "operation", "status_code"},
	)
)

// publishSuppressionMetrics publishes window start/end gauges if the rule is actively
// suppressed, or deletes the rule's series if it is not suppressed.
func publishSuppressionMetrics(scope, alertRuleName string, suppression *fleetapi.AlertSuppressionSpec, now time.Time) {
	series := prometheus.Labels{"scope": scope, "alert_rule": alertRuleName}

	if suppression == nil || WindowEnded(now, suppression.End.Time) {
		suppressionWindowStart.Delete(series)
		suppressionWindowEnd.Delete(series)
		return
	}

	suppressionWindowStart.With(series).Set(float64(suppression.Start.Unix()))
	suppressionWindowEnd.With(series).Set(float64(suppression.End.Unix()))
}

func recordAPIRequest(req *http.Request, resp *http.Response) {
	result := "no_response"
	if resp != nil {
		result = strconv.Itoa(resp.StatusCode)
	}
	resourceType := getResourceType(req)
	apiRequestsTotal.WithLabelValues(resourceType, req.Method, result).Inc()
}

// apiRequestPolicy is an azcore per-retry pipeline policy that records
// every Azure API request attempt the controller's clients issue. This
// ensures every Azure API call is recorded without additional controller
// logic, and is the only way to get access to the actual response status
// codes.
//
// TODO: consider adding a similar policy to the fleet wide client
// options so that all controllers benefit from a generic ARM api metric,
// similar to the comosdb metrics provided by arohcp-cosmos-client.
type apiRequestPolicy struct{}

// Do implements policy.Policy.
func (apiRequestPolicy) Do(req *policy.Request) (*http.Response, error) {
	resp, err := req.Next()
	recordAPIRequest(req.Raw(), resp)
	return resp, err
}

// withAPIRequestPolicy returns a copy of the fleet wide client options
// with the addition of the apiRequestPolicy, ensuring that the backing
// array for the original client option's PerRetryPolicies slice is not
// changed.
func withAPIRequestPolicy(clientOptions *policy.ClientOptions) *azcorearm.ClientOptions {
	options := azcorearm.ClientOptions{ClientOptions: *clientOptions}
	options.PerRetryPolicies = make([]policy.Policy, len(clientOptions.PerRetryPolicies), len(clientOptions.PerRetryPolicies)+1)
	copy(options.PerRetryPolicies, clientOptions.PerRetryPolicies)
	options.PerRetryPolicies = append(options.PerRetryPolicies, apiRequestPolicy{})
	return &options
}

// getResourceType extracts the resource type from an ARM resource url.
func getResourceType(req *http.Request) string {
	resourceType := "other"

	// /subscriptions/{sub}/resourceGroups/{rg}/providers/Microsoft.AlertsManagement/<type>[/{name}]
	segments := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	for i := len(segments) - 2; i >= 0; i-- {
		if strings.EqualFold(segments[i], "microsoft.alertsmanagement") {
			resourceType = strings.ToLower(segments[i+1])
			break
		}
	}
	return resourceType
}

func errorClass(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errRecoveredPanic) {
		return "panic"
	}
	var respErr *azcore.ResponseError
	if errors.As(err, &respErr) {
		return strconv.Itoa(respErr.StatusCode)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}
	return "other"
}
