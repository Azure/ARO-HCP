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

package prow

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/prowjobs"
)

const trackedJob = "periodic-ci-Azure-ARO-HCP-main-image-updater-image-updater-observability"

var trackedLabels = map[string]string{"job_name": trackedJob, "job_type": "periodic"}

func trackedTestConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.Prow.TrackedJobs = []string{trackedJob}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	return cfg
}

func periodicJob(name, buildID, state string, completed time.Time) prowjobs.Job {
	job := completedJob(name, buildID, state, completed)
	job.Spec.Type = "periodic"
	return job
}

func lastRunLabels(buildID, result, failureReason string) map[string]string {
	labels := withLabel(trackedLabels, "build_id", buildID)
	labels = withLabel(labels, "result", result)
	return withLabel(labels, "failure_reason", failureReason)
}

type fakeReasonClient struct {
	mu      sync.Mutex
	reasons map[string]string
	calls   map[string]int
}

// FailureReason: a map entry is a final answer (possibly ""); a missing
// entry is a failed fetch.
func (f *fakeReasonClient) FailureReason(_ context.Context, _, buildID string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = make(map[string]int)
	}
	f.calls[buildID]++
	reason, ok := f.reasons[buildID]
	return reason, ok
}

func TestTrackedJobExportsLatestRun(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	latest := periodicJob(trackedJob, "f2", "failure", now.Add(-time.Hour))
	collector := NewCollector(trackedTestConfig(t), testLogger(), &fakeClient{jobs: []prowjobs.Job{
		latest,
		periodicJob(trackedJob, "s1", "success", now.Add(-9*time.Hour)),
	}})
	collector.now = func() time.Time { return now }
	collector.collect(context.Background())

	metrics := gatherMetrics(t, collector)
	assertGauge(t, metrics, "prow_ci_tracked_job_last_run_info",
		withLabel(lastRunLabels("f2", "failure", ""), "url", latest.Status.URL), 1)
	assertGauge(t, metrics, "prow_ci_tracked_job_last_completion_timestamp_seconds", trackedLabels, float64(now.Add(-time.Hour).Unix()))
	assertGauge(t, metrics, "prow_ci_tracked_job_last_duration_seconds", trackedLabels, (30 * time.Minute).Seconds())
}

// Friday night's run, older than the retention window on Monday, is still
// exported for the tracked job while the windowed metrics drop it.
func TestTrackedJobLatestRunOutlivesRetention(t *testing.T) {
	fridayNight := time.Date(2026, 11, 27, 22, 25, 0, 0, time.UTC)
	monday := time.Date(2026, 11, 30, 7, 0, 0, 0, time.UTC)
	collector := NewCollector(trackedTestConfig(t), testLogger(), &fakeClient{jobs: []prowjobs.Job{
		periodicJob(trackedJob, "fri", "success", fridayNight),
	}})
	collector.now = func() time.Time { return monday }
	collector.collect(context.Background())

	metrics := gatherMetrics(t, collector)
	assertGauge(t, metrics, "prow_ci_tracked_job_last_completion_timestamp_seconds", trackedLabels, float64(fridayNight.Unix()))
	assertMetricAbsent(t, metrics, "prow_ci_job_info")
	assertMetricAbsent(t, metrics, "prow_ci_job_consecutive_failures")
}

func TestUntrackedJobsExportNoTrackedSeries(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	collector := NewCollector(testConfig(t), testLogger(), &fakeClient{jobs: []prowjobs.Job{
		periodicJob(trackedJob, "f1", "failure", now.Add(-time.Hour)),
	}})
	collector.now = func() time.Time { return now }
	collector.collect(context.Background())

	metrics := gatherMetrics(t, collector)
	for _, name := range []string{
		"prow_ci_tracked_job_last_run_info",
		"prow_ci_tracked_job_last_completion_timestamp_seconds",
		"prow_ci_tracked_job_last_duration_seconds",
	} {
		assertMetricAbsent(t, metrics, name)
	}
	assertGauge(t, metrics, "prow_ci_job_consecutive_failures", trackedLabels, 1)
}

func TestTrackedFailureReasonIsClassifiedAndCached(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	client := &fakeClient{jobs: []prowjobs.Job{
		periodicJob(trackedJob, "f1", "failure", now.Add(-time.Hour)),
	}}
	reasons := &fakeReasonClient{reasons: map[string]string{"f1": "Run multi-stage step update: ERROR: registry unreachable"}}
	collector := NewCollector(trackedTestConfig(t), testLogger(), client)
	collector.reasons = reasons
	collector.now = func() time.Time { return now }
	collector.collect(context.Background())
	collector.collect(context.Background())

	assertGauge(t, gatherMetrics(t, collector), "prow_ci_tracked_job_last_run_info",
		lastRunLabels("f1", "failure", "Run multi-stage step update: ERROR: registry unreachable"), 1)
	if reasons.calls["f1"] != 1 {
		t.Fatalf("reason fetches = %d, want 1 (memoized per build)", reasons.calls["f1"])
	}

	// A successful latest run is never classified.
	client.jobs = append(client.jobs, periodicJob(trackedJob, "s2", "success", now.Add(-time.Minute)))
	collector.collect(context.Background())
	assertGauge(t, gatherMetrics(t, collector), "prow_ci_tracked_job_last_run_info", lastRunLabels("s2", "success", ""), 1)
	if reasons.calls["s2"] != 0 {
		t.Fatalf("reason fetches for a successful run = %d, want 0", reasons.calls["s2"])
	}
}

func TestTrackedFailureReasonRetriesAreCapped(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	reasons := &fakeReasonClient{reasons: map[string]string{}}
	collector := NewCollector(trackedTestConfig(t), testLogger(), &fakeClient{jobs: []prowjobs.Job{
		periodicJob(trackedJob, "f1", "failure", now.Add(-time.Hour)),
	}})
	collector.reasons = reasons
	collector.now = func() time.Time { return now }
	for range maxReasonMisses + 3 {
		collector.collect(context.Background())
	}
	if reasons.calls["f1"] != maxReasonMisses {
		t.Fatalf("reason fetches = %d, want capped at %d", reasons.calls["f1"], maxReasonMisses)
	}
	assertGauge(t, gatherMetrics(t, collector), "prow_ci_tracked_job_last_run_info", lastRunLabels("f1", "failure", ""), 1)
}

type gatingReasonClient struct {
	entered chan struct{}
	release chan struct{}
}

func (g *gatingReasonClient) FailureReason(context.Context, string, string) (string, bool) {
	g.entered <- struct{}{}
	<-g.release
	return "slow", true
}

// A scrape must not block while a failure reason is being fetched.
func TestScrapeIsNotBlockedByClassification(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	gate := &gatingReasonClient{entered: make(chan struct{}, 1), release: make(chan struct{})}
	collector := NewCollector(trackedTestConfig(t), testLogger(), &fakeClient{jobs: []prowjobs.Job{
		periodicJob(trackedJob, "f1", "failure", now.Add(-time.Hour)),
	}})
	collector.reasons = gate
	collector.now = func() time.Time { return now }

	done := make(chan struct{})
	go func() {
		defer close(done)
		collector.collect(context.Background())
	}()
	<-gate.entered

	scraped := make(chan struct{})
	go func() {
		defer close(scraped)
		gatherMetrics(t, collector)
	}()
	select {
	case <-scraped:
	case <-time.After(5 * time.Second):
		t.Fatal("scrape blocked while a failure reason was being classified")
	}
	close(gate.release)
	<-done
}

// missFirstReasonClient misses the first classification of each build.
type missFirstReasonClient struct {
	mu    sync.Mutex
	calls map[string]int
}

func (m *missFirstReasonClient) FailureReason(_ context.Context, _, buildID string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.calls == nil {
		m.calls = make(map[string]int)
	}
	m.calls[buildID]++
	if m.calls[buildID] == 1 {
		return "", false
	}
	return "Run multi-stage step update: ERROR: registry unreachable", true
}

// A failed run is published once, with its final failure_reason.
func TestTrackedFailedRunIsPublishedOnceWithFinalReason(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	client := &fakeClient{jobs: []prowjobs.Job{periodicJob(trackedJob, "s0", "success", now.Add(-9*time.Hour))}}
	collector := NewCollector(trackedTestConfig(t), testLogger(), client)
	collector.reasons = &missFirstReasonClient{}
	collector.now = func() time.Time { return now }
	collector.collect(context.Background())
	assertGauge(t, gatherMetrics(t, collector), "prow_ci_tracked_job_last_run_info", lastRunLabels("s0", "success", ""), 1)

	// f1 fails and its first classification misses: last_run_info keeps s0,
	// while the timestamp already reflects f1.
	client.jobs = append(client.jobs, periodicJob(trackedJob, "f1", "failure", now.Add(-time.Hour)))
	collector.collect(context.Background())
	metrics := gatherMetrics(t, collector)
	assertGauge(t, metrics, "prow_ci_tracked_job_last_run_info", lastRunLabels("s0", "success", ""), 1)
	assertGauge(t, metrics, "prow_ci_tracked_job_last_completion_timestamp_seconds", trackedLabels, float64(now.Add(-time.Hour).Unix()))
	if got := len(metrics["prow_ci_tracked_job_last_run_info"]); got != 1 {
		t.Fatalf("last_run_info series = %d, want 1", got)
	}

	// The next poll classifies f1, which is then published with its reason.
	collector.collect(context.Background())
	metrics = gatherMetrics(t, collector)
	assertGauge(t, metrics, "prow_ci_tracked_job_last_run_info",
		lastRunLabels("f1", "failure", "Run multi-stage step update: ERROR: registry unreachable"), 1)
	if got := len(metrics["prow_ci_tracked_job_last_run_info"]); got != 1 {
		t.Fatalf("last_run_info series = %d, want 1", got)
	}
}

// Which deadline outcomes count as a miss.
func TestTrackedFailureReasonDeadlineMisses(t *testing.T) {
	run := runMetrics{jobName: trackedJob, buildID: "f1", result: "failure"}

	reasons := &fakeReasonClient{reasons: map[string]string{}}
	collector := NewCollector(trackedTestConfig(t), testLogger(), &fakeClient{})
	collector.reasons = reasons
	expired, cancel := context.WithTimeout(context.Background(), -time.Second)
	defer cancel()
	collector.failureReason(expired, run)
	if reasons.calls["f1"] != 0 || collector.reasonMisses[run.key()] != 0 {
		t.Fatalf("expired deadline: fetches = %d, misses = %d, want 0 and 0", reasons.calls["f1"], collector.reasonMisses[run.key()])
	}

	// Shutdown during the fetch: the client cancels, so the fetch always runs.
	shutdown, stop := context.WithCancel(context.Background())
	defer stop()
	canceling := &cancelingReasonClient{cancel: stop}
	collector.reasons = canceling
	collector.failureReason(shutdown, run)
	if canceling.calls != 1 {
		t.Fatalf("fetches during shutdown = %d, want 1", canceling.calls)
	}
	if got := collector.reasonMisses[run.key()]; got != 0 {
		t.Fatalf("misses after shutdown = %d, want 0", got)
	}

	collector.reasons = hangingReasonClient{}
	timeout, cancelTimeout := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelTimeout()
	collector.failureReason(timeout, run)
	if got := collector.reasonMisses[run.key()]; got != 1 {
		t.Fatalf("misses after a fetch ran out of time = %d, want 1", got)
	}
}

// cancelingReasonClient cancels the caller's context mid-fetch, as a
// shutdown would.
type cancelingReasonClient struct {
	cancel context.CancelFunc
	calls  int
}

func (c *cancelingReasonClient) FailureReason(context.Context, string, string) (string, bool) {
	c.calls++
	c.cancel()
	return "", false
}

// hangingReasonClient blocks until the context ends.
type hangingReasonClient struct{}

func (hangingReasonClient) FailureReason(ctx context.Context, _, _ string) (string, bool) {
	<-ctx.Done()
	return "", false
}

// jobReasonClient answers with the job name, so a reason shows which job it
// was fetched for.
type jobReasonClient struct{}

func (jobReasonClient) FailureReason(_ context.Context, jobName, _ string) (string, bool) {
	return jobName, true
}

// Reasons are cached per job and build: a build ID shared by two jobs does
// not reuse the other job's reason.
func TestTrackedFailureReasonIsKeyedByJobAndBuild(t *testing.T) {
	collector := NewCollector(trackedTestConfig(t), testLogger(), &fakeClient{})
	collector.reasons = jobReasonClient{}
	for _, job := range []string{"job-a", "job-b"} {
		run := runMetrics{jobName: job, buildID: "42", result: "failure"}
		if got := collector.failureReason(context.Background(), run); got != job {
			t.Fatalf("failureReason(%s/42) = %q, want %q", job, got, job)
		}
	}
}

// A junit with no failing step is final: published on the first poll, not
// after maxReasonMisses retries.
func TestTrackedFailureWithNoFailingStepIsPublishedImmediately(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	reasons := &fakeReasonClient{reasons: map[string]string{"f1": ""}}
	collector := NewCollector(trackedTestConfig(t), testLogger(), &fakeClient{jobs: []prowjobs.Job{
		periodicJob(trackedJob, "f1", "failure", now.Add(-time.Hour)),
	}})
	collector.reasons = reasons
	collector.now = func() time.Time { return now }
	collector.collect(context.Background())
	assertGauge(t, gatherMetrics(t, collector), "prow_ci_tracked_job_last_run_info", lastRunLabels("f1", "failure", ""), 1)

	collector.collect(context.Background())
	if reasons.calls["f1"] != 1 {
		t.Fatalf("reason fetches = %d, want 1 (final empty reason is cached)", reasons.calls["f1"])
	}
}

// A tracked job missing from the Prow response is warned about once per
// absence, not on every poll.
func TestMissingTrackedJobWarnsOncePerAbsence(t *testing.T) {
	var logs bytes.Buffer
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	client := &fakeClient{}
	collector := NewCollector(trackedTestConfig(t), slog.New(slog.NewTextHandler(&logs, nil)), client)
	collector.now = func() time.Time { return now }
	warnings := func() int { return strings.Count(logs.String(), "Tracked Prow job has no completed run") }

	collector.collect(context.Background())
	collector.collect(context.Background())
	if got := warnings(); got != 1 {
		t.Fatalf("warnings after two polls without the job = %d, want 1", got)
	}

	client.jobs = []prowjobs.Job{periodicJob(trackedJob, "s1", "success", now.Add(-time.Hour))}
	collector.collect(context.Background())
	client.jobs = nil
	collector.collect(context.Background())
	if got := warnings(); got != 2 {
		t.Fatalf("warnings after the job returned and went missing again = %d, want 2", got)
	}
}

// One junit fetch is bounded below the poll deadline, so a slow fetch leaves
// time for other pending runs.
func TestReasonFetchTimeoutIsCapped(t *testing.T) {
	cfg := trackedTestConfig(t)
	cfg.Prow.GCSBucket = "bucket"
	cfg.Timeout = "30s"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	client, ok := NewCollector(cfg, testLogger(), &fakeClient{}).reasons.(*GCSReasonClient)
	if !ok {
		t.Fatal("reason client is not a *GCSReasonClient")
	}
	if got := client.http.Timeout; got != maxReasonFetchTimeout {
		t.Fatalf("fetch timeout = %s, want %s", got, maxReasonFetchTimeout)
	}
}
