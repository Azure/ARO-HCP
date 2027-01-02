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

package githubactions

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
)

func testConfig(t *testing.T, baseURL string, exclude ...string) *config.Config {
	t.Helper()
	cfg := &config.Config{
		Timeout: "5s",
		Tenants: []config.TenantConfig{{
			TenantID:                       "tenant",
			ClientIDKeyVaultSecretName:     "client",
			ClientSecretKeyVaultSecretName: "secret",
		}},
		CIJobOutcomes: config.CIJobOutcomesConfig{
			ClusterURI: "http://localhost:8080", IngestionURI: "http://localhost:8081", Database: "local",
			TestNames: config.KustoTableConfig{Table: "ciTestNames"}, TestResults: config.KustoTableConfig{Table: "ciTestResults"},
		},
		CIFailurePatterns: config.CIFailurePatternsConfig{
			Results: config.KustoTableConfig{Table: "ciFailurePatterns", IngestionMapping: "ciFailurePatternsMapping"},
			Control: config.KustoTableConfig{Table: "ciFailurePatternControl", IngestionMapping: "ciFailurePatternControlMapping"},
		},
		CIRunRefs:      config.CIRunRefsConfig{Refs: config.KustoTableConfig{Table: "ciRunRefs", IngestionMapping: "ciRunRefsMapping"}},
		CIPullRequests: config.CIPullRequestsConfig{PullRequests: config.KustoTableConfig{Table: "ciPullRequests", IngestionMapping: "ciPullRequestsMapping"}, Repository: config.ProwRepositoryConfig{Org: "Azure", Name: "ARO-HCP"}},
		GitHubActions: config.GitHubActionsConfig{
			Enabled:            true,
			BaseURL:            baseURL,
			Interval:           "45m",
			Repository:         config.ProwRepositoryConfig{Org: "Azure", Name: "ARO-HCP"},
			WorkflowNamePrefix: "Deps & Tools: ",
			ExcludeWorkflows:   exclude,
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	return cfg
}

func gatherMetrics(t *testing.T, collector *Collector) map[string][]*dto.Metric {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(collector)
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	out := make(map[string][]*dto.Metric, len(families))
	for _, family := range families {
		out[family.GetName()] = family.GetMetric()
	}
	return out
}

func assertGauge(t *testing.T, metrics map[string][]*dto.Metric, name string, labels map[string]string, want float64) {
	t.Helper()
	for _, m := range metrics[name] {
		if labelsMatch(m, labels) {
			if got := m.GetGauge().GetValue(); got != want {
				t.Fatalf("metric %s%v = %v, want %v", name, labels, got, want)
			}
			return
		}
	}
	t.Fatalf("metric %s%v not found in %v", name, labels, metrics[name])
}

func assertCounter(t *testing.T, metrics map[string][]*dto.Metric, name string, labels map[string]string, want float64) {
	t.Helper()
	for _, m := range metrics[name] {
		if labelsMatch(m, labels) {
			if got := m.GetCounter().GetValue(); got != want {
				t.Fatalf("metric %s%v = %v, want %v", name, labels, got, want)
			}
			return
		}
	}
	t.Fatalf("metric %s%v not found in %v", name, labels, metrics[name])
}

func assertMetricAbsent(t *testing.T, metrics map[string][]*dto.Metric, name string, labels map[string]string) {
	t.Helper()
	for _, m := range metrics[name] {
		if labelsMatch(m, labels) {
			t.Fatalf("metric %s%v present, want absent", name, labels)
		}
	}
}

func labelsMatch(m *dto.Metric, want map[string]string) bool {
	if len(want) == 0 && len(m.GetLabel()) == 0 {
		return true
	}
	if len(m.GetLabel()) != len(want) {
		return false
	}
	for _, pair := range m.GetLabel() {
		if val, ok := want[pair.GetName()]; !ok || val != pair.GetValue() {
			return false
		}
	}
	return true
}

func TestCollectOnceFiltersWorkflowsAndClassifiesRuns(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var authHeader string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/actions/workflows":
			_, _ = io.WriteString(w, `{
				"workflows": [
					{"id": 1, "name": "Deps & Tools: CI and Dev Tools", "path": ".github/workflows/tool-version-updates.lock.yml", "state": "active"},
					{"id": 2, "name": "Deps & Tools: Update GitHub Actions", "path": ".github/workflows/depctl-actions-upgrade.yml", "state": "active"},
					{"id": 3, "name": "Deps & Tools: Disabled", "path": ".github/workflows/disabled.yml", "state": "disabled_manually"},
					{"id": 4, "name": "Deps & Tools: Excluded", "path": ".github/workflows/excluded.yml", "state": "active"},
					{"id": 5, "name": "Deps & Tools: Unknown History", "path": ".github/workflows/unknown.yml", "state": "active"},
					{"id": 6, "name": "Security: CodeQL Analysis", "path": ".github/workflows/codeql-analysis.yml", "state": "active"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/1/runs":
			if r.URL.Query().Get("page") == "2" {
				_, _ = io.WriteString(w, `{
					"workflow_runs": [
						{"id": 100, "conclusion": "timed_out", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/100", "updated_at": "2026-12-24T09:00:00Z"}
					]
				}`)
				return
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/Azure/ARO-HCP/actions/workflows/1/runs?status=completed&per_page=100&page=2>; rel="next"`, "http://"+r.Host))
			_, _ = io.WriteString(w, `{
				"workflow_runs": [
					{"id": 102, "conclusion": "cancelled", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/102", "updated_at": "2026-12-24T09:30:00Z"},
					{"id": 101, "conclusion": "skipped", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/101", "updated_at": "2026-12-24T09:15:00Z"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/2/runs":
			_, _ = io.WriteString(w, `{
				"workflow_runs": [
					{"id": 201, "conclusion": "stale", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/201", "updated_at": "2026-12-24T09:45:00Z"},
					{"id": 200, "conclusion": "success", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/200", "updated_at": "2026-12-24T08:00:00Z"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/5/runs":
			_, _ = io.WriteString(w, `{
				"workflow_runs": [
					{"id": 500, "conclusion": "skipped", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/500", "updated_at": "2026-12-24T08:00:00Z"}
				]
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	collector := NewCollector(
		testConfig(t, server.URL, "Deps & Tools: Excluded"),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithToken("test-token"),
		WithNow(func() time.Time { return now }),
	)

	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("collectOnce() error = %v", err)
	}
	if authHeader != "Bearer test-token" {
		t.Fatalf("Authorization header = %q, want Bearer test-token", authHeader)
	}

	metrics := gatherMetrics(t, collector)
	assertGauge(t, metrics, "github_actions_collection_success", nil, 1)
	assertGauge(t, metrics, "github_actions_collection_last_success_timestamp_seconds", nil, float64(now.Unix()))
	assertGauge(t, metrics, "github_actions_tracked_workflows", nil, 3)

	wf1Labels := map[string]string{
		"workflow_id":   "1",
		"workflow_name": "Deps & Tools: CI and Dev Tools",
		"workflow_path": ".github/workflows/tool-version-updates.lock.yml",
	}
	assertGauge(t, metrics, "github_actions_workflow_failing", wf1Labels, 1)
	assertGauge(t, metrics, "github_actions_workflow_last_poll_timestamp_seconds", wf1Labels, float64(now.Unix()))
	assertGauge(t, metrics, "github_actions_workflow_last_completion_timestamp_seconds", wf1Labels, float64(time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC).Unix()))
	assertGauge(t, metrics, "github_actions_workflow_last_run_info", map[string]string{
		"workflow_id":   "1",
		"workflow_name": "Deps & Tools: CI and Dev Tools",
		"workflow_path": ".github/workflows/tool-version-updates.lock.yml",
		"run_id":        "100",
		"conclusion":    "timed_out",
		"html_url":      "https://github.com/Azure/ARO-HCP/actions/runs/100",
	}, 1)

	wf2Labels := map[string]string{
		"workflow_id":   "2",
		"workflow_name": "Deps & Tools: Update GitHub Actions",
		"workflow_path": ".github/workflows/depctl-actions-upgrade.yml",
	}
	assertGauge(t, metrics, "github_actions_workflow_failing", wf2Labels, 0)
	assertGauge(t, metrics, "github_actions_workflow_last_poll_timestamp_seconds", wf2Labels, float64(now.Unix()))

	// Unknown-history workflow (complete scan, no decisive run, no prior state) emits a
	// verified empty series rather than a failure metric.
	unknownLabels := map[string]string{
		"workflow_id":   "5",
		"workflow_name": "Deps & Tools: Unknown History",
		"workflow_path": ".github/workflows/unknown.yml",
	}
	assertGauge(t, metrics, "github_actions_workflow_unverified", unknownLabels, 0)
	assertMetricAbsent(t, metrics, "github_actions_workflow_failing", unknownLabels)
}

func TestCollectOnceUsesETagCache(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/actions/workflows":
			if r.Header.Get("If-None-Match") == `"wf-etag"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"wf-etag"`)
			_, _ = io.WriteString(w, `{
				"workflows": [
					{"id": 1, "name": "Deps & Tools: Security Fixes", "path": ".github/workflows/dependabot-remediation.lock.yml", "state": "active"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/1/runs":
			if r.Header.Get("If-None-Match") == `"runs-etag"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"runs-etag"`)
			_, _ = io.WriteString(w, `{
				"workflow_runs": [
					{"id": 10, "conclusion": "failure", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/10", "updated_at": "2026-12-24T09:00:00Z"}
				]
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	collector := NewCollector(
		testConfig(t, server.URL),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithNow(func() time.Time { return now }),
	)

	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("initial collectOnce() error = %v", err)
	}

	now = now.Add(45 * time.Minute)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("cached collectOnce() error = %v", err)
	}
	metrics := gatherMetrics(t, collector)
	assertCounter(t, metrics, "github_actions_api_requests_total", map[string]string{"result": "ok"}, 2)
	assertCounter(t, metrics, "github_actions_api_requests_total", map[string]string{"result": "not_modified"}, 2)
	assertGauge(t, metrics, "github_actions_collection_last_success_timestamp_seconds", nil, float64(now.Unix()))
}

func TestCollectOnceHonorsRetryAfterAndRetainsStateOnPartialAndNonDecisivePolls(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var mode atomic.Int32 // 0=both fail/ok, 1=429 on wf1, 2=503 on wf1 while wf2 ok, 3=non-decisive only on wf2
	var runRequests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/actions/workflows":
			if r.Header.Get("If-None-Match") == `"wf-etag"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"wf-etag"`)
			_, _ = io.WriteString(w, `{
				"workflows": [
					{"id": 1, "name": "Deps & Tools: Security Fixes", "path": ".github/workflows/dependabot-remediation.lock.yml", "state": "active"},
					{"id": 2, "name": "Deps & Tools: Dependabot PRs", "path": ".github/workflows/dependency-maintenance.lock.yml", "state": "active"},
					{"id": 3, "name": "Deps & Tools: Update Go Toolchain", "path": ".github/workflows/go-toolchain-upgrade.lock.yml", "state": "active"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/1/runs":
			runRequests.Add(1)
			switch mode.Load() {
			case 1:
				w.Header().Set("Retry-After", "600")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"message":"rate limited"}`)
				return
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"message":"upstream 503"}`)
				return
			}
			_, _ = io.WriteString(w, `{
				"workflow_runs": [
					{"id": 10, "conclusion": "success", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/10", "updated_at": "2026-12-24T09:00:00Z"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/2/runs":
			runRequests.Add(1)
			if mode.Load() == 3 {
				_, _ = io.WriteString(w, `{
					"workflow_runs": [
						{"id": 21, "conclusion": "stale", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/21", "updated_at": "2026-12-24T10:50:00Z"},
						{"id": 20, "conclusion": "cancelled", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/20", "updated_at": "2026-12-24T10:45:00Z"}
					]
				}`)
				return
			}
			_, _ = io.WriteString(w, `{
				"workflow_runs": [
					{"id": 19, "conclusion": "failure", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/19", "updated_at": "2026-12-24T09:00:00Z"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/3/runs":
			runRequests.Add(1)
			_, _ = io.WriteString(w, `{
				"workflow_runs": [
					{"id": 30, "conclusion": "success", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/30", "updated_at": "2026-12-24T09:00:00Z"}
				]
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	collector := NewCollector(
		testConfig(t, server.URL),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithNow(func() time.Time { return now }),
	)

	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("initial collectOnce() error = %v", err)
	}
	wf1Labels := map[string]string{
		"workflow_id":   "1",
		"workflow_name": "Deps & Tools: Security Fixes",
		"workflow_path": ".github/workflows/dependabot-remediation.lock.yml",
	}
	wf2Labels := map[string]string{
		"workflow_id":   "2",
		"workflow_name": "Deps & Tools: Dependabot PRs",
		"workflow_path": ".github/workflows/dependency-maintenance.lock.yml",
	}
	wf3Labels := map[string]string{
		"workflow_id":   "3",
		"workflow_name": "Deps & Tools: Update Go Toolchain",
		"workflow_path": ".github/workflows/go-toolchain-upgrade.lock.yml",
	}

	// Rate limit on workflow 1 must abort the rest of the cycle immediately (no calls for wf 2 or 3).
	runRequests.Store(0)
	mode.Store(1)
	now = now.Add(45 * time.Minute)
	if err := collector.collectOnce(context.Background()); err == nil {
		t.Fatal("expected rate limit error, got nil")
	}
	if got := runRequests.Load(); got != 1 {
		t.Fatalf("run requests during rate-limited cycle = %d, want 1", got)
	}

	// Next poll within Retry-After (600s) must perform zero run requests and keep prior states.
	now = now.Add(5 * time.Minute)
	if err := collector.collectOnce(context.Background()); err == nil {
		t.Fatal("expected cooldown error, got nil")
	}
	if got := runRequests.Load(); got != 1 {
		t.Fatalf("run requests during cooldown = %d, want 1", got)
	}
	metrics := gatherMetrics(t, collector)
	assertGauge(t, metrics, "github_actions_workflow_failing", wf2Labels, 1)
	assertGauge(t, metrics, "github_actions_workflow_failing", wf3Labels, 0)

	// After cooldown expires, workflow 1 returning 503 stalls global collection_last_success_timestamp_seconds
	// while workflow 2's per-workflow poll timestamp still advances and preserves failing=1.
	mode.Store(2)
	pollTime := now.Add(15 * time.Minute)
	now = pollTime
	if err := collector.collectOnce(context.Background()); err == nil {
		t.Fatal("expected 503 error for workflow 1, got nil")
	}
	metrics = gatherMetrics(t, collector)
	assertGauge(t, metrics, "github_actions_collection_success", nil, 0)
	assertGauge(t, metrics, "github_actions_collection_last_success_timestamp_seconds", nil, float64(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC).Unix()))
	assertGauge(t, metrics, "github_actions_workflow_last_poll_timestamp_seconds", wf1Labels, float64(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC).Unix()))
	assertGauge(t, metrics, "github_actions_workflow_last_poll_timestamp_seconds", wf2Labels, float64(pollTime.Unix()))
	assertGauge(t, metrics, "github_actions_workflow_failing", wf2Labels, 1)

	// A clean poll where workflow 2 has only stale/cancelled runs retains its prior failing=1 state.
	mode.Store(3)
	now = now.Add(45 * time.Minute)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("non-decisive collectOnce() error = %v", err)
	}
	metrics = gatherMetrics(t, collector)
	assertGauge(t, metrics, "github_actions_collection_success", nil, 1)
	assertGauge(t, metrics, "github_actions_workflow_failing", wf2Labels, 1)
	assertGauge(t, metrics, "github_actions_workflow_last_poll_timestamp_seconds", wf2Labels, float64(now.Unix()))
}

func TestIsRateLimitedWithBody(t *testing.T) {
	testCases := []struct {
		name   string
		status int
		header http.Header
		body   []byte
		want   bool
	}{
		{name: "429 is rate limited", status: http.StatusTooManyRequests, want: true},
		{name: "403 with remaining quota zero is rate limited", status: http.StatusForbidden, header: http.Header{"X-Ratelimit-Remaining": []string{"0"}}, want: true},
		{name: "403 with retry-after is rate limited", status: http.StatusForbidden, header: http.Header{"Retry-After": []string{"30"}}, want: true},
		{name: "403 secondary rate limit message without retry-after is recognized", status: http.StatusForbidden, body: []byte(`{"message":"You have exceeded a secondary rate limit"}`), want: true},
		{name: "403 abuse detection message without retry-after is recognized", status: http.StatusForbidden, body: []byte(`{"message":"abuse detection mechanism triggered"}`), want: true},
		{name: "403 ordinary permission error is not rate limited", status: http.StatusForbidden, body: []byte(`{"message":"Resource not accessible by integration"}`), want: false},
		{name: "500 server error is not rate limited", status: http.StatusInternalServerError, want: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			header := tc.header
			if header == nil {
				header = http.Header{}
			}
			resp := &http.Response{
				StatusCode: tc.status,
				Header:     header,
			}
			if got := isRateLimitedWithBody(resp, tc.body); got != tc.want {
				t.Fatalf("isRateLimitedWithBody() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCollectOnceRetriesOnFirstFailure(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/Azure/ARO-HCP/actions/workflows" && atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/repos/Azure/ARO-HCP/actions/workflows" {
			_, _ = io.WriteString(w, `{"workflows": []}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	collector := NewCollector(
		testConfig(t, server.URL),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithNow(func() time.Time { return now }),
	)

	if err := collector.collectOnce(context.Background()); err == nil {
		t.Fatal("first collectOnce() error = nil, want first-attempt failure")
	}
	now = now.Add(5 * time.Minute)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("second collectOnce() error = %v, want discovery retry after backoff to succeed", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("requests = %d, want 2 (initial failure + one after backoff)", got)
	}
	metrics := gatherMetrics(t, collector)
	assertGauge(t, metrics, "github_actions_collection_success", nil, 1)
}

func TestStartPollsEveryTickAndObservesFailureAndRecovery(t *testing.T) {
	var mu sync.Mutex
	conclusion := "success"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/actions/workflows":
			_, _ = io.WriteString(w, `{
				"workflows": [
					{"id": 1, "name": "Deps & Tools: Security Fixes", "path": ".github/workflows/dependabot-remediation.lock.yml", "state": "active"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/1/runs":
			mu.Lock()
			current := conclusion
			mu.Unlock()
			_, _ = fmt.Fprintf(w, `{
				"workflow_runs": [
					{"id": 10, "conclusion": %q, "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/10", "updated_at": "2026-12-24T09:00:00Z"}
				]
			}`, current)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := testConfig(t, server.URL)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	interval := 20 * time.Millisecond
	cfg.GitHubActions.Interval = interval.String()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}

	var clockMu sync.Mutex
	clock := now
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clock
	}
	collector := NewCollector(
		cfg,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithNow(nowFn),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go collector.Start(ctx)

	waitFor := func(want float64) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			metrics := gatherMetrics(t, collector)
			found := false
			for _, m := range metrics["github_actions_workflow_failing"] {
				if m.GetGauge().GetValue() == want {
					found = true
				}
			}
			if found {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("workflow_failing never observed value %v within timeout", want)
	}

	waitFor(0)
	mu.Lock()
	conclusion = "failure"
	mu.Unlock()
	clockMu.Lock()
	clock = clock.Add(interval)
	clockMu.Unlock()
	waitFor(1)
	mu.Lock()
	conclusion = "success"
	mu.Unlock()
	clockMu.Lock()
	clock = clock.Add(interval)
	clockMu.Unlock()
	waitFor(0)
}

func TestCollectOnceReportsTruncatedHistoryAsInconclusive(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	truncated := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/actions/workflows":
			_, _ = io.WriteString(w, `{
				"workflows": [
					{"id": 1, "name": "Deps & Tools: Security Fixes", "path": ".github/workflows/dependabot-remediation.lock.yml", "state": "active"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/1/runs":
			mu.Lock()
			isTruncated := truncated
			mu.Unlock()
			if !isTruncated {
				_, _ = io.WriteString(w, `{
					"workflow_runs": [
						{"id": 10, "conclusion": "failure", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/10", "updated_at": "2026-12-24T09:00:00Z"}
					]
				}`)
				return
			}
			page := 1
			if pageRaw := r.URL.Query().Get("page"); pageRaw != "" {
				parsed, err := strconv.Atoi(pageRaw)
				if err == nil {
					page = parsed
				}
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/Azure/ARO-HCP/actions/workflows/1/runs?status=completed&per_page=100&page=%d>; rel="next"`, "http://"+r.Host, page+1))
			var runs strings.Builder
			for i := 0; i < 100; i++ {
				fmt.Fprintf(&runs, `{"id": %d, "conclusion": "skipped", "updated_at": "2026-12-24T08:00:00Z"},`, page*1000+i)
			}
			_, _ = fmt.Fprintf(w, `{"workflow_runs": [%s]}`, strings.TrimSuffix(runs.String(), ","))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	collector := NewCollector(
		testConfig(t, server.URL),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithNow(func() time.Time { return now }),
	)

	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("initial collectOnce() error = %v", err)
	}
	initialSuccess := float64(now.Unix())
	wfLabels := map[string]string{
		"workflow_id":   "1",
		"workflow_name": "Deps & Tools: Security Fixes",
		"workflow_path": ".github/workflows/dependabot-remediation.lock.yml",
	}

	mu.Lock()
	truncated = true
	mu.Unlock()
	now = now.Add(45 * time.Minute)
	if err := collector.collectOnce(context.Background()); err == nil {
		t.Fatal("truncated collectOnce() error = nil, want inconclusive-scan error")
	}

	metrics := gatherMetrics(t, collector)
	assertGauge(t, metrics, "github_actions_collection_success", nil, 0)
	assertGauge(t, metrics, "github_actions_collection_last_success_timestamp_seconds", nil, initialSuccess)
	assertGauge(t, metrics, "github_actions_workflow_failing", wfLabels, 1)
	assertGauge(t, metrics, "github_actions_workflow_last_poll_timestamp_seconds", wfLabels, initialSuccess)
}

func TestClassifyConclusion(t *testing.T) {
	testCases := []struct {
		conclusion   string
		wantFailing  bool
		wantDecisive bool
	}{
		{conclusion: "", wantFailing: false, wantDecisive: false},
		{conclusion: "cancelled", wantFailing: false, wantDecisive: false},
		{conclusion: "skipped", wantFailing: false, wantDecisive: false},
		{conclusion: "stale", wantFailing: false, wantDecisive: false},
		{conclusion: "unknown_future_state", wantFailing: false, wantDecisive: false},
		{conclusion: "success", wantFailing: false, wantDecisive: true},
		{conclusion: "neutral", wantFailing: false, wantDecisive: true},
		{conclusion: "failure", wantFailing: true, wantDecisive: true},
		{conclusion: "timed_out", wantFailing: true, wantDecisive: true},
		{conclusion: "startup_failure", wantFailing: true, wantDecisive: true},
		{conclusion: "action_required", wantFailing: true, wantDecisive: true},
		{conclusion: "FAILURE", wantFailing: true, wantDecisive: true},
	}

	for _, tc := range testCases {
		t.Run(tc.conclusion, func(t *testing.T) {
			failing, decisive := classifyConclusion(tc.conclusion)
			if failing != tc.wantFailing || decisive != tc.wantDecisive {
				t.Fatalf("classifyConclusion(%q) = (%v, %v), want (%v, %v)", tc.conclusion, failing, decisive, tc.wantFailing, tc.wantDecisive)
			}
		})
	}
}

func TestCollectOnceRetriesOnlyFailedWorkflowWithBackoffAndBudget(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var countsMu sync.Mutex
	runRequests := map[int64]int{}
	workflowRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/actions/workflows":
			countsMu.Lock()
			workflowRequests++
			countsMu.Unlock()
			_, _ = io.WriteString(w, `{
				"workflows": [
					{"id": 1, "name": "Deps & Tools: CI and Dev Tools", "path": ".github/workflows/ci.yml", "state": "active"},
					{"id": 2, "name": "Deps & Tools: Security Fixes", "path": ".github/workflows/dependabot-remediation.lock.yml", "state": "active"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/1/runs":
			countsMu.Lock()
			runRequests[1]++
			countsMu.Unlock()
			_, _ = io.WriteString(w, `{
				"workflow_runs": [
					{"id": 11, "conclusion": "success", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/11", "updated_at": "2026-12-24T09:00:00Z"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/2/runs":
			countsMu.Lock()
			runRequests[2]++
			countsMu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	collector := NewCollector(
		testConfig(t, server.URL),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithNow(func() time.Time { return now }),
	)

	if err := collector.collectOnce(context.Background()); err == nil {
		t.Fatal("first collectOnce() error = nil, want failing workflow error")
	}
	metrics := gatherMetrics(t, collector)
	assertMetricAbsent(t, metrics, "github_actions_workflow_failing", map[string]string{
		"workflow_id":   "2",
		"workflow_name": "Deps & Tools: Security Fixes",
		"workflow_path": ".github/workflows/dependabot-remediation.lock.yml",
	})

	for range 4 {
		now = now.Add(time.Minute)
		if err := collector.collectOnce(context.Background()); err != nil {
			t.Fatalf("collectOnce() error = %v, want nil while the only failing workflow is backed off", err)
		}
	}
	countsMu.Lock()
	workflowAfterInitial := workflowRequests
	runRequestsAfterInitial := map[int64]int{}
	for k, v := range runRequests {
		runRequestsAfterInitial[k] = v
	}
	countsMu.Unlock()
	if workflowAfterInitial != 5 {
		t.Fatalf("workflow list requests = %d, want 5 (initial + 4 ticks, no extra pages)", workflowAfterInitial)
	}
	if runRequestsAfterInitial[2] != 1 {
		t.Fatalf("workflow 2 run requests during backoff = %d, want 1 (no retry until due)", runRequestsAfterInitial[2])
	}

	now = now.Add(2 * time.Minute)
	if err := collector.collectOnce(context.Background()); err == nil {
		t.Fatal("collectOnce() error = nil, want failing workflow retry after backoff elapses")
	}
	countsMu.Lock()
	workflowAfterBackoff := workflowRequests
	runRequestsAfterBackoff := runRequests[2]
	countsMu.Unlock()
	if workflowAfterBackoff != 6 {
		t.Fatalf("workflow list requests after backoff = %d, want 6", workflowAfterBackoff)
	}
	if runRequestsAfterBackoff != 2 {
		t.Fatalf("workflow 2 run requests = %d, want 2 (initial failure + one retry)", runRequestsAfterBackoff)
	}
	if runRequestsAfterInitial[1] != 1 {
		t.Fatalf("workflow 1 run requests = %d, want 1 (not re-polled until its own 45m due time)", runRequestsAfterInitial[1])
	}
	if runRequestsAfterBackoff := runRequests[1]; runRequestsAfterBackoff != 1 {
		t.Fatalf("workflow 1 run requests after backoff = %d, want 1 (still not due)", runRequestsAfterBackoff)
	}
}

func TestCollectOnceReportsTruncatedTotalCountAsInconclusive(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	truncated := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/actions/workflows":
			_, _ = io.WriteString(w, `{
				"workflows": [
					{"id": 1, "name": "Deps & Tools: Security Fixes", "path": ".github/workflows/dependabot-remediation.lock.yml", "state": "active"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/1/runs":
			mu.Lock()
			isTruncated := truncated
			mu.Unlock()
			if !isTruncated {
				_, _ = io.WriteString(w, `{
					"total_count": 1,
					"workflow_runs": [
						{"id": 10, "conclusion": "failure", "html_url": "https://github.com/Azure/ARO-HCP/actions/runs/10", "updated_at": "2026-12-24T09:00:00Z"}
					]
				}`)
				return
			}
			_, _ = io.WriteString(w, `{
				"total_count": 1101,
				"workflow_runs": [
					{"id": 1000, "conclusion": "skipped", "updated_at": "2026-12-24T08:00:00Z"}
				]
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	collector := NewCollector(
		testConfig(t, server.URL),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithNow(func() time.Time { return now }),
	)

	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("initial collectOnce() error = %v", err)
	}
	initialSuccess := float64(now.Unix())
	wfLabels := map[string]string{
		"workflow_id":   "1",
		"workflow_name": "Deps & Tools: Security Fixes",
		"workflow_path": ".github/workflows/dependabot-remediation.lock.yml",
	}

	mu.Lock()
	truncated = true
	mu.Unlock()
	now = now.Add(45 * time.Minute)
	if err := collector.collectOnce(context.Background()); err == nil {
		t.Fatal("truncated total_count collectOnce() error = nil, want inconclusive-scan error")
	}

	metrics := gatherMetrics(t, collector)
	assertGauge(t, metrics, "github_actions_collection_success", nil, 0)
	assertGauge(t, metrics, "github_actions_collection_last_success_timestamp_seconds", nil, initialSuccess)
	assertGauge(t, metrics, "github_actions_workflow_failing", wfLabels, 1)
	assertGauge(t, metrics, "github_actions_workflow_last_poll_timestamp_seconds", wfLabels, initialSuccess)
}

// TestCollectOnceDiscoveryBackoffSkipsRetryAndRecoversAfterDelay starts with a successful poll
// and fails discovery on the next due poll, so it also fails against a collector that retries
// discovery before honoring backoff.
func TestCollectOnceDiscoveryBackoffSkipsRetryAndRecoversAfterDelay(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var calls int32
	discoveryDown := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/Azure/ARO-HCP/actions/workflows" {
			atomic.AddInt32(&calls, 1)
			if discoveryDown {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `{"workflows": []}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	collector := NewCollector(
		testConfig(t, server.URL),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithNow(func() time.Time { return now }),
	)

	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("first collectOnce() error = %v, want successful poll", err)
	}

	now = now.Add(45 * time.Minute)
	discoveryDown = true
	if err := collector.collectOnce(context.Background()); err == nil {
		t.Fatal("due poll with discovery down error = nil, want discovery failure")
	}
	callsDuringBackoff := atomic.LoadInt32(&calls)
	for range 5 {
		if err := collector.collectOnce(context.Background()); err == nil {
			t.Fatal("collectOnce() error = nil, want discovery error while the backoff is active")
		}
	}
	if got := atomic.LoadInt32(&calls); got != callsDuringBackoff {
		t.Fatalf("requests during discovery backoff = %d, want %d (no extra list calls)", got, callsDuringBackoff)
	}

	discoveryDown = false
	now = now.Add(5 * time.Minute)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("collectOnce() error = %v, want discovery retry after backoff to succeed", err)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("requests = %d, want 3 (successful poll, failed poll with discovery down, one after backoff)", got)
	}
}

func TestCollectOnceCompleteFullPagesWithMatchingTotalCountIsNotTruncated(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var pageRequests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/actions/workflows":
			_, _ = io.WriteString(w, `{
				"workflows": [
					{"id": 1, "name": "Deps & Tools: Security Fixes", "path": ".github/workflows/dependabot-remediation.lock.yml", "state": "active"}
				]
			}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/1/runs":
			atomic.AddInt32(&pageRequests, 1)
			page := 1
			if pageRaw := r.URL.Query().Get("page"); pageRaw != "" {
				parsed, err := strconv.Atoi(pageRaw)
				if err == nil {
					page = parsed
				}
			}
			if page < 10 {
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/Azure/ARO-HCP/actions/workflows/1/runs?status=completed&per_page=100&page=%d>; rel="next"`, "http://"+r.Host, page+1))
			}
			var runs strings.Builder
			for i := 0; i < 100; i++ {
				fmt.Fprintf(&runs, `{"id": %d, "conclusion": "skipped", "updated_at": "2026-12-24T08:00:00Z"},`, page*1000+i)
			}
			_, _ = fmt.Fprintf(w, `{"total_count": 1000, "workflow_runs": [%s]}`, strings.TrimSuffix(runs.String(), ","))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	collector := NewCollector(
		testConfig(t, server.URL),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithNow(func() time.Time { return now }),
	)

	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("collectOnce() error = %v, want complete-scan success for %d skipped runs", err, 1000)
	}
	metrics := gatherMetrics(t, collector)
	assertGauge(t, metrics, "github_actions_collection_success", nil, 1)
	wfLabels := map[string]string{
		"workflow_id":   "1",
		"workflow_name": "Deps & Tools: Security Fixes",
		"workflow_path": ".github/workflows/dependabot-remediation.lock.yml",
	}
	assertGauge(t, metrics, "github_actions_workflow_unverified", wfLabels, 0)
	assertGauge(t, metrics, "github_actions_workflow_last_poll_timestamp_seconds", wfLabels, float64(now.Unix()))
	if got := atomic.LoadInt32(&pageRequests); got != 10 {
		t.Fatalf("run page requests = %d, want 10", got)
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestStartSleepsDiscoveryBackoffInsteadOfSpinning distinguishes the scheduler
// from its previous revision, which ignored the discovery backoff deadline:
// the first poll succeeds and the tracked workflow becomes due before
// discovery starts failing, so an overdue workflow would otherwise keep waking
// the timer loop. While discovery is in backoff the loop must sleep until the
// backoff deadline instead of re-pollying; the previous scheduler retried
// immediately in this scenario.
func TestStartSleepsDiscoveryBackoffInsteadOfSpinning(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advanceNow := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}

	var discoveryCalls, runsCalls int32
	var discoveryDown atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/actions/workflows":
			atomic.AddInt32(&discoveryCalls, 1)
			if discoveryDown.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `{"workflows": [
				{"id": 1, "name": "Deps & Tools: Security Fixes", "path": ".github/workflows/dependabot-remediation.lock.yml", "state": "active"}
			]}`)
		case "/repos/Azure/ARO-HCP/actions/workflows/1/runs":
			atomic.AddInt32(&runsCalls, 1)
			_, _ = io.WriteString(w, `{"total_count": 0, "workflow_runs": []}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := testConfig(t, server.URL)
	cfg.GitHubActions.Interval = "1s"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}

	var logBuf lockedBuffer
	collector := NewCollector(
		cfg,
		slog.New(slog.NewTextHandler(&logBuf, nil)),
		WithNow(nowFn),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go collector.Start(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for atomic.LoadInt32(&runsCalls) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("first poll never completed")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Make the tracked workflow due before discovery fails on the next poll, so
	// a scheduler that ignores the discovery deadline has an overdue wake-up.
	discoveryDown.Store(true)
	advanceNow(time.Second)

	for atomic.LoadInt32(&discoveryCalls) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("second poll never ran; discovery calls = %d", atomic.LoadInt32(&discoveryCalls))
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The loop must sleep until the discovery backoff deadline (five fake
	// minutes) instead of spinning on the overdue workflow.
	time.Sleep(300 * time.Millisecond)
	cancel()

	if got := atomic.LoadInt32(&discoveryCalls); got != 2 {
		t.Fatalf("discovery calls during backoff = %d, want 2 (loop must sleep until the backoff deadline, not re-poll)", got)
	}
	if got := strings.Count(logBuf.String(), "Failed to collect GitHub Actions workflows"); got != 1 {
		t.Fatalf("collection error logs during backoff = %d, want 1 (loop must sleep, not spin); log:\n%s", got, logBuf.String())
	}
}
