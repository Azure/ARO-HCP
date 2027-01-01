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

package imagebumperprs

import (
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

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
)

func testConfig(t *testing.T, baseURL string) *config.Config {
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
		ImageBumperPRs: config.ImageBumperPRsConfig{
			Enabled:    true,
			BaseURL:    baseURL,
			Interval:   "15m",
			Repository: config.ProwRepositoryConfig{Org: "Azure", Name: "ARO-HCP"},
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

func assertAbsent(t *testing.T, metrics map[string][]*dto.Metric, name string, labels map[string]string) {
	t.Helper()
	for _, m := range metrics[name] {
		if labelsMatch(m, labels) {
			t.Fatalf("metric %s%v unexpectedly present", name, labels)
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

func TestCollectOnceFiltersAndTracksAgeAcrossHeadUpdatesAndClosure(t *testing.T) {
	var mu sync.Mutex
	phase := "failing"
	createdAddons := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	createdObs := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	var authHeader string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		currentPhase := phase
		authHeader = r.Header.Get("Authorization")
		mu.Unlock()

		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/pulls":
			switch currentPhase {
			case "failing":
				_, _ = io.WriteString(w, `[
					{
						"number": 8655,
						"html_url": "https://github.com/Azure/ARO-HCP/pull/8655",
						"created_at": "2026-12-23T10:00:00Z",
						"user": {"login": "aro-hcp-robot[bot]"},
						"head": {"ref": "bot/image-updater-add-ons", "sha": "sha-addons-1"},
						"labels": [{"name": "area/infrastructure"}]
					},
					{
						"number": 8679,
						"html_url": "https://github.com/Azure/ARO-HCP/pull/8679",
						"created_at": "2026-12-22T09:00:00Z",
						"user": {"login": "aro-hcp-robot[bot]"},
						"head": {"ref": "bot/image-updater-observability", "sha": "sha-obs-1"},
						"labels": [{"name": "do-not-merge/hold"}, {"name": "lgtm"}, {"name": "approved"}]
					},
					{
						"number": 8700,
						"html_url": "https://github.com/Azure/ARO-HCP/pull/8700",
						"created_at": "2026-12-20T09:00:00Z",
						"user": {"login": "dependabot[bot]"},
						"head": {"ref": "bot/image-updater-add-ons", "sha": "sha-other-1"},
						"labels": []
					},
					{
						"number": 8701,
						"html_url": "https://github.com/Azure/ARO-HCP/pull/8701",
						"created_at": "2026-12-20T09:00:00Z",
						"user": {"login": "aro-hcp-robot[bot]"},
						"head": {"ref": "chore/unrelated-bot-pr", "sha": "sha-other-2"},
						"labels": []
					}
				]`)
			case "retested_new_head":
				_, _ = io.WriteString(w, `[
					{
						"number": 8655,
						"html_url": "https://github.com/Azure/ARO-HCP/pull/8655",
						"created_at": "2026-12-23T10:00:00Z",
						"user": {"login": "aro-hcp-robot[bot]"},
						"head": {"ref": "bot/image-updater-add-ons", "sha": "sha-addons-2"},
						"labels": []
					},
					{
						"number": 8679,
						"html_url": "https://github.com/Azure/ARO-HCP/pull/8679",
						"created_at": "2026-12-22T09:00:00Z",
						"user": {"login": "aro-hcp-robot[bot]"},
						"head": {"ref": "bot/image-updater-observability", "sha": "sha-obs-1"},
						"labels": [{"name": "do-not-merge/hold"}, {"name": "lgtm"}, {"name": "approved"}]
					}
				]`)
			case "closed":
				_, _ = io.WriteString(w, `[
					{
						"number": 8655,
						"html_url": "https://github.com/Azure/ARO-HCP/pull/8655",
						"created_at": "2026-12-23T10:00:00Z",
						"user": {"login": "aro-hcp-robot[bot]"},
						"head": {"ref": "bot/image-updater-add-ons", "sha": "sha-addons-2"},
						"labels": [{"name": "lgtm"}, {"name": "approved"}]
					}
				]`)
			}
		case "/repos/Azure/ARO-HCP/pulls/8655":
			switch currentPhase {
			case "failing":
				_, _ = io.WriteString(w, `{"number": 8655, "mergeable": true, "mergeable_state": "blocked", "head": {"sha": "sha-addons-1"}, "labels": []}`)
			case "retested_new_head":
				_, _ = io.WriteString(w, `{"number": 8655, "mergeable": true, "mergeable_state": "blocked", "head": {"sha": "sha-addons-2"}, "labels": []}`)
			case "closed":
				_, _ = io.WriteString(w, `{"number": 8655, "mergeable": true, "mergeable_state": "clean", "head": {"sha": "sha-addons-2"}, "labels": [{"name": "lgtm"}, {"name": "approved"}]}`)
			}
		case "/repos/Azure/ARO-HCP/pulls/8679":
			_, _ = io.WriteString(w, `{"number": 8679, "mergeable": true, "mergeable_state": "blocked", "head": {"sha": "sha-obs-1"}, "labels": [{"name": "do-not-merge/hold"}, {"name": "lgtm"}, {"name": "approved"}]}`)
		case "/repos/Azure/ARO-HCP/commits/sha-addons-1/status":
			_, _ = io.WriteString(w, `{"total_count": 7, "statuses": [{"id": 1, "context": "ci/pipeline-gate", "state": "failure", "created_at": "2026-12-24T10:00:00Z"}, {"id": 25, "context": "tide", "state": "pending", "created_at": "2026-12-24T10:00:00Z"}, {"id": 20, "context": "ci/prow/test-unit", "state": "success"}, {"id": 21, "context": "ci/prow/verify", "state": "success"}, {"id": 22, "context": "ci/prow/lint", "state": "success"}, {"id": 23, "context": "ci/prow/config-change-detection", "state": "success"}, {"id": 24, "context": "ci/prow/podman-mega-linter", "state": "success"}]}`)
		case "/repos/Azure/ARO-HCP/commits/sha-addons-2/status":
			if currentPhase == "retested_new_head" {
				_, _ = io.WriteString(w, `{"total_count": 7, "statuses": [{"id": 2, "context": "ci/pipeline-gate", "state": "pending", "created_at": "2026-12-24T10:00:00Z"}, {"id": 5, "context": "ci/prow/test-unit", "state": "success"}, {"id": 6, "context": "ci/prow/verify", "state": "success"}, {"id": 7, "context": "ci/prow/lint", "state": "success"}, {"id": 8, "context": "ci/prow/config-change-detection", "state": "success"}, {"id": 9, "context": "ci/prow/podman-mega-linter", "state": "success"}, {"context": "tide", "state": "pending"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"total_count": 7, "statuses": [{"id": 3, "context": "ci/pipeline-gate", "state": "success", "created_at": "2026-12-24T11:00:00Z"}, {"id": 10, "context": "ci/prow/test-unit", "state": "success"}, {"id": 11, "context": "ci/prow/verify", "state": "success"}, {"id": 12, "context": "ci/prow/lint", "state": "success"}, {"id": 13, "context": "ci/prow/config-change-detection", "state": "success"}, {"id": 14, "context": "ci/prow/podman-mega-linter", "state": "success"}, {"context": "tide", "state": "success"}]}`)
		case "/repos/Azure/ARO-HCP/commits/sha-obs-1/status":
			_, _ = io.WriteString(w, `{"total_count": 6, "statuses": [{"id": 4, "context": "ci/pipeline-gate", "state": "success", "created_at": "2026-12-24T10:00:00Z"}, {"id": 15, "context": "ci/prow/test-unit", "state": "success"}, {"id": 16, "context": "ci/prow/verify", "state": "success"}, {"id": 17, "context": "ci/prow/lint", "state": "success"}, {"id": 18, "context": "ci/prow/config-change-detection", "state": "success"}, {"id": 19, "context": "ci/prow/podman-mega-linter", "state": "success"}]}`)
		case "/repos/Azure/ARO-HCP/commits/sha-addons-1/check-runs":
			_, _ = io.WriteString(w, `{"total_count": 2, "check_runs": [{"id": 101, "name": "CodeQL Analysis / Analyze (go)", "status": "completed", "conclusion": "success", "completed_at": "2026-12-24T09:30:00Z"}, {"id": 102, "name": "CodeQL Analysis / Analyze (python)", "status": "completed", "conclusion": "success", "completed_at": "2026-12-24T09:30:00Z"}]}`)
		case "/repos/Azure/ARO-HCP/commits/sha-addons-2/check-runs":
			_, _ = io.WriteString(w, `{"total_count": 2, "check_runs": [{"id": 201, "name": "CodeQL Analysis / Analyze (go)", "status": "completed", "conclusion": "success", "started_at": "2026-12-24T10:00:00Z", "completed_at": "2026-12-24T10:30:00Z"}, {"id": 202, "name": "CodeQL Analysis / Analyze (python)", "status": "completed", "conclusion": "success", "started_at": "2026-12-24T10:30:00Z"}]}`)
		case "/repos/Azure/ARO-HCP/commits/sha-obs-1/check-runs":
			_, _ = io.WriteString(w, `{"total_count": 0, "check_runs": []}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	now := time.Date(2026, 12, 24, 9, 59, 59, 0, time.UTC)
	collector := NewCollector(
		testConfig(t, server.URL),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithToken("test-token"),
		WithNow(func() time.Time { return now }),
	)

	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("initial collectOnce() error = %v", err)
	}
	if authHeader != "Bearer test-token" {
		t.Fatalf("Authorization header = %q, want Bearer test-token", authHeader)
	}

	metrics := gatherMetrics(t, collector)
	assertGauge(t, metrics, "image_bumper_prs_collection_success", nil, 1)
	assertGauge(t, metrics, "image_bumper_prs_open_total", nil, 2)

	addonsIdentity := map[string]string{
		"pr_number": "8655",
		"bundle":    "add-ons",
		"html_url":  "https://github.com/Azure/ARO-HCP/pull/8655",
	}
	obsIdentity := map[string]string{
		"pr_number": "8679",
		"bundle":    "observability",
		"html_url":  "https://github.com/Azure/ARO-HCP/pull/8679",
	}
	assertGauge(t, metrics, "image_bumper_pr_created_timestamp_seconds", addonsIdentity, float64(createdAddons.Unix()))
	assertGauge(t, metrics, "image_bumper_pr_created_timestamp_seconds", obsIdentity, float64(createdObs.Unix()))

	// Green-but-held PR reports hold; failing PR reports failing_ci.
	assertGauge(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8655", "bundle": "add-ons", "html_url": "https://github.com/Azure/ARO-HCP/pull/8655", "blocker": "failing_ci",
	}, 1)
	assertGauge(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8679", "bundle": "observability", "html_url": "https://github.com/Azure/ARO-HCP/pull/8679", "blocker": "hold",
	}, 1)

	// Unrelated bot PRs and non-bumper branches by the same bot are excluded.
	assertAbsent(t, metrics, "image_bumper_pr_created_timestamp_seconds", map[string]string{
		"pr_number": "8700", "bundle": "add-ons", "html_url": "https://github.com/Azure/ARO-HCP/pull/8700",
	})
	assertAbsent(t, metrics, "image_bumper_pr_created_timestamp_seconds", map[string]string{
		"pr_number": "8701", "bundle": "chore/unrelated-bot-pr", "html_url": "https://github.com/Azure/ARO-HCP/pull/8701",
	})

	// Head refresh and retest cross 24h without resetting creation timestamp or identity labels.
	mu.Lock()
	phase = "retested_new_head"
	mu.Unlock()
	now = time.Date(2026, 12, 24, 10, 0, 1, 0, time.UTC)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("retest collectOnce() error = %v", err)
	}
	metrics = gatherMetrics(t, collector)
	assertGauge(t, metrics, "image_bumper_pr_created_timestamp_seconds", addonsIdentity, float64(createdAddons.Unix()))
	assertGauge(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8655", "bundle": "add-ons", "html_url": "https://github.com/Azure/ARO-HCP/pull/8655", "blocker": "pending_ci",
	}, 1)
	assertAbsent(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8655", "bundle": "add-ons", "html_url": "https://github.com/Azure/ARO-HCP/pull/8655", "blocker": "failing_ci",
	})

	// Merging or closing #8679 removes both its age series and info series.
	mu.Lock()
	phase = "closed"
	mu.Unlock()
	now = now.Add(15 * time.Minute)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("closed collectOnce() error = %v", err)
	}
	metrics = gatherMetrics(t, collector)
	assertGauge(t, metrics, "image_bumper_prs_open_total", nil, 1)
	assertAbsent(t, metrics, "image_bumper_pr_created_timestamp_seconds", obsIdentity)
	assertAbsent(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8679", "bundle": "observability", "html_url": "https://github.com/Azure/ARO-HCP/pull/8679", "blocker": "hold",
	})
	assertGauge(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8655", "bundle": "add-ons", "html_url": "https://github.com/Azure/ARO-HCP/pull/8655", "blocker": "ready",
	}, 1)
}

func TestCollectRetriesTimedOutLookupAtEndOfPoll(t *testing.T) {
	var mu sync.Mutex
	var detailHits8655, detailHits8656 int32
	var events []string
	record := func(event string) {
		mu.Lock()
		events = append(events, event)
		mu.Unlock()
	}
	highGreen := func(sha string) string {
		return `{"total_count": 6, "statuses": [{"id": 1, "context": "ci/pipeline-gate", "state": "success", "created_at": "2026-12-24T10:00:00Z"}, {"id": 2, "context": "ci/prow/test-unit", "state": "success"}, {"id": 3, "context": "ci/prow/verify", "state": "success"}, {"id": 4, "context": "ci/prow/lint", "state": "success"}, {"id": 5, "context": "ci/prow/config-change-detection", "state": "success"}, {"id": 6, "context": "ci/prow/podman-mega-linter", "state": "success"}]}`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/pulls":
			_, _ = io.WriteString(w, `[
				{"number": 8655, "html_url": "https://github.com/Azure/ARO-HCP/pull/8655", "created_at": "2026-12-23T08:00:00Z", "user": {"login": "aro-hcp-robot[bot]"}, "head": {"ref": "bot/image-updater-add-ons", "sha": "sha-1"}, "labels": []},
				{"number": 8656, "html_url": "https://github.com/Azure/ARO-HCP/pull/8656", "created_at": "2026-12-23T08:05:00Z", "user": {"login": "aro-hcp-robot[bot]"}, "head": {"ref": "bot/image-updater-control-plane", "sha": "sha-2"}, "labels": []}
			]`)
		case "/repos/Azure/ARO-HCP/pulls/8655":
			hit := atomic.AddInt32(&detailHits8655, 1)
			if hit == 1 {
				record("detail:8655:inflight")
				// Block until the collector cancels this attempt (its bounded
				// lookup share elapses). The handler then returns; the retry
				// arrives at the end of the poll.
				<-r.Context().Done()
				_, _ = io.WriteString(w, `{}`)
				return
			}
			record("detail:8655:retry")
			_, _ = io.WriteString(w, `{"number": 8655, "mergeable": true, "mergeable_state": "clean", "head": {"sha": "sha-1"}, "labels": []}`)
		case "/repos/Azure/ARO-HCP/pulls/8656":
			atomic.AddInt32(&detailHits8656, 1)
			record("detail:8656")
			_, _ = io.WriteString(w, `{"number": 8656, "mergeable": true, "mergeable_state": "clean", "head": {"sha": "sha-2"}, "labels": []}`)
		case "/repos/Azure/ARO-HCP/commits/sha-1/status":
			record("status:sha-1")
			_, _ = io.WriteString(w, highGreen("sha-1"))
		case "/repos/Azure/ARO-HCP/commits/sha-2/status":
			_, _ = io.WriteString(w, highGreen("sha-2"))
		case "/repos/Azure/ARO-HCP/commits/sha-1/check-runs":
			_, _ = io.WriteString(w, `{"total_count": 0, "check_runs": []}`)
		case "/repos/Azure/ARO-HCP/commits/sha-2/check-runs":
			_, _ = io.WriteString(w, `{"total_count": 0, "check_runs": []}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := testConfig(t, server.URL)
	cfg.Timeout = "1s"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	collector := NewCollector(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// collect is synchronous and bounded by cfg.Timeout; no external goroutines,
	// polling loops, or fixed sleeps are needed.
	collector.collect(context.Background())

	mu.Lock()
	gotEvents := append([]string(nil), events...)
	mu.Unlock()
	if len(gotEvents) == 0 || gotEvents[0] != "detail:8655:inflight" {
		t.Fatalf("first request events = %v, want detail:8655 tried first", gotEvents)
	}
	idx8656 := -1
	idxRetry := -1
	for i, event := range gotEvents {
		switch event {
		case "detail:8656":
			if idx8656 == -1 {
				idx8656 = i
			}
		case "detail:8655:retry":
			if idxRetry == -1 {
				idxRetry = i
			}
		}
	}
	if idx8656 == -1 {
		t.Fatalf("PR 8656 was never handled; events = %v", gotEvents)
	}
	if idxRetry == -1 {
		t.Fatalf("PR 8655 was never retried; events = %v", gotEvents)
	}
	if idx8656 >= idxRetry {
		t.Fatalf("events = %v, want PR 8656 handled before the retry of PR 8655", gotEvents)
	}
	if got := atomic.LoadInt32(&detailHits8655); got != 2 {
		t.Fatalf("detail lookups for PR 8655 = %d, want exactly 2 (timed out, then retried)", got)
	}
	if got := atomic.LoadInt32(&detailHits8656); got != 1 {
		t.Fatalf("detail lookups for PR 8656 = %d, want 1", got)
	}
	assertGauge(t, gatherMetrics(t, collector), "image_bumper_pr_info", map[string]string{
		"pr_number": "8655", "bundle": "add-ons", "html_url": "https://github.com/Azure/ARO-HCP/pull/8655", "blocker": "ready",
	}, 1)
}

func TestClassifyMergeabilityReturnsUnknownUntilGitHubDecides(t *testing.T) {
	testCases := []struct {
		name string
		pr   pullRequest
		want mergeabilityState
	}{
		{
			name: "mergeable null with no state is unknown",
			pr:   pullRequest{Head: pullHead{SHA: "sha-1"}},
			want: mergeabilityUnknown,
		},
		{
			name: "mergeable null with unknown state is unknown",
			pr:   pullRequest{Head: pullHead{SHA: "sha-1"}, MergeableState: "unknown"},
			want: mergeabilityUnknown,
		},
		{
			name: "mergeable flag true is ready",
			pr:   pullRequest{Head: pullHead{SHA: "sha-1"}, Mergeable: boolPtr(true)},
			want: mergeabilityReady,
		},
		{
			name: "mergeable flag false is conflict",
			pr:   pullRequest{Head: pullHead{SHA: "sha-1"}, Mergeable: boolPtr(false)},
			want: mergeabilityConflict,
		},
		{
			name: "mergeable state dirty is conflict",
			pr:   pullRequest{Head: pullHead{SHA: "sha-1"}, MergeableState: "dirty", Mergeable: boolPtr(true)},
			want: mergeabilityConflict,
		},
		{
			name: "mergeable state clean with null mergeable is unknown",
			pr:   pullRequest{Head: pullHead{SHA: "sha-1"}, MergeableState: "clean"},
			want: mergeabilityUnknown,
		},
		{
			name: "mergeable flag true with clean state is ready",
			pr:   pullRequest{Head: pullHead{SHA: "sha-1"}, MergeableState: "clean", Mergeable: boolPtr(true)},
			want: mergeabilityReady,
		},
		{
			name: "mergeable state behind with null mergeable is unknown",
			pr:   pullRequest{Head: pullHead{SHA: "sha-1"}, MergeableState: "behind"},
			want: mergeabilityUnknown,
		},
	}
	for _, tc := range testCases {
		dr := classifyMergeability(tc.pr)
		if dr != tc.want {
			t.Fatalf("classifyMergeability() = %v, want %v", dr, tc.want)
		}
	}
}

func boolPtr(v bool) *bool { return &v }

func TestCollectOnceReportsUnknownMergeabilityDespiteGreenCI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/pulls":
			_, _ = io.WriteString(w, `[
				{"number": 8655, "html_url": "https://github.com/Azure/ARO-HCP/pull/8655", "created_at": "2026-12-23T08:00:00Z", "user": {"login": "aro-hcp-robot[bot]"}, "head": {"ref": "bot/image-updater-add-ons", "sha": "sha-1"}, "labels": []}
			]`)
		case "/repos/Azure/ARO-HCP/pulls/8655":
			_, _ = io.WriteString(w, `{"number": 8655, "mergeable": null, "mergeable_state": "unknown", "head": {"sha": "sha-1"}, "labels": []}`)
		case "/repos/Azure/ARO-HCP/commits/sha-1/status":
			_, _ = io.WriteString(w, `{"total_count": 6, "statuses": [{"id": 1, "context": "ci/pipeline-gate", "state": "success", "created_at": "2026-12-24T10:00:00Z"}, {"id": 2, "context": "ci/prow/test-unit", "state": "success"}, {"id": 3, "context": "ci/prow/verify", "state": "success"}, {"id": 4, "context": "ci/prow/lint", "state": "success"}, {"id": 5, "context": "ci/prow/config-change-detection", "state": "success"}, {"id": 6, "context": "ci/prow/podman-mega-linter", "state": "success"}]}`)
		case "/repos/Azure/ARO-HCP/commits/sha-1/check-runs":
			_, _ = io.WriteString(w, `{"total_count": 0, "check_runs": []}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("collectOnce() error = %v", err)
	}
	assertGauge(t, gatherMetrics(t, collector), "image_bumper_pr_info", map[string]string{
		"pr_number": "8655", "bundle": "add-ons", "html_url": "https://github.com/Azure/ARO-HCP/pull/8655", "blocker": "unknown",
	}, 1)
}

func TestCollectOnceRetainsStateOnInventoryErrorsAndDegradesOnDetailErrors(t *testing.T) {
	var mu sync.Mutex
	var ciHits8656 atomic.Int32
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	mode := "conflict"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		currentMode := mode
		mu.Unlock()

		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/pulls":
			switch currentMode {
			case "rate_limited":
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"message":"API rate limit exceeded"}`)
				return
			case "status_error":
				_, _ = io.WriteString(w, `[
					{"number": 8655, "html_url": "https://github.com/Azure/ARO-HCP/pull/8655", "created_at": "2026-12-23T08:00:00Z", "user": {"login": "aro-hcp-robot[bot]"}, "head": {"ref": "bot/image-updater-add-ons", "sha": "sha-1"}, "labels": []},
					{"number": 8656, "html_url": "https://github.com/Azure/ARO-HCP/pull/8656", "created_at": "2026-12-23T08:00:00Z", "user": {"login": "aro-hcp-robot[bot]"}, "head": {"ref": "bot/image-updater-control-plane", "sha": "sha-2"}, "labels": []}
				]`)
				return
			case "check_runs_error":
				_, _ = io.WriteString(w, `[
					{"number": 8655, "html_url": "https://github.com/Azure/ARO-HCP/pull/8655", "created_at": "2026-12-23T08:00:00Z", "user": {"login": "aro-hcp-robot[bot]"}, "head": {"ref": "bot/image-updater-add-ons", "sha": "sha-1"}, "labels": []},
					{"number": 8656, "html_url": "https://github.com/Azure/ARO-HCP/pull/8656", "created_at": "2026-12-23T08:00:00Z", "user": {"login": "aro-hcp-robot[bot]"}, "head": {"ref": "bot/image-updater-control-plane", "sha": "sha-2"}, "labels": []}
				]`)
				return
			case "confirmed_hold":
				_, _ = io.WriteString(w, `[
					{"number": 8656, "html_url": "https://github.com/Azure/ARO-HCP/pull/8656", "created_at": "2026-12-23T08:00:00Z", "user": {"login": "aro-hcp-robot[bot]"}, "head": {"ref": "bot/image-updater-control-plane", "sha": "sha-2"}, "labels": [{"name": "do-not-merge/hold"}]}
				]`)
				return
			case "list_hold_cleared_by_detail":
				_, _ = io.WriteString(w, `[
					{"number": 8656, "html_url": "https://github.com/Azure/ARO-HCP/pull/8656", "created_at": "2026-12-23T08:00:00Z", "user": {"login": "aro-hcp-robot[bot]"}, "head": {"ref": "bot/image-updater-control-plane", "sha": "sha-2"}, "labels": [{"name": "do-not-merge/hold"}]}
				]`)
				return
			case "list_hold_detail_fails_detail_502":
				_, _ = io.WriteString(w, `[
					{"number": 8656, "html_url": "https://github.com/Azure/ARO-HCP/pull/8656", "created_at": "2026-12-23T08:00:00Z", "user": {"login": "aro-hcp-robot[bot]"}, "head": {"ref": "bot/image-updater-control-plane", "sha": "sha-2"}, "labels": [{"name": "do-not-merge/hold"}]}
				]`)
				return
			}
			if r.Header.Get("If-None-Match") == `"pulls-etag"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"pulls-etag"`)
			_, _ = io.WriteString(w, `[
				{
					"number": 8655,
					"html_url": "https://github.com/Azure/ARO-HCP/pull/8655",
					"created_at": "2026-12-23T08:00:00Z",
					"user": {"login": "aro-hcp-robot[bot]"},
					"head": {"ref": "bot/image-updater-add-ons", "sha": "sha-1"},
					"labels": []
				}
			]`)
		case "/repos/Azure/ARO-HCP/pulls/8655":
			if r.Header.Get("If-None-Match") == `"pr-etag"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"pr-etag"`)
			_, _ = io.WriteString(w, `{"number": 8655, "mergeable": false, "mergeable_state": "dirty", "head": {"sha": "sha-1"}, "labels": []}`)
		case "/repos/Azure/ARO-HCP/pulls/8656":
			switch currentMode {
			case "confirmed_hold":
				_, _ = io.WriteString(w, `{"number": 8656, "mergeable": true, "mergeable_state": "blocked", "head": {"sha": "sha-2"}, "labels": [{"name": "do-not-merge/hold"}]}`)
				return
			case "list_hold_detail_fails_detail_502":
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = io.WriteString(w, `{"number": 8656, "mergeable": true, "mergeable_state": "blocked", "head": {"sha": "sha-2"}, "labels": []}`)
		case "/repos/Azure/ARO-HCP/commits/sha-1/status":
			_, _ = io.WriteString(w, `{"total_count": 0, "statuses": []}`)
		case "/repos/Azure/ARO-HCP/commits/sha-1/check-runs":
			_, _ = io.WriteString(w, `{"total_count": 0, "check_runs": []}`)
		case "/repos/Azure/ARO-HCP/commits/sha-2/check-runs":
			ciHits8656.Add(1)
			if currentMode == "check_runs_error" {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = io.WriteString(w, `{"total_count": 0, "check_runs": []}`)
		case "/repos/Azure/ARO-HCP/commits/sha-2/status":
			ciHits8656.Add(1)
			if currentMode == "status_error" {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = io.WriteString(w, `{"total_count": 6, "statuses": [{"id": 60, "context": "ci/pipeline-gate", "state": "success", "created_at": "2026-12-24T10:00:00Z"}, {"id": 61, "context": "ci/prow/test-unit", "state": "success"}, {"id": 62, "context": "ci/prow/verify", "state": "success"}, {"id": 63, "context": "ci/prow/lint", "state": "success"}, {"id": 64, "context": "ci/prow/config-change-detection", "state": "success"}, {"id": 65, "context": "ci/prow/podman-mega-linter", "state": "success"}]}`)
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

	// Poll 1 populates conflict state and ETags.
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("poll 1 error = %v", err)
	}
	// Poll 2 gets 304 Not Modified on pulls and PR detail.
	now = now.Add(15 * time.Minute)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("poll 2 error = %v", err)
	}
	metrics := gatherMetrics(t, collector)
	assertCounter(t, metrics, "image_bumper_prs_api_requests_total", map[string]string{"result": "not_modified"}, 2)
	assertGauge(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8655", "bundle": "add-ons", "html_url": "https://github.com/Azure/ARO-HCP/pull/8655", "blocker": "conflict",
	}, 1)

	// Poll 3 fails inventory with rate limit; prior open PR state is retained and collection_success drops to 0.
	mu.Lock()
	mode = "rate_limited"
	mu.Unlock()
	lastGood := now
	now = now.Add(15 * time.Minute)
	if err := collector.collectOnce(context.Background()); err == nil {
		t.Fatal("expected rate-limit error, got nil")
	}
	metrics = gatherMetrics(t, collector)
	assertGauge(t, metrics, "image_bumper_prs_collection_success", nil, 0)
	assertGauge(t, metrics, "image_bumper_prs_collection_last_success_timestamp_seconds", nil, float64(lastGood.Unix()))
	assertGauge(t, metrics, "image_bumper_prs_open_total", nil, 1)
	assertCounter(t, metrics, "image_bumper_prs_api_requests_total", map[string]string{"result": "rate_limited"}, 1)

	// Poll 4 fails one PR's status lookup while the full list and the detail lookup succeed; the failed PR has no hold, so the lookup degrades it to unknown and the failure is counted.
	mu.Lock()
	mode = "status_error"
	mu.Unlock()
	now = now.Add(15 * time.Minute)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("poll 4 error = %v", err)
	}
	metrics = gatherMetrics(t, collector)
	assertGauge(t, metrics, "image_bumper_prs_collection_success", nil, 1)
	assertGauge(t, metrics, "image_bumper_prs_collection_last_success_timestamp_seconds", nil, float64(now.Unix()))
	assertGauge(t, metrics, "image_bumper_prs_open_total", nil, 2)
	assertGauge(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8655", "bundle": "add-ons", "html_url": "https://github.com/Azure/ARO-HCP/pull/8655", "blocker": "conflict",
	}, 1)
	assertGauge(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8656", "bundle": "control-plane", "html_url": "https://github.com/Azure/ARO-HCP/pull/8656", "blocker": "unknown",
	}, 1)
	assertCounter(t, metrics, "image_bumper_prs_detail_failures_total", map[string]string{"kind": "status"}, 1)

	// Poll 5 fails the check-run lookup for the same PR; the PR has no hold, so the lookup degrades it to unknown and the failure is counted with kind=check_run.
	mu.Lock()
	mode = "check_runs_error"
	mu.Unlock()
	now = now.Add(15 * time.Minute)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("poll 5 error = %v", err)
	}
	metrics = gatherMetrics(t, collector)
	assertGauge(t, metrics, "image_bumper_prs_collection_success", nil, 1)
	assertCounter(t, metrics, "image_bumper_prs_detail_failures_total", map[string]string{"kind": "check_run"}, 1)
	assertGauge(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8656", "bundle": "control-plane", "html_url": "https://github.com/Azure/ARO-HCP/pull/8656", "blocker": "unknown",
	}, 1)

	// Poll 6 has a hold confirmed by the detail response; the CI lookups are skipped and the PR reports hold.
	ciHits8656.Store(0)
	mu.Lock()
	mode = "confirmed_hold"
	mu.Unlock()
	now = now.Add(15 * time.Minute)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("poll 6 error = %v", err)
	}
	if got := ciHits8656.Load(); got != 0 {
		t.Fatalf("confirmed hold performed %d CI lookup(s), want 0", got)
	}
	metrics = gatherMetrics(t, collector)
	assertGauge(t, metrics, "image_bumper_prs_collection_success", nil, 1)
	assertGauge(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8656", "bundle": "control-plane", "html_url": "https://github.com/Azure/ARO-HCP/pull/8656", "blocker": "hold",
	}, 1)

	// Poll 7 shows a hold on the list response that the detail response does not carry; the detail verdict is authoritative, so CI runs and the PR is not held.
	mu.Lock()
	mode = "list_hold_cleared_by_detail"
	mu.Unlock()
	now = now.Add(15 * time.Minute)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("poll 7 error = %v", err)
	}
	metrics = gatherMetrics(t, collector)
	assertGauge(t, metrics, "image_bumper_prs_collection_success", nil, 1)
	assertAbsent(t, metrics, "image_bumper_prs_detail_failures_total", map[string]string{"kind": "detail"})
	assertGauge(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8656", "bundle": "control-plane", "html_url": "https://github.com/Azure/ARO-HCP/pull/8656", "blocker": "ready",
	}, 1)

	// Poll 8 has the list showing a hold and the detail lookup failing; the list is the fallback and the blocker stays hold.
	mu.Lock()
	mode = "list_hold_detail_fails_detail_502"
	mu.Unlock()
	now = now.Add(15 * time.Minute)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("poll 8 error = %v", err)
	}
	metrics = gatherMetrics(t, collector)
	assertGauge(t, metrics, "image_bumper_prs_collection_success", nil, 1)
	assertCounter(t, metrics, "image_bumper_prs_detail_failures_total", map[string]string{"kind": "detail"}, 1)
	assertGauge(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "8656", "bundle": "control-plane", "html_url": "https://github.com/Azure/ARO-HCP/pull/8656", "blocker": "hold",
	}, 1)
}

func TestClassifyPRReadiness(t *testing.T) {
	testCases := []struct {
		name     string
		statuses []commitStatusEntry
		checks   []checkRun
		want     string
	}{
		{
			name: "tide failure alone is ignored",
			statuses: []commitStatusEntry{
				{Context: "tide", State: "error"},
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			want: "ready",
		},
		{
			name: "failing pipeline gate fails even when another context succeeds",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "failure"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			want: "failing_ci",
		},

		{
			name: "missing pipeline gate is failing",
			statuses: []commitStatusEntry{
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			want: "failing_ci",
		},
		{
			name: "gate and always-run presubmits green is ready",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			want: "ready",
		},
		{
			name: "always-run failure is failing",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "FAILURE"},
			},
			want: "failing_ci",
		},
		{
			name: "missing always-run context is failing",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
			},
			want: "failing_ci",
		},
		{
			name: "conditional non-optional presubmit failure is failing",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
				{Context: "ci/prow/e2e-parallel", State: "FAILURE"},
			},
			want: "failing_ci",
		},
		{
			name: "pending conditional non-optional presubmit is pending",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
				{Context: "ci/prow/e2e-parallel", State: "PENDING"},
			},
			want: "pending_ci",
		},
		{
			name: "pipeline gate check run failure is failing",
			statuses: []commitStatusEntry{
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{{Name: "ci/pipeline-gate", Status: "completed", Conclusion: "failure"}},
			want:   "failing_ci",
		},
		{
			name: "pipeline gate check run success without a status is ready",
			statuses: []commitStatusEntry{
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{{Name: "ci/pipeline-gate", Status: "completed", Conclusion: "success"}},
			want:   "ready",
		},
		{
			name: "optional check run failure is skipped by skip-unknown-contexts",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{{Name: "ci/prow/alert-gate", Status: "completed", Conclusion: "failure"}},
			want:   "ready",
		},
		{
			name: "required check run with neutral conclusion counts as success",
			statuses: []commitStatusEntry{
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{{Name: "ci/pipeline-gate", Status: "completed", Conclusion: "neutral"}},
			want:   "ready",
		},
		{
			name: "always-run test-unit failure is failing",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "FAILURE"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			want: "failing_ci",
		},
		{
			name:     "always-run obligations absent is failing",
			statuses: []commitStatusEntry{{Context: "ci/pipeline-gate", State: "SUCCESS"}},
			want:     "failing_ci",
		},
		{
			name: "unknown job failure is skipped by skip-unknown-contexts",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
				{Context: "untracked/custom-check", State: "FAILURE"},
			},
			want: "ready",
		},
		{
			name: "required-if-present context failure from status is failing",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
				{Context: "mega-linter", State: "FAILURE"},
			},
			want: "failing_ci",
		},
		{
			name: "required-if-present context failure from check run is failing",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{{Name: "CodeQL Analysis / Analyze (python)", Status: "completed", Conclusion: "failure"}},
			want:   "failing_ci",
		},
		{
			name: "retest success wins over earlier failure for the same status context",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "FAILURE", CreatedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)},
				{Context: "ci/pipeline-gate", State: "SUCCESS", CreatedAt: time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			want: "ready",
		},
		{
			name: "pending entry wins over failure for the same status context",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "FAILURE", CreatedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)},
				{Context: "ci/pipeline-gate", State: "PENDING", CreatedAt: time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			want: "pending_ci",
		},
		{
			name: "failed check survives a pending commit status for the same context",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "PENDING"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{{Name: "ci/pipeline-gate", Status: "completed", Conclusion: "failure"}},
			want:   "failing_ci",
		},
		{
			name: "success check survives a pending commit status for the same context",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "PENDING"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{{Name: "ci/pipeline-gate", Status: "completed", Conclusion: "success"}},
			want:   "pending_ci",
		},
		{
			name: "check run success wins over an earlier failure with the same name",
			statuses: []commitStatusEntry{
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{
				{Name: "ci/pipeline-gate", Status: "completed", Conclusion: "failure"},
				{Name: "ci/pipeline-gate", Status: "completed", Conclusion: "success"},
			},
			want: "ready",
		},
		{
			name: "pending check wins over an earlier failure with the same name",
			statuses: []commitStatusEntry{
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{
				{Name: "ci/pipeline-gate", Status: "completed", Conclusion: "failure"},
				{Name: "ci/pipeline-gate", Status: "in_progress"},
			},
			want: "pending_ci",
		},
		{
			name: "check run failure survives pending commit status for another context",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "pending"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
				{Context: "ci/prow/api-validation", State: "PENDING"},
			},
			checks: []checkRun{{Name: "ci/prow/api-validation", Status: "completed", Conclusion: "failure"}},
			want:   "failing_ci",
		},
		{
			name: "conditional presubmit absent and gate pending is pending",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "pending"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			want: "pending_ci",
		},
		{
			name: "required-if-present context success in both paths is ready",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
				{Context: "mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{{Name: "mega-linter", Status: "completed", Conclusion: "success"}},
			want:   "ready",
		},
		{
			name: "required-if-present context pending in one path is pending",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
				{Context: "mega-linter", State: "PENDING"},
			},
			checks: []checkRun{{Name: "mega-linter", Status: "completed", Conclusion: "success"}},
			want:   "pending_ci",
		},
		{
			name: "failed run and failure status for the same context both report failing",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
				{Context: "mega-linter", State: "SUCCESS"},
				{Context: "mega-linter", State: "FAILURE", CreatedAt: time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)},
			},
			checks: []checkRun{{Name: "mega-linter", Status: "completed", Conclusion: "failure"}},
			want:   "failing_ci",
		},
		{
			name: "CodeQL analysis success satisfies required-if-present",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{
				{Name: "CodeQL Analysis / Analyze (go)", Status: "completed", Conclusion: "success"},
				{Name: "CodeQL Analysis / Analyze (python)", Status: "completed", Conclusion: "success"},
			},
			want: "ready",
		},
		{
			name: "CodeQL go check run failure blocks via required-if-present",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{
				{Name: "CodeQL Analysis / Analyze (go)", Status: "completed", Conclusion: "failure"},
				{Name: "CodeQL Analysis / Analyze (python)", Status: "completed", Conclusion: "success"},
			},
			want: "failing_ci",
		},
		{
			name: "CodeQL go commit status failure blocks via required-if-present",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
				{Context: "CodeQL Analysis / Analyze (go)", State: "FAILURE"},
			},
			want: "failing_ci",
		},
		{
			name: "CodeQL python commit status failure blocks via required-if-present",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
				{Context: "CodeQL Analysis / Analyze (python)", State: "FAILURE"},
			},
			want: "failing_ci",
		},
		{
			name: "CodeQL workflow job names not in Tide required-if-present list are skipped",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
			},
			checks: []checkRun{
				{Name: "Analyze (go shard 0)", Status: "completed", Conclusion: "failure"},
				{Name: "Analyze (python)", Status: "completed", Conclusion: "failure"},
			},
			want: "ready",
		},
		{
			name: "case-differing required-if-present check is not matched (exact matching)",
			statuses: []commitStatusEntry{
				{Context: "ci/pipeline-gate", State: "SUCCESS"},
				{Context: "ci/prow/test-unit", State: "SUCCESS"},
				{Context: "ci/prow/verify", State: "SUCCESS"},
				{Context: "ci/prow/lint", State: "SUCCESS"},
				{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
				{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
				{Context: "Lint", State: "FAILURE"},
				{Context: "ci/prow/E2E-Parallel", State: "FAILURE"},
			},
			checks: []checkRun{
				{Name: "codeql analysis / analyze (go)", Status: "completed", Conclusion: "failure"},
				{Name: "CODEQL ANALYSIS / ANALYZE (PYTHON)", Status: "completed", Conclusion: "failure"},
				{Name: "Mega-Linter", Status: "completed", Conclusion: "failure"},
			},
			want: "ready",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyPRReadiness(tc.statuses, tc.checks)
			if got != tc.want {
				t.Fatalf("classifyPRReadiness() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsTideOptionalContext(t *testing.T) {
	testCases := []struct {
		context string
		want    bool
	}{
		{context: "ci/prow/alert-gate", want: true},
		{context: "ci/prow/grafana-preview", want: true},
		{context: "two-human-approvals", want: true},
		{context: "multi-pr-12345", want: true},
		{context: "ci/prow/multi-pr-verify", want: true},
		{context: "ci/pipeline-gate", want: false},
		{context: "ci/prow/lint", want: false},
		{context: "mega-linter", want: false},
		{context: "multi-pr", want: false},
		{context: "untracked/custom-check", want: false},
	}

	for _, tc := range testCases {
		t.Run(tc.context, func(t *testing.T) {
			if got := isTideOptionalContext(tc.context); got != tc.want {
				t.Fatalf("isTideOptionalContext(%q) = %v, want %v", tc.context, got, tc.want)
			}
		})
	}
}

func TestCollectOnceFailsWhenPullListExceedsMaxPages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		nextURL := "http://" + r.Host + "/repos/Azure/ARO-HCP/pulls?state=open&per_page=100&page=" + nextPage(page)
		w.Header().Set("Link", "<"+nextURL+">; rel=\"next\"")
		_, _ = io.WriteString(w, `[]`)
	}))
	defer server.Close()

	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := collector.collectOnce(context.Background()); err == nil {
		t.Fatal("expected max-pages error, got nil")
	}
	assertGauge(t, gatherMetrics(t, collector), "image_bumper_prs_collection_success", nil, 0)
}

func nextPage(current string) string {
	n, err := strconv.Atoi(current)
	if err != nil {
		return "1"
	}
	return strconv.Itoa(n + 1)
}

func TestFetchCheckRunsRequestsLatestRunsOnly(t *testing.T) {
	var mu sync.Mutex
	var requested string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requested = r.URL.RawQuery
		mu.Unlock()
		_, _ = io.WriteString(w, `{"total_count": 1, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "completed", "conclusion": "success", "completed_at": "2026-12-24T10:00:00Z"}]}`)
	}))
	defer server.Close()

	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := collector.fetchCheckRuns(context.Background(), "sha-1", sets.New[string]()); err != nil {
		t.Fatalf("fetchCheckRuns() error = %v", err)
	}
	mu.Lock()
	got := requested
	mu.Unlock()
	if !strings.Contains(got, "filter=latest") {
		t.Fatalf("check-runs query = %q, want filter=latest so superseded runs cannot flip the verdict", got)
	}
}

func TestFetchCheckRunsFailsWhenCheckRunsExceedMaxPages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		nextURL := "http://" + r.Host + "/repos/Azure/ARO-HCP/commits/sha-1/check-runs?per_page=100&filter=latest&page=" + nextPage(page)
		w.Header().Set("Link", "<"+nextURL+">; rel=\"next\"")
		_, _ = io.WriteString(w, `{"check_runs": [], "total_count": 0}`)
	}))
	defer server.Close()

	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := collector.fetchCheckRuns(context.Background(), "sha-1", sets.New[string]()); err == nil {
		t.Fatal("expected max-pages error, got nil")
	}
}

func TestFetchCommitStatusesFailsWhenDistinctContextsBelowTotalCount(t *testing.T) {
	testCases := []struct {
		name string
		body string
	}{
		{
			name: "fewer contexts than total_count",
			body: `{"total_count": 2, "statuses": [{"id": 1, "context": "ci/pipeline-gate", "state": "success", "created_at": "2026-12-24T10:00:00Z"}]}`,
		},
		{
			name: "empty statuses with positive total_count",
			body: `{"statuses": [], "total_count": 1}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()

			collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
			if _, err := collector.fetchCommitStatuses(context.Background(), "sha-1", sets.New[string]()); err == nil {
				t.Fatalf("%s: expected incomplete statuses error, got nil", tc.name)
			}
		})
	}
}

func TestCollectOnceTimestampsInventoryBeforeDetailLookups(t *testing.T) {
	createdAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	observedAt := createdAt.Add(23*time.Hour + 59*time.Minute + 30*time.Second)
	afterDetails := createdAt.Add(24*time.Hour + 1*time.Minute)

	var currentNow atomic.Pointer[time.Time]
	currentNow.Store(&observedAt)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Azure/ARO-HCP/pulls":
			_, _ = io.WriteString(w, fmt.Sprintf(`[{
				"number": 9101,
				"html_url": "https://github.com/Azure/ARO-HCP/pull/9101",
				"created_at": %q,
				"user": {"login": "aro-hcp-robot[bot]"},
				"head": {"ref": "bot/image-updater-add-ons", "sha": "sha-9101"},
				"labels": []
			}]`, createdAt.Format(time.RFC3339)))
		case "/repos/Azure/ARO-HCP/pulls/9101":
			// Simulate a detail lookup finishing after the PR's 24h boundary.
			currentNow.Store(&afterDetails)
			_, _ = io.WriteString(w, `{"number": 9101, "mergeable": true, "mergeable_state": "clean", "head": {"sha": "sha-9101"}, "labels": []}`)
		case "/repos/Azure/ARO-HCP/commits/sha-9101/status":
			_, _ = io.WriteString(w, `{"total_count": 6, "statuses": [{"id": 1, "context": "ci/pipeline-gate", "state": "success"}, {"id": 2, "context": "ci/prow/test-unit", "state": "success"}, {"id": 3, "context": "ci/prow/verify", "state": "success"}, {"id": 4, "context": "ci/prow/lint", "state": "success"}, {"id": 5, "context": "ci/prow/config-change-detection", "state": "success"}, {"id": 6, "context": "ci/prow/podman-mega-linter", "state": "success"}]}`)
		case "/repos/Azure/ARO-HCP/commits/sha-9101/check-runs":
			_, _ = io.WriteString(w, `{"total_count": 0, "check_runs": []}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	collector := NewCollector(
		testConfig(t, server.URL),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithNow(func() time.Time { return *currentNow.Load() }),
	)
	if err := collector.collectOnce(context.Background()); err != nil {
		t.Fatalf("collectOnce() error = %v", err)
	}

	metrics := gatherMetrics(t, collector)
	assertGauge(t, metrics, "image_bumper_prs_collection_last_success_timestamp_seconds", nil, float64(observedAt.Unix()))
	prLabels := map[string]string{
		"pr_number": "9101",
		"bundle":    "add-ons",
		"html_url":  "https://github.com/Azure/ARO-HCP/pull/9101",
	}
	assertGauge(t, metrics, "image_bumper_pr_created_timestamp_seconds", prLabels, float64(createdAt.Unix()))
	assertGauge(t, metrics, "image_bumper_pr_info", map[string]string{
		"pr_number": "9101",
		"bundle":    "add-ons",
		"html_url":  "https://github.com/Azure/ARO-HCP/pull/9101",
		"blocker":   blockerReady,
	}, 1)
}

func TestFetchCommitStatusesFailsWhenDistinctIDsRepeatSameContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Set("Link", "<"+"http://"+r.Host+"/repos/Azure/ARO-HCP/commits/sha-1/status?per_page=100&page=2"+`>; rel="next"`)
			_, _ = io.WriteString(w, `{"total_count": 2, "statuses": [{"id": 1, "context": "ci/pipeline-gate", "state": "success", "created_at": "2026-12-24T10:00:00Z"}]}`)
		default:
			_, _ = io.WriteString(w, `{"total_count": 2, "statuses": [{"id": 2, "context": "ci/pipeline-gate", "state": "pending", "created_at": "2026-12-24T10:05:00Z"}]}`)
		}
	}))
	defer server.Close()

	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := collector.fetchCommitStatuses(context.Background(), "sha-1", sets.New[string]())
	if err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("fetchCommitStatuses() error = %v, want incomplete error when 2 distinct IDs share 1 context for total_count=2", err)
	}
}

func TestFetchCommitStatusesAcceptsRetestBetweenPages(t *testing.T) {
	// GitHub can report the same context more than once across a pagination
	// window when a retest posts between page reads. Distinct contexts are the
	// coverage measure, not entry IDs.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Set("Link", "<"+"http://"+r.Host+"/repos/Azure/ARO-HCP/commits/sha-1/status?per_page=100&page=2"+`>; rel="next"`)
			_, _ = io.WriteString(w, `{"total_count": 2, "statuses": [{"id": 1, "context": "ci/pipeline-gate", "state": "success", "created_at": "2026-12-24T10:00:00Z"}]}`)
		default:
			_, _ = io.WriteString(w, `{"total_count": 2, "statuses": [{"id": 1, "context": "ci/pipeline-gate", "state": "success", "created_at": "2026-12-24T10:00:00Z"}, {"id": 2, "context": "ci/prow/test-unit", "state": "success", "created_at": "2026-12-24T10:05:00Z"}, {"id": 3, "context": "ci/pipeline-gate", "state": "pending", "created_at": "2026-12-24T10:05:00Z"}]}`)
		}
	}))
	defer server.Close()

	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	got, err := collector.fetchCommitStatuses(context.Background(), "sha-1", sets.New[string]())
	if err != nil {
		t.Fatalf("fetchCommitStatuses() error = %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("fetchCommitStatuses() returned %d entries, want 3", len(got))
	}
}

func TestFetchCheckRunsFailsWhenRunCountBelowTotalCount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"check_runs": [{"id": 1, "name": "a", "status": "completed", "conclusion": "success", "completed_at": "2026-12-24T09:30:00Z"}], "total_count": 2}`)
	}))
	defer server.Close()

	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := collector.fetchCheckRuns(context.Background(), "sha-1", sets.New[string]()); err == nil {
		t.Fatal("expected incomplete check-runs error, got nil")
	}
}

func TestFetchCheckRunsFailsWhenRepeatedIDAcrossPagesBelowTotalCount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Set("Link", "<"+"http://"+r.Host+"/repos/Azure/ARO-HCP/commits/sha-1/check-runs?per_page=100&filter=latest&page=2"+`>; rel="next"`)
			_, _ = io.WriteString(w, `{"total_count": 2, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "completed", "conclusion": "success"}]}`)
		default:
			_, _ = io.WriteString(w, `{"total_count": 2, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "completed", "conclusion": "success"}]}`)
		}
	}))
	defer server.Close()

	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := collector.fetchCheckRuns(context.Background(), "sha-1", sets.New[string]())
	if err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("fetchCheckRuns() error = %v, want incomplete error when repeated ID leaves distinct count below total_count=2", err)
	}
}

func TestFetchCheckRunsRejectsMixedSnapshotAboveTotalCount(t *testing.T) {
	// A rerun can replace a check-run ID between pages while keeping total_count
	// unchanged. Seeing more distinct IDs than total_count indicates a mixed
	// snapshot and must fail instead of retaining both the obsolete success and
	// its failing replacement.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Set("Link", "<"+"http://"+r.Host+"/repos/Azure/ARO-HCP/commits/sha-1/check-runs?per_page=100&filter=latest&page=2"+`>; rel="next"`)
			_, _ = io.WriteString(w, `{"total_count": 2, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "completed", "conclusion": "success"}]}`)
		default:
			_, _ = io.WriteString(w, `{"total_count": 2, "check_runs": [{"id": 2, "name": "ci/prow/images", "status": "completed", "conclusion": "success"}, {"id": 3, "name": "ci/pipeline-gate", "status": "completed", "conclusion": "failure"}]}`)
		}
	}))
	defer server.Close()

	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := collector.fetchCheckRuns(context.Background(), "sha-1", sets.New[string]())
	if err == nil || !strings.Contains(err.Error(), "inconsistent") {
		t.Fatalf("fetchCheckRuns() error = %v, want inconsistent error when distinct IDs exceed total_count=2", err)
	}
}

func TestFetchCheckRunsAcceptsDistinctIDsSharingSameName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Set("Link", "<"+"http://"+r.Host+"/repos/Azure/ARO-HCP/commits/sha-1/check-runs?per_page=100&filter=latest&page=2"+`>; rel="next"`)
			_, _ = io.WriteString(w, `{"total_count": 2, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "completed", "conclusion": "success"}]}`)
		default:
			_, _ = io.WriteString(w, `{"total_count": 2, "check_runs": [{"id": 2, "name": "ci/pipeline-gate", "status": "completed", "conclusion": "failure"}]}`)
		}
	}))
	defer server.Close()

	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	got, err := collector.fetchCheckRuns(context.Background(), "sha-1", sets.New[string]())
	if err != nil {
		t.Fatalf("fetchCheckRuns() error = %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("fetchCheckRuns() returned %d runs, want 2", len(got))
	}
}

func TestFetchCheckRunsReconcilesOverlappingPaginationSnapshots(t *testing.T) {
	alwaysRunGreen := []commitStatusEntry{
		{Context: "ci/prow/test-unit", State: "SUCCESS"},
		{Context: "ci/prow/verify", State: "SUCCESS"},
		{Context: "ci/prow/lint", State: "SUCCESS"},
		{Context: "ci/prow/config-change-detection", State: "SUCCESS"},
		{Context: "ci/prow/podman-mega-linter", State: "SUCCESS"},
	}

	testCases := []struct {
		name        string
		page1       string
		page2       string
		wantBlocker string
	}{
		{
			name:        "pending on page 1 replaced by completed success on page 2",
			page1:       `{"total_count": 2, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "in_progress"}]}`,
			page2:       `{"total_count": 2, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "completed", "conclusion": "success", "completed_at": "2026-12-24T10:05:00Z"}, {"id": 2, "name": "ci/prow/images", "status": "completed", "conclusion": "success", "completed_at": "2026-12-24T10:04:00Z"}]}`,
			wantBlocker: "ready",
		},
		{
			name:        "pending on page 1 replaced by completed failure on page 2",
			page1:       `{"total_count": 2, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "in_progress"}]}`,
			page2:       `{"total_count": 2, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "completed", "conclusion": "failure", "completed_at": "2026-12-24T10:05:00Z"}, {"id": 2, "name": "ci/prow/images", "status": "completed", "conclusion": "success", "completed_at": "2026-12-24T10:04:00Z"}]}`,
			wantBlocker: "failing_ci",
		},
		{
			name:        "completed failure on page 1 preserved over stale pending on page 2",
			page1:       `{"total_count": 2, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "completed", "conclusion": "failure", "completed_at": "2026-12-24T10:05:00Z"}]}`,
			page2:       `{"total_count": 2, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "in_progress"}, {"id": 2, "name": "ci/prow/images", "status": "completed", "conclusion": "success", "completed_at": "2026-12-24T10:04:00Z"}]}`,
			wantBlocker: "failing_ci",
		},
		{
			name:        "completed success on page 1 preserved over stale queued on page 2",
			page1:       `{"total_count": 2, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "completed", "conclusion": "success", "completed_at": "2026-12-24T10:05:00Z"}]}`,
			page2:       `{"total_count": 2, "check_runs": [{"id": 1, "name": "ci/pipeline-gate", "status": "queued"}, {"id": 2, "name": "ci/prow/images", "status": "completed", "conclusion": "success", "completed_at": "2026-12-24T10:04:00Z"}]}`,
			wantBlocker: "ready",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("page") {
				case "":
					w.Header().Set("Link", "<"+"http://"+r.Host+"/repos/Azure/ARO-HCP/commits/sha-1/check-runs?per_page=100&filter=latest&page=2"+`>; rel="next"`)
					_, _ = io.WriteString(w, tc.page1)
				default:
					_, _ = io.WriteString(w, tc.page2)
				}
			}))
			defer server.Close()

			collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
			runs, err := collector.fetchCheckRuns(context.Background(), "sha-1", sets.New[string]())
			if err != nil {
				t.Fatalf("fetchCheckRuns() error = %v", err)
			}
			if len(runs) != 2 {
				t.Fatalf("fetchCheckRuns() returned %d runs, want 2", len(runs))
			}
			if got := classifyPRReadiness(alwaysRunGreen, runs); got != tc.wantBlocker {
				t.Fatalf("classifyPRReadiness() = %q, want %q", got, tc.wantBlocker)
			}
		})
	}
}

func TestFetchCommitStatusesFailsWhenStatusesExceedMaxPages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		nextURL := "http://" + r.Host + "/repos/Azure/ARO-HCP/commits/sha-1/status?per_page=100&page=" + nextPage(page)
		w.Header().Set("Link", "<"+nextURL+">; rel=\"next\"")
		_, _ = io.WriteString(w, `{"statuses": [], "total_count": 0}`)
	}))
	defer server.Close()

	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := collector.fetchCommitStatuses(context.Background(), "sha-1", sets.New[string]()); err == nil {
		t.Fatal("expected max-pages error, got nil")
	}
}

func TestListMatchedPullRequestsRevalidatesFullPageWithoutNextLink(t *testing.T) {
	// A full page of 100 PRs with no rel="next" link may still be followed by
	// another page on a later poll. Revalidation must not send If-None-Match
	// for that page; otherwise the collector would 304 over the new PR and
	// drop it from the inventory.
	var mu sync.Mutex
	hits := 0
	pageOne := make([]string, 0, 100)
	for i := 0; i < 100; i++ {
		pageOne = append(pageOne, fmt.Sprintf(`{"number": %d, "html_url": "https://github.com/Azure/ARO-HCP/pull/%d", "created_at": "2026-12-24T10:00:00Z", "user": {"login": "aro-hcp-robot[bot]"}, "head": {"ref": "bot/image-updater-bundle-%d", "sha": "sha-%d"}, "labels": []}`, 8000+i, 8000+i, i, i))
	}
	pageOneBody := "[" + strings.Join(pageOne, ",") + "]"

	var nextLink string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		currentHits := hits
		mu.Unlock()
		if r.URL.Query().Get("page") == "2" {
			if etag := r.Header.Get("If-None-Match"); etag != "" {
				http.Error(w, "page 2 request must not carry If-None-Match", http.StatusBadRequest)
				return
			}
			w.Header().Set("ETag", `"pulls-page2"`)
			_, _ = io.WriteString(w, `[{"number": 8657, "html_url": "https://github.com/Azure/ARO-HCP/pull/8657", "created_at": "2026-12-24T12:00:00Z", "user": {"login": "aro-hcp-robot[bot]"}, "head": {"ref": "bot/image-updater-sidecar", "sha": "sha-3"}, "labels": []}]`)
			return
		}
		if currentHits > 1 {
			// Second poll revalidates the full page unconditionally, and the
			// response now exposes page 2.
			if etag := r.Header.Get("If-None-Match"); etag != "" {
				http.Error(w, "full non-terminal page must be revalidated without If-None-Match", http.StatusBadRequest)
				return
			}
			w.Header().Set("ETag", `"pulls-page1-v2"`)
			w.Header().Set("Link", "<"+nextLink+">; rel=\"next\"")
			_, _ = io.WriteString(w, pageOneBody)
			return
		}
		w.Header().Set("ETag", `"pulls-page1"`)
		_, _ = io.WriteString(w, pageOneBody)
	}))
	defer server.Close()
	nextLink = server.URL + "/repos/Azure/ARO-HCP/pulls?state=open&per_page=100&page=2"

	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	first, err := collector.listMatchedPullRequests(context.Background(), sets.New[string]())
	if err != nil {
		t.Fatalf("poll 1 error = %v", err)
	}
	if len(first) != 100 {
		t.Fatalf("poll 1 matched %d PRs, want 100", len(first))
	}
	second, err := collector.listMatchedPullRequests(context.Background(), sets.New[string]())
	if err != nil {
		t.Fatalf("poll 2 error = %v", err)
	}
	found := sets.New[int]()
	for _, pr := range second {
		found.Insert(pr.Number)
	}
	if !found.Has(8657) {
		t.Fatalf("poll 2 matched PRs without 8657; got %d PRs, set has 8657=%v", len(second), found.Has(8657))
	}
}

func TestFetchCachedHonorsUpdatedLinkOn304NotModified(t *testing.T) {
	var mu sync.Mutex
	updatedLink := false
	newLink := "http://placeholder/new-page-2"
	oldLink := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		updated := updatedLink
		mu.Unlock()
		if updated {
			w.Header().Set("Link", "<"+newLink+">; rel=\"next\"")
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	defer server.Close()
	newLink = server.URL + "/new-page-2"
	oldLink = "<" + server.URL + "/old-page-2>; rel=\"next\""

	targetURL := server.URL + "/page-1"
	collector := NewCollector(testConfig(t, server.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	collector.etagCache[targetURL] = cachedResponse{etag: `"etag-1"`, linkHeader: oldLink, body: []byte(`[]`), terminal: true}

	mu.Lock()
	updatedLink = true
	mu.Unlock()
	body, linkHeader, err := collector.fetchCached(context.Background(), targetURL, sets.New[string]())
	if err != nil {
		t.Fatalf("fetchCached() error = %v", err)
	}
	if string(body) != "[]" {
		t.Fatalf("body = %q, want cached []", body)
	}
	wantLink := "<" + newLink + ">; rel=\"next\""
	if linkHeader != wantLink {
		t.Fatalf("linkHeader = %q, want updated 304 link %q", linkHeader, wantLink)
	}
	if cached := collector.etagCache[targetURL].linkHeader; cached != wantLink {
		t.Fatalf("cached linkHeader = %q, want %q", cached, wantLink)
	}

	// A 304 without a Link header retains the cached link.
	collector.etagCache[targetURL] = cachedResponse{etag: `"etag-1"`, linkHeader: oldLink, body: []byte(`[]`), terminal: true}
	mu.Lock()
	updatedLink = false
	mu.Unlock()
	_, linkHeader, err = collector.fetchCached(context.Background(), targetURL, sets.New[string]())
	if err != nil {
		t.Fatalf("fetchCached() error = %v", err)
	}
	if linkHeader != oldLink {
		t.Fatalf("linkHeader = %q, want cached %q", linkHeader, oldLink)
	}
}
