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
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/prowjobs"
)

const (
	invalidReasonMissingJobName        = "missing_job_name"
	invalidReasonMissingBuildID        = "missing_build_id"
	invalidReasonMissingStartTime      = "missing_start_time"
	invalidReasonMissingCompletionTime = "missing_completion_time"
	invalidReasonInvalidTimeRange      = "invalid_time_range"
)

var (
	infoMetricLabels           = []string{"job_name", "job_type", "build_id", "result"}
	durationBucketMetricLabels = []string{"job_name", "job_type", "result", "le"}
	invalidJobReasons          = []string{
		invalidReasonMissingJobName,
		invalidReasonMissingBuildID,
		invalidReasonMissingStartTime,
		invalidReasonMissingCompletionTime,
		invalidReasonInvalidTimeRange,
	}
	durationBuckets = []float64{
		300,
		600,
		900,
		1200,
		1500,
		1800,
		2400,
		3000,
		3600,
		4500,
		5400,
		6300,
		7200,
		8100,
		9000,
		9900,
		10800,
		11700,
		12600,
		13500,
		14400,
	}
)

type runMetrics struct {
	jobName string
	jobType string
	buildID string
	result  string
	url     string
	// duration is creation-to-completion (window histogram); execution is
	// pod-start-to-completion (tracked duration gauge).
	duration     float64
	execution    float64
	completionAt time.Time
}

// key identifies a run across jobs, matching the run cache's keys.
func (r runMetrics) key() string {
	return r.jobName + "/" + r.buildID
}

// maxReasonMisses is how many failed reason fetches a build gets before it is
// published with an empty reason.
const maxReasonMisses = 8

// maxReasonFetchTimeout bounds one junit fetch, so a slow fetch cannot spend
// the whole poll's classification deadline (junits are a few KB).
const maxReasonFetchTimeout = 10 * time.Second

// trackedRun is the published state of a tracked job. run is its newest
// completed run, including one older than the retention window. info is the
// run shown in last_run_info, which lags run while a failure is classified.
type trackedRun struct {
	run     runMetrics
	info    runMetrics
	hasInfo bool
	// failureReason is info's classified reason when it failed, empty when
	// no classification is available.
	failureReason       string
	consecutiveFailures int
}

type activeRun struct {
	jobName   string
	jobType   string
	startedAt time.Time
}

type failureStreak struct {
	// runs holds the most recent success followed by every failure after it,
	// carried across polls so Prow deleting runs, polls missing completed
	// runs, and runs arriving late cannot lose or corrupt the count.
	runs []runMetrics
}

func (s failureStreak) count() int {
	if len(s.runs) == 0 {
		return 0
	}
	if s.runs[0].result == "success" {
		return len(s.runs) - 1
	}
	return len(s.runs)
}

// nextFailureStreak recomputes the streak from every run seen for the job,
// merging the carried runs with the poll's, deduplicated by build ID and
// ordered by completion. Late-arriving runs are reconciled in that order.
func nextFailureStreak(prev failureStreak, runs []runMetrics) failureStreak {
	merged := make(map[string]runMetrics, len(prev.runs)+len(runs))
	for _, run := range prev.runs {
		merged[run.buildID] = run
	}
	for _, run := range runs {
		merged[run.buildID] = run
	}
	all := make([]runMetrics, 0, len(merged))
	for _, run := range merged {
		all = append(all, run)
	}
	slices.SortFunc(all, func(a, b runMetrics) int {
		if runNewer(a, b) {
			return 1
		}
		if runNewer(b, a) {
			return -1
		}
		return 0
	})
	lastSuccess := -1
	for i, run := range all {
		if run.result == "success" {
			lastSuccess = i
		}
	}
	return failureStreak{runs: append([]runMetrics(nil), all[max(0, lastSuccess):]...)}
}

// isInFlight reports whether the run's pod has started and not finished.
// Prow's startTime is job creation; pendingTime is the pod start, so a run
// waiting for a pod is queued, not wedged.
func isInFlight(job prowjobs.Job) bool {
	return !job.Status.PendingTime.IsZero() && job.Status.CompletionTime.IsZero()
}

func podStart(job prowjobs.Job) time.Time {
	if job.Status.PendingTime.IsZero() {
		return job.Status.StartTime
	}
	return job.Status.PendingTime
}

// runNewer orders runs by completion time, then build ID.
func runNewer(a, b runMetrics) bool {
	if order := a.completionAt.Compare(b.completionAt); order != 0 {
		return order > 0
	}
	return strings.Compare(a.buildID, b.buildID) > 0
}

type durationMetricKey struct {
	jobName string
	jobType string
	result  string
}

type durationMetrics struct {
	buckets []float64
}

type jobMetricKey struct {
	jobName string
	jobType string
}

type Collector struct {
	config *config.Config
	logger *slog.Logger
	client prowjobs.Client
	now    func() time.Time

	infoDesc              *prometheus.Desc
	durationBucketDesc    *prometheus.Desc
	collectionSuccessDesc *prometheus.Desc
	lastSuccessDesc       *prometheus.Desc
	cachedRunsDesc        *prometheus.Desc
	invalidJobsDesc       *prometheus.Desc
	consecutiveFailsDesc  *prometheus.Desc

	trackedLastRunDesc        *prometheus.Desc
	trackedLastCompletionDesc *prometheus.Desc
	trackedLastDurationDesc   *prometheus.Desc
	trackedStreakDesc         *prometheus.Desc
	trackedActiveStartDesc    *prometheus.Desc

	// reasons classifies tracked-job failures; nil when no results bucket is
	// configured. The caches are only touched by the collection goroutine.
	reasons      ReasonClient
	reasonCache  map[string]string
	reasonMisses map[string]int
	// pendingReasons are failed tracked runs awaiting classification before
	// they are published.
	pendingReasons []runMetrics

	mu            sync.RWMutex
	tracked       map[string]trackedRun
	trackedActive map[string]activeRun
	streaks       map[string]failureStreak
	// missingTracked are tracked jobs already reported absent from the Prow
	// response, so the warning fires once per absence rather than every poll.
	missingTracked       sets.Set[string]
	runs                 map[string]runMetrics
	collectionSuccess    float64
	lastSuccessTimestamp float64
	seenInvalidJobs      sets.Set[string]
	invalidJobCounts     map[string]float64
}

func NewCollector(cfg *config.Config, logger *slog.Logger, clients ...prowjobs.Client) *Collector {
	var client prowjobs.Client
	if len(clients) > 0 {
		client = clients[0]
	} else {
		client = prowjobs.NewHTTPClient(cfg.Prow.BaseURL, cfg.GetTimeout())
	}
	var reasons ReasonClient
	if cfg.Prow.GCSBucket != "" && len(cfg.Prow.TrackedJobs) > 0 {
		reasons = NewGCSReasonClient(cfg.Prow.GCSBucket, min(cfg.GetTimeout(), maxReasonFetchTimeout), logger)
	}

	return &Collector{
		config:         cfg,
		logger:         logger,
		client:         client,
		now:            time.Now,
		reasons:        reasons,
		reasonCache:    make(map[string]string),
		reasonMisses:   make(map[string]int),
		missingTracked: sets.New[string](),
		tracked:        make(map[string]trackedRun),
		trackedActive:  make(map[string]activeRun),
		streaks:        make(map[string]failureStreak),
		trackedLastRunDesc: prometheus.NewDesc(
			"prow_ci_tracked_job_last_run_info",
			"The most recent completed run of a tracked Prow CI job; failure_reason names the failing step and its first error line when the run failed and artifacts are available",
			[]string{"job_name", "job_type", "build_id", "result", "url", "failure_reason"},
			nil,
		),
		trackedLastCompletionDesc: prometheus.NewDesc(
			"prow_ci_tracked_job_last_completion_timestamp_seconds",
			"Unix timestamp of the most recent completed run of a tracked Prow CI job, including runs older than the retention window",
			[]string{"job_name", "job_type"},
			nil,
		),
		trackedLastDurationDesc: prometheus.NewDesc(
			"prow_ci_tracked_job_last_duration_seconds",
			"Execution time in seconds of the most recent completed run of a tracked Prow CI job, measured from the run's pendingTime (when Prow reports the pod); falls back to startTime when pendingTime is unknown",
			[]string{"job_name", "job_type"},
			nil,
		),
		trackedStreakDesc: prometheus.NewDesc(
			"prow_ci_tracked_job_consecutive_failures",
			"Consecutive failed completed runs of a tracked Prow CI job; reset by a success",
			[]string{"job_name", "job_type"},
			nil,
		),
		trackedActiveStartDesc: prometheus.NewDesc(
			"prow_ci_tracked_job_active_start_timestamp_seconds",
			"Unix pod start time of the oldest executing run of a tracked Prow CI job; runs waiting for a pod are not exported",
			[]string{"job_name", "job_type"},
			nil,
		),
		infoDesc: prometheus.NewDesc(
			"prow_ci_job_info",
			"Information about a completed Prow CI job",
			infoMetricLabels,
			nil,
		),
		durationBucketDesc: prometheus.NewDesc(
			"prow_ci_job_duration_window_runs",
			"Number of completed Prow CI jobs in the retention window with duration at or below the le boundary; use histogram_quantile() directly without rate() or increase()",
			durationBucketMetricLabels,
			nil,
		),
		collectionSuccessDesc: prometheus.NewDesc(
			"prow_ci_collection_success",
			"Whether the most recent Prow CI collection succeeded",
			nil,
			nil,
		),
		lastSuccessDesc: prometheus.NewDesc(
			"prow_ci_collection_last_success_timestamp_seconds",
			"Unix timestamp of the most recent successful Prow CI collection",
			nil,
			nil,
		),
		cachedRunsDesc: prometheus.NewDesc(
			"prow_ci_cached_runs",
			"Number of completed Prow CI runs currently exposed",
			nil,
			nil,
		),
		invalidJobsDesc: prometheus.NewDesc(
			"prow_ci_invalid_jobs_total",
			"Total number of unique malformed completed Prow CI jobs observed since exporter start",
			[]string{"reason"},
			nil,
		),
		consecutiveFailsDesc: prometheus.NewDesc(
			"prow_ci_job_consecutive_failures",
			"Number of consecutive completed Prow CI job failures or errors since the most recent success within the retention window",
			[]string{"job_name", "job_type"},
			nil,
		),
		runs:             make(map[string]runMetrics),
		seenInvalidJobs:  sets.New[string](),
		invalidJobCounts: make(map[string]float64, len(invalidJobReasons)),
	}
}

func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.infoDesc
	ch <- c.durationBucketDesc
	ch <- c.collectionSuccessDesc
	ch <- c.lastSuccessDesc
	ch <- c.cachedRunsDesc
	ch <- c.invalidJobsDesc
	ch <- c.consecutiveFailsDesc
	ch <- c.trackedLastRunDesc
	ch <- c.trackedLastCompletionDesc
	ch <- c.trackedLastDurationDesc
	ch <- c.trackedStreakDesc
	ch <- c.trackedActiveStartDesc
}

func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	runs := make([]runMetrics, 0, len(c.runs))
	for _, run := range c.runs {
		runs = append(runs, run)
	}
	collectionSuccess := c.collectionSuccess
	lastSuccessTimestamp := c.lastSuccessTimestamp
	cachedRuns := len(c.runs)
	tracked := make([]trackedRun, 0, len(c.tracked))
	for _, run := range c.tracked {
		tracked = append(tracked, run)
	}
	active := make([]activeRun, 0, len(c.trackedActive))
	for _, run := range c.trackedActive {
		active = append(active, run)
	}
	invalidJobCounts := make(map[string]float64, len(invalidJobReasons))
	for _, reason := range invalidJobReasons {
		invalidJobCounts[reason] = c.invalidJobCounts[reason]
	}
	c.mu.RUnlock()

	durations := make(map[durationMetricKey]*durationMetrics)
	runsByJob := make(map[jobMetricKey][]runMetrics)
	for _, run := range runs {
		labels := []string{run.jobName, run.jobType, run.buildID, run.result}
		ch <- prometheus.MustNewConstMetric(c.infoDesc, prometheus.GaugeValue, 1, labels...)

		key := durationMetricKey{
			jobName: run.jobName,
			jobType: run.jobType,
			result:  run.result,
		}
		metrics, found := durations[key]
		if !found {
			metrics = &durationMetrics{buckets: make([]float64, len(durationBuckets)+1)}
			durations[key] = metrics
		}
		for i, upperBound := range durationBuckets {
			if run.duration <= upperBound {
				metrics.buckets[i]++
			}
		}
		metrics.buckets[len(durationBuckets)]++

		jobKey := jobMetricKey{jobName: run.jobName, jobType: run.jobType}
		runsByJob[jobKey] = append(runsByJob[jobKey], run)
	}
	for key, metrics := range durations {
		labels := []string{key.jobName, key.jobType, key.result}
		for i, upperBound := range durationBuckets {
			bucketLabels := append(labels, strconv.FormatFloat(upperBound, 'g', -1, 64))
			ch <- prometheus.MustNewConstMetric(
				c.durationBucketDesc,
				prometheus.GaugeValue,
				metrics.buckets[i],
				bucketLabels...,
			)
		}
		ch <- prometheus.MustNewConstMetric(
			c.durationBucketDesc,
			prometheus.GaugeValue,
			metrics.buckets[len(durationBuckets)],
			append(labels, "+Inf")...,
		)
	}
	for key, jobRuns := range runsByJob {
		slices.SortFunc(jobRuns, func(a, b runMetrics) int {
			if order := b.completionAt.Compare(a.completionAt); order != 0 {
				return order
			}
			return strings.Compare(b.buildID, a.buildID)
		})
		consecutiveFailures := 0
		for _, run := range jobRuns {
			if run.result == "success" {
				break
			}
			consecutiveFailures++
		}
		ch <- prometheus.MustNewConstMetric(
			c.consecutiveFailsDesc,
			prometheus.GaugeValue,
			float64(consecutiveFailures),
			key.jobName,
			key.jobType,
		)
	}
	for _, tr := range tracked {
		run := tr.run
		if tr.hasInfo {
			info := tr.info
			ch <- prometheus.MustNewConstMetric(c.trackedLastRunDesc, prometheus.GaugeValue, 1,
				info.jobName, info.jobType, info.buildID, info.result, info.url, tr.failureReason)
		}
		ch <- prometheus.MustNewConstMetric(c.trackedLastCompletionDesc, prometheus.GaugeValue,
			float64(run.completionAt.Unix()), run.jobName, run.jobType)
		ch <- prometheus.MustNewConstMetric(c.trackedLastDurationDesc, prometheus.GaugeValue,
			run.execution, run.jobName, run.jobType)
		ch <- prometheus.MustNewConstMetric(c.trackedStreakDesc, prometheus.GaugeValue,
			float64(tr.consecutiveFailures), run.jobName, run.jobType)
	}
	for _, ar := range active {
		ch <- prometheus.MustNewConstMetric(c.trackedActiveStartDesc, prometheus.GaugeValue,
			float64(ar.startedAt.Unix()), ar.jobName, ar.jobType)
	}
	ch <- prometheus.MustNewConstMetric(c.collectionSuccessDesc, prometheus.GaugeValue, collectionSuccess)
	ch <- prometheus.MustNewConstMetric(c.lastSuccessDesc, prometheus.GaugeValue, lastSuccessTimestamp)
	ch <- prometheus.MustNewConstMetric(c.cachedRunsDesc, prometheus.GaugeValue, float64(cachedRuns))
	for _, reason := range invalidJobReasons {
		ch <- prometheus.MustNewConstMetric(
			c.invalidJobsDesc,
			prometheus.CounterValue,
			invalidJobCounts[reason],
			reason,
		)
	}
}

func (c *Collector) Start(ctx context.Context) {
	defer utilruntime.HandleCrash()

	interval := c.config.Prow.GetInterval()
	c.logger.Info(
		"Starting Prow CI collection",
		"interval", interval,
		"retention", c.config.Prow.GetRetention(),
		"repository", c.config.Prow.Repository.Org+"/"+c.config.Prow.Repository.Name,
		"excludedJobs", len(c.config.Prow.ExcludeJobs),
	)

	c.collect(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.logger.Info("Stopping Prow CI collection")
			return
		case <-ticker.C:
			c.collect(ctx)
		}
	}
}

func (c *Collector) collect(parentCtx context.Context) {
	ctx, cancel := context.WithTimeout(parentCtx, c.config.GetTimeout())
	defer cancel()

	if err := c.collectOnce(ctx); err != nil {
		c.mu.Lock()
		c.collectionSuccess = 0
		c.pruneLocked(c.now().UTC())
		c.mu.Unlock()
		c.logger.Error("Failed to collect Prow CI jobs", "error", err)
		return
	}

	// Classify outside the lock, with its own deadline.
	reasonCtx, reasonCancel := context.WithTimeout(parentCtx, c.config.GetTimeout())
	defer reasonCancel()
	c.classifyTrackedFailures(reasonCtx)
}

// classifyTrackedFailures classifies pending failed runs and publishes those
// whose reason is final.
func (c *Collector) classifyTrackedFailures(ctx context.Context) {
	c.mu.RLock()
	pending := slices.Clone(c.pendingReasons)
	c.mu.RUnlock()

	for _, run := range pending {
		c.failureReason(ctx, run)
		reason, final := c.finalReason(run)
		if !final {
			continue
		}
		c.mu.Lock()
		if published, ok := c.tracked[run.jobName]; ok && published.run.buildID == run.buildID {
			published.info, published.hasInfo, published.failureReason = run, true, reason
			c.tracked[run.jobName] = published
		}
		c.mu.Unlock()
	}
}

// finalReason reports a run's failure_reason and whether it is final: a
// success needs none, and a failure is final once classified or once its
// retries are exhausted.
func (c *Collector) finalReason(run runMetrics) (string, bool) {
	if c.reasons == nil || run.result == "success" {
		return "", true
	}
	if reason, ok := c.reasonCache[run.key()]; ok {
		return reason, true
	}
	return "", c.reasonMisses[run.key()] >= maxReasonMisses
}

// publishTrackedLocked publishes each tracked job's latest run. A failed run
// enters last_run_info once its reason is final; until then last_run_info
// keeps the previous run.
func (c *Collector) publishTrackedLocked(latest map[string]runMetrics, history map[string][]runMetrics) {
	next := make(map[string]trackedRun, len(latest))
	c.pendingReasons = c.pendingReasons[:0]
	current := sets.New[string]()
	for jobName, run := range latest {
		current.Insert(run.key())
		c.streaks[jobName] = nextFailureStreak(c.streaks[jobName], history[jobName])
		tr := trackedRun{run: run, consecutiveFailures: c.streaks[jobName].count()}
		if reason, final := c.finalReason(run); final {
			tr.info, tr.hasInfo, tr.failureReason = run, true, reason
		} else {
			if published, ok := c.tracked[jobName]; ok {
				tr.info, tr.hasInfo, tr.failureReason = published.info, published.hasInfo, published.failureReason
			}
			c.pendingReasons = append(c.pendingReasons, run)
		}
		next[jobName] = tr
	}
	c.tracked = next

	// Reasons are only needed while a build is a job's latest run.
	for key := range c.reasonCache {
		if !current.Has(key) {
			delete(c.reasonCache, key)
		}
	}
	for key := range c.reasonMisses {
		if !current.Has(key) {
			delete(c.reasonMisses, key)
		}
	}
	for _, jobName := range c.config.Prow.TrackedJobs {
		if _, ok := latest[jobName]; ok {
			c.missingTracked.Delete(jobName)
		} else if !c.missingTracked.Has(jobName) {
			c.missingTracked.Insert(jobName)
			c.logger.Warn("Tracked Prow job has no completed run in the Prow response", "jobName", jobName)
		}
	}
}

// failureReason classifies a run, memoized per build. A final answer is
// cached (including an empty one when no step failed); only fetch failures
// are retried, up to maxReasonMisses times.
func (c *Collector) failureReason(ctx context.Context, run runMetrics) string {
	if reason, ok := c.reasonCache[run.key()]; ok {
		return reason
	}
	if c.reasonMisses[run.key()] >= maxReasonMisses {
		return ""
	}
	// Deadline already spent: skip without counting a miss.
	if ctx.Err() != nil {
		return ""
	}
	reason, final := c.reasons.FailureReason(ctx, run.jobName, run.buildID)
	if !final {
		// Shutdown does not count as a miss; running out of time does.
		if errors.Is(ctx.Err(), context.Canceled) {
			return ""
		}
		c.reasonMisses[run.key()]++
		if c.reasonMisses[run.key()] == maxReasonMisses {
			c.logger.Info("Failure reason unavailable for tracked Prow job run", "jobName", run.jobName, "buildID", run.buildID, "attempts", maxReasonMisses)
		}
		return ""
	}
	c.reasonCache[run.key()] = reason
	delete(c.reasonMisses, run.key())
	return reason
}

func (c *Collector) collectOnce(ctx context.Context) error {
	jobs, err := c.client.ListJobs(ctx)
	if err != nil {
		return fmt.Errorf("list Prow jobs: %w", err)
	}

	now := c.now().UTC()
	excluded := sets.New(c.config.Prow.ExcludeJobs...)
	trackedJobs := sets.New(c.config.Prow.TrackedJobs...)
	latestTracked := make(map[string]runMetrics, len(c.config.Prow.TrackedJobs))
	trackedHistory := make(map[string][]runMetrics, len(c.config.Prow.TrackedJobs))
	latestActive := make(map[string]activeRun, len(c.config.Prow.TrackedJobs))

	matched := 0
	completed := 0
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, job := range jobs {
		if !matchesRepository(job, c.config.Prow.Repository) {
			continue
		}
		matched++

		jobName := strings.TrimSpace(job.Spec.Job)
		if excluded.Has(jobName) {
			continue
		}
		jobType := strings.TrimSpace(job.Spec.Type)
		if jobType == "" {
			jobType = "unknown"
		}
		if !prowjobs.IsTerminalState(job.Status.State) {
			if trackedJobs.Has(jobName) && isInFlight(job) {
				started := job.Status.PendingTime.UTC()
				if current, ok := latestActive[jobName]; !ok || started.Before(current.startedAt) {
					latestActive[jobName] = activeRun{
						jobName:   jobName,
						jobType:   jobType,
						startedAt: started,
					}
				}
			}
			continue
		}
		if reason := invalidCompletedJobReason(job); reason != "" {
			jobID := invalidJobID(job)
			if !c.seenInvalidJobs.Has(jobID) {
				c.seenInvalidJobs.Insert(jobID)
				c.invalidJobCounts[reason]++
				c.logger.Warn(
					"Skipping malformed completed Prow CI job",
					"reason", reason,
					"prowJob", strings.TrimSpace(job.Metadata.Name),
					"jobName", jobName,
					"buildID", strings.TrimSpace(job.Status.BuildID),
					"state", prowjobs.NormalizeState(job.Status.State),
				)
			}
			continue
		}

		result := prowjobs.NormalizeState(job.Status.State)
		buildID := strings.TrimSpace(job.Status.BuildID)
		completion := job.Status.CompletionTime.UTC()
		started := podStart(job).UTC()
		run := runMetrics{
			jobName:      jobName,
			jobType:      jobType,
			buildID:      buildID,
			result:       result,
			url:          strings.TrimSpace(job.Status.URL),
			duration:     completion.Sub(job.Status.StartTime.UTC()).Seconds(),
			execution:    completion.Sub(started).Seconds(),
			completionAt: completion,
		}
		c.runs[jobName+"/"+buildID] = run
		if trackedJobs.Has(jobName) {
			trackedHistory[jobName] = append(trackedHistory[jobName], run)
			if current, ok := latestTracked[jobName]; !ok || runNewer(run, current) {
				latestTracked[jobName] = run
			}
		}
		completed++
	}

	c.publishTrackedLocked(latestTracked, trackedHistory)
	c.trackedActive = latestActive
	c.pruneLocked(now)
	c.collectionSuccess = 1
	c.lastSuccessTimestamp = float64(now.Unix())
	c.logger.Info(
		"Collected Prow CI jobs",
		"fetched", len(jobs),
		"repositoryMatches", matched,
		"completedRuns", completed,
		"cachedRuns", len(c.runs),
	)
	return nil
}

func (c *Collector) pruneLocked(now time.Time) {
	retention := c.config.Prow.GetRetention()
	for key, run := range c.runs {
		if now.Sub(run.completionAt) >= retention {
			delete(c.runs, key)
		}
	}
}

func matchesRepository(job prowjobs.Job, repository config.ProwRepositoryConfig) bool {
	if job.Spec.Refs != nil {
		if refsMatch(*job.Spec.Refs, repository) {
			return true
		}
	}
	for _, refs := range job.Spec.ExtraRefs {
		if refsMatch(refs, repository) {
			return true
		}
	}
	return false
}

func refsMatch(refs prowjobs.Refs, repository config.ProwRepositoryConfig) bool {
	return strings.EqualFold(strings.TrimSpace(refs.Org), strings.TrimSpace(repository.Org)) &&
		strings.EqualFold(strings.TrimSpace(refs.Repo), strings.TrimSpace(repository.Name))
}

func invalidCompletedJobReason(job prowjobs.Job) string {
	switch {
	case strings.TrimSpace(job.Spec.Job) == "":
		return invalidReasonMissingJobName
	case strings.TrimSpace(job.Status.BuildID) == "":
		return invalidReasonMissingBuildID
	case job.Status.StartTime.IsZero():
		return invalidReasonMissingStartTime
	case job.Status.CompletionTime.IsZero():
		return invalidReasonMissingCompletionTime
	case job.Status.CompletionTime.Before(job.Status.StartTime):
		return invalidReasonInvalidTimeRange
	case !job.Status.PendingTime.IsZero() && job.Status.CompletionTime.Before(job.Status.PendingTime):
		return invalidReasonInvalidTimeRange
	default:
		return ""
	}
}

func invalidJobID(job prowjobs.Job) string {
	if name := strings.TrimSpace(job.Metadata.Name); name != "" {
		return name
	}

	identity := fmt.Sprintf(
		"%s\x00%s\x00%s\x00%s\x00%s\x00%s",
		job.Spec.Job,
		job.Status.BuildID,
		job.Status.State,
		job.Status.StartTime.UTC().Format(time.RFC3339Nano),
		job.Status.CompletionTime.UTC().Format(time.RFC3339Nano),
		job.Status.URL,
	)
	return fmt.Sprintf("fallback:%x", sha256.Sum256([]byte(identity)))
}
