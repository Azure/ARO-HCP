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

// Package cirunrefs records which pull request commits each presubmit and batch
// CI run tested, in the ciRunRefs table. It owns that table's whole lifecycle:
// discovery of runs without refs, the prowjob.json read, submission, and the
// visibility check that decides whether a run still needs work. Its discovery,
// worker and visibility loop mirrors pkg/cipatterns.
package cirunrefs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/util/workqueue"

	"github.com/Azure/azure-kusto-go/azkustodata/kql"

	"github.com/Azure/ARO-HCP/internal/utils"
	"github.com/Azure/ARO-HCP/tooling/hcpctl/pkg/snapshot"
	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/submissioncache"
)

const (
	ControllerName = "ci-run-refs"
	// DefaultGCSBaseURL serves the public Prow artifact bucket.
	DefaultGCSBaseURL = "https://storage.googleapis.com"

	// Refs statuses. A run with present refs has one row per tested pull. The
	// other statuses write one marker row so the run is not discovered again:
	// none means the artifact legitimately names no pull; unavailable means the
	// artifact is gone or unreadable, so the commit is unknown.
	statusPresent     = "present"
	statusNone        = "none"
	statusUnavailable = "unavailable"

	familyPresubmit = "presubmit"
	familyBatch     = "batch"

	maxArtifactBytes = 8 << 20

	// headPageSize bounds each newest-build poll; discoveryPageSize bounds each
	// step of the history sweep.
	headPageSize      = 64
	discoveryPageSize = 128
	// sweepRest is the pause after a sweep reaches the oldest retained build.
	sweepRest = 12 * time.Hour
	// missingArtifactGrace is how long after a run finished an absent
	// prowjob.json is retried before the run is recorded as unavailable. An
	// outcome can become visible before Prow has uploaded the artifact.
	missingArtifactGrace = 30 * time.Minute
	// defaultOperationTimeout bounds a Kusto operation when the config sets no timeout.
	defaultOperationTimeout = 2 * time.Minute
)

// refsColumns is the contract with ciRunRefs.kql.
var refsColumns = map[string]string{
	"buildId": "string", "refsStatus": "string", "org": "string", "repo": "string",
	"prNumber": "long", "sha": "string", "observedAt": "datetime",
}

// refRow is one row of ciRunRefs.
type refRow struct {
	BuildID    string    `json:"buildId"`
	RefsStatus string    `json:"refsStatus"`
	Org        string    `json:"org"`
	Repo       string    `json:"repo"`
	PRNumber   int64     `json:"prNumber"`
	SHA        string    `json:"sha"`
	ObservedAt time.Time `json:"observedAt"`
}

// Controller reconciles run refs for presubmit and batch runs found in ciJobOutcomes.
type Controller struct {
	config          *config.Config
	logger          *slog.Logger
	client          *http.Client
	gcsBase         string
	queue           workqueue.TypedRateLimitingInterface[string]
	batches         *submissioncache.Cache[string, struct{}]
	now             func() time.Time
	retryDelay      time.Duration
	maxRetryDelay   time.Duration
	initializeDelay time.Duration
	sweepPoll       time.Duration

	// Seams for tests; initializeKusto wires them to live clients.
	initialize     func(context.Context) error
	closeClients   func()
	readBuildIDs   func(ctx context.Context, before string, limit int) ([]string, error)
	readRunOutcome func(ctx context.Context, build string) (outcome runOutcome, found bool, err error)
	refsVisible    func(ctx context.Context, build string) (bool, error)
	submit         func(context.Context, *bytes.Buffer) error

	// sweepBefore, sweepBuilds and sweepRestUntil are owned by the sweep loop.
	sweepBefore    string
	sweepBuilds    int
	sweepRestUntil time.Time

	pendingMu       sync.Mutex
	pendingAttempts map[string]int

	scans     *prometheus.CounterVec
	failures  *prometheus.CounterVec
	accepted  prometheus.Counter
	visible   prometheus.Counter
	cacheHits prometheus.Counter
	recorded  *prometheus.CounterVec
}

type runOutcome struct {
	ProwURL    string
	Family     string
	FinishedAt time.Time
}

func NewController(cfg *config.Config, logger *slog.Logger) *Controller {
	settings := cfg.CIRunRefs
	c := &Controller{
		config: cfg, logger: logger.With(utils.LogValues{}.AddControllerName(ControllerName)...), gcsBase: DefaultGCSBaseURL,
		client: &http.Client{Timeout: defaultOperationTimeout},
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.NewTypedItemExponentialFailureRateLimiter[string](time.Second, 5*time.Minute),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: ControllerName}),
		now: time.Now, retryDelay: 5 * time.Second, maxRetryDelay: 2 * time.Minute,
		initializeDelay: 5 * time.Second, sweepPoll: 5 * time.Second,
		pendingAttempts: map[string]int{},
		scans:           prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ci_run_refs_scans_total", Help: "Completed discovery steps: newest-build polls (head) and history sweep pages (sweep)."}, []string{"kind"}),
		failures:        prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ci_run_refs_failures_total", Help: "Retryable failures by bounded operation."}, []string{"operation"}),
		accepted:        prometheus.NewCounter(prometheus.CounterOpts{Name: "ci_run_refs_accepted_batches_total", Help: "Queued refs batches accepted, not proof of visibility."}),
		visible:         prometheus.NewCounter(prometheus.CounterOpts{Name: "ci_run_refs_visible_reconciles_total", Help: "Reconciles where the run's refs were already query-visible."}),
		cacheHits:       prometheus.NewCounter(prometheus.CounterOpts{Name: "ci_run_refs_submission_cache_hits_total", Help: "Reconciles where the run's refs were recently submitted and are awaiting visibility."}),
		recorded:        prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ci_run_refs_recorded_total", Help: "Runs submitted by refs status."}, []string{"status"}),
	}
	// Read the clock when used, so that replacing c.now (as tests do) is followed.
	c.batches = submissioncache.New[string, struct{}](settings.GetCacheSize(), settings.GetCacheTTL(), func() time.Time { return c.now() })
	c.initialize = c.initializeKusto
	return c
}

// RegisterMetrics returns registration errors to the binary instead of panicking.
func (c *Controller) RegisterMetrics(registerer prometheus.Registerer) error {
	for _, collector := range []prometheus.Collector{c.scans, c.failures, c.accepted, c.visible, c.cacheHits, c.recorded} {
		if err := registerer.Register(collector); err != nil {
			return fmt.Errorf("register run refs metrics: %w", err)
		}
	}
	return nil
}

// Start blocks until all workers and pollers have joined, then closes the clients.
func (c *Controller) Start(ctx context.Context) {
	ctx = utils.ContextWithLogger(utils.ContextWithControllerName(ctx, ControllerName), logr.FromSlogHandler(c.logger.Handler()))
	defer utilruntime.HandleCrashWithContext(ctx)
	defer c.queue.ShutDown()
	for ctx.Err() == nil {
		err := recoverError(ctx, func() error { return c.initialize(ctx) })
		if err == nil {
			break
		}
		c.failures.WithLabelValues("initialize").Inc()
		c.logger.Error("Kusto initialization failed; retrying", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(c.initializeDelay):
		}
	}
	if c.closeClients != nil {
		defer c.closeClients()
	}
	if ctx.Err() != nil {
		return
	}
	settings := c.config.CIRunRefs
	c.logger.Info("Reconciliation started", "table", settings.Refs.Table, "workers", settings.GetWorkers(), "interval", settings.GetInterval())
	var workers sync.WaitGroup
	for range settings.GetWorkers() {
		workers.Add(1)
		go func() {
			defer utilruntime.HandleCrashWithContext(ctx)
			defer workers.Done()
			for c.processNext(ctx) {
			}
		}()
	}
	workers.Add(2)
	go func() {
		defer utilruntime.HandleCrashWithContext(ctx)
		defer workers.Done()
		ticker := time.NewTicker(settings.GetInterval())
		defer ticker.Stop()
		for {
			if err := recoverError(ctx, func() error { return c.scanHead(ctx) }); err != nil && ctx.Err() == nil {
				c.failures.WithLabelValues("scan").Inc()
				c.logger.Error("Newest-build scan failed; retrying next poll", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	go func() {
		defer utilruntime.HandleCrashWithContext(ctx)
		defer workers.Done()
		ticker := time.NewTicker(c.sweepPoll)
		defer ticker.Stop()
		for {
			if err := recoverError(ctx, func() error { return c.sweepStep(ctx) }); err != nil && ctx.Err() == nil {
				c.failures.WithLabelValues("sweep").Inc()
				c.logger.Error("History sweep step failed; retrying", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	<-ctx.Done()
	c.queue.ShutDown()
	workers.Wait()
}

func recoverError(ctx context.Context, fn func() error) (err error) {
	defer utilruntime.HandleCrashWithContext(ctx, func(_ context.Context, value any) { err = fmt.Errorf("controller panic: %v", value) })
	return fn()
}

func (c *Controller) processNext(ctx context.Context) bool {
	build, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(build)
	if ctx.Err() != nil {
		c.queue.Forget(build)
		return false
	}
	var delay time.Duration
	err := recoverError(ctx, func() (err error) { delay, err = c.reconcile(ctx, build); return err })
	if ctx.Err() != nil {
		c.queue.Forget(build)
		return false
	}
	if err != nil {
		c.failures.WithLabelValues("reconcile").Inc()
		c.logger.Error("Reconcile failed; retrying", "buildId", build, "error", err)
		c.trackUnfinished(build)
		c.queue.AddRateLimited(build)
		return true
	}
	c.queue.Forget(build)
	if delay > 0 {
		c.queue.AddAfter(build, c.pendingDelay(build, delay))
	} else {
		c.forgetPending(build)
	}
	return true
}

// scanHead enqueues the newest builds without refs. It always starts from the
// newest build, so a recent run never waits for the history sweep to reach it.
func (c *Controller) scanHead(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	builds, err := c.readBuildIDs(ctx, "", headPageSize)
	if err != nil {
		return fmt.Errorf("read newest builds without refs: %w", err)
	}
	if err := c.enqueueBuilds(ctx, builds); err != nil {
		return err
	}
	c.scans.WithLabelValues("head").Inc()
	c.logger.Info("Newest-build scan", "builds", len(builds), "queueLength", c.queue.Len())
	return nil
}

// sweepStep enqueues one page of the newest-to-oldest walk through retained
// history. It advances only while fewer than one page of builds is outstanding
// (queued, or submitted and awaiting refs visibility), so a cold start proceeds
// at worker speed and slow ingestion cannot pile pending visibility polls up
// across history. It rests for sweepRest after reaching the oldest build. Failed
// or cancelled steps leave the cursor unchanged.
func (c *Controller) sweepStep(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.now().Before(c.sweepRestUntil) || c.outstandingBuilds() >= discoveryPageSize {
		return nil
	}
	builds, err := c.readBuildIDs(ctx, c.sweepBefore, discoveryPageSize)
	if err != nil {
		return fmt.Errorf("read retained builds without refs: %w", err)
	}
	if err := c.enqueueBuilds(ctx, builds); err != nil {
		return err
	}
	c.sweepBuilds += len(builds)
	sweepBuilds := c.sweepBuilds
	if len(builds) == discoveryPageSize {
		c.sweepBefore = builds[len(builds)-1]
	} else {
		c.logger.Info("History sweep complete", "builds", c.sweepBuilds, "rest", sweepRest)
		c.sweepBefore, c.sweepBuilds, c.sweepRestUntil = "", 0, c.now().Add(sweepRest)
	}
	c.scans.WithLabelValues("sweep").Inc()
	c.logger.Info("History sweep page", "builds", len(builds), "sweepBuilds", sweepBuilds, "queueLength", c.queue.Len())
	return nil
}

func (c *Controller) enqueueBuilds(ctx context.Context, builds []string) error {
	for _, build := range builds {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.queue.Add(build)
	}
	return ctx.Err()
}

// pendingDelay doubles a build's wait for refs visibility from base up to
// maxRetryDelay. Queued ingestion takes minutes, so a fixed short delay would make
// every pending build re-read its evidence every few seconds.
func (c *Controller) pendingDelay(build string, base time.Duration) time.Duration {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	delay := base
	for range c.pendingAttempts[build] {
		if delay >= c.maxRetryDelay {
			break
		}
		delay *= 2
	}
	c.pendingAttempts[build]++
	return min(delay, max(c.maxRetryDelay, base))
}

// trackUnfinished keeps a build that failed before reconciliation completed counted as
// outstanding while its retry is delayed, without affecting its visibility backoff.
func (c *Controller) trackUnfinished(build string) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if _, tracked := c.pendingAttempts[build]; !tracked {
		c.pendingAttempts[build] = 0
	}
}

// outstandingBuilds counts builds that still need worker time: ready in the queue,
// submitted and waiting for their refs to become visible, or failed and waiting to
// be retried. A build that is both ready and tracked is counted twice, which only
// makes the sweep gate more conservative.
func (c *Controller) outstandingBuilds() int {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	return c.queue.Len() + len(c.pendingAttempts)
}

func (c *Controller) pendingPolls(build string) int {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	return c.pendingAttempts[build]
}

func (c *Controller) forgetPending(build string) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	delete(c.pendingAttempts, build)
}

// reconcile settles one build. It never treats acceptance as visibility.
func (c *Controller) reconcile(ctx context.Context, build string) (time.Duration, error) {
	visible, err := c.refsVisible(ctx, build)
	if err != nil {
		return 0, fmt.Errorf("read visible refs: %w", err)
	}
	if visible {
		c.visible.Inc()
		c.logger.Debug("Run refs visible", "buildId", build, "visibilityPolls", c.pendingPolls(build))
		return 0, nil
	}
	if _, submitted := c.batches.Get(build); submitted {
		c.cacheHits.Inc()
		c.logger.Debug("Awaiting visibility of submitted refs", "buildId", build)
		return c.retryDelay, nil
	}
	outcome, found, err := c.readRunOutcome(ctx, build)
	if err != nil {
		return 0, fmt.Errorf("read run outcome: %w", err)
	}
	if !found || (outcome.Family != familyPresubmit && outcome.Family != familyBatch) {
		return 0, nil
	}
	status, pulls, err := c.fetchPulls(ctx, outcome.ProwURL)
	if errors.Is(err, errArtifactAbsent) {
		// A marker is terminal: discovery excludes the build once it is visible.
		// An artifact that is absent now may still be uploaded, so a recently
		// finished run is retried and only an old one is recorded as unavailable.
		if c.now().Sub(outcome.FinishedAt) < missingArtifactGrace {
			c.logger.Debug("Prow job artifact absent for a recently finished run; retrying", "buildId", build, "finishedAt", outcome.FinishedAt)
			return c.retryDelay, nil
		}
		c.logger.Warn("Prow job artifact absent; recording unknown refs", "buildId", build, "error", err)
		status, pulls, err = statusUnavailable, nil, nil
	}
	if err != nil {
		return 0, err
	}
	observedAt := c.now().UTC()
	var rows []refRow
	if status == statusPresent {
		for _, pull := range pulls {
			rows = append(rows, refRow{BuildID: build, RefsStatus: status, Org: pull.Org, Repo: pull.Repo, PRNumber: pull.Number, SHA: pull.SHA, ObservedAt: observedAt})
		}
	} else {
		rows = []refRow{{BuildID: build, RefsStatus: status, ObservedAt: observedAt}}
	}
	// One run's rows travel in one payload so they become visible together.
	payload := &bytes.Buffer{}
	encoder := json.NewEncoder(payload)
	for _, row := range rows {
		if err := encoder.Encode(row); err != nil {
			return 0, fmt.Errorf("encode run refs: %w", err)
		}
	}
	if err := c.submit(ctx, payload); err != nil {
		return 0, fmt.Errorf("submit run refs: %w", err)
	}
	c.accepted.Inc()
	c.recorded.WithLabelValues(status).Inc()
	c.batches.Put(build, struct{}{})
	c.logger.Debug("Submitted run refs", "buildId", build, "status", status, "rows", len(rows))
	return c.retryDelay, nil
}

type pull struct {
	Org, Repo, SHA string
	Number         int64
}

var (
	errArtifactUnusable = errors.New("artifact unavailable")
	// errArtifactAbsent marks an artifact the bucket does not serve (yet); it is
	// also an errArtifactUnusable.
	errArtifactAbsent = fmt.Errorf("%w: not found", errArtifactUnusable)
)

// fetchPulls reads spec.refs.pulls of the run's prowjob.json. A malformed
// artifact is permanent and yields statusUnavailable. An absent one returns
// errArtifactAbsent, which the caller turns into a retry or a marker by the
// run's age. Transport failures and server errors are returned so the worker
// retries them.
func (c *Controller) fetchPulls(ctx context.Context, prowURL string) (string, []pull, error) {
	info, err := snapshot.ParseProwURL(prowURL)
	if err != nil {
		return statusUnavailable, nil, nil
	}
	url := fmt.Sprintf("%s/%s/%s/prowjob.json", strings.TrimRight(c.gcsBase, "/"), info.GCSBucket, info.GCSPrefix)
	var job struct {
		Spec struct {
			Refs *struct {
				Org   string `json:"org"`
				Repo  string `json:"repo"`
				Pulls []struct {
					Number int64  `json:"number"`
					SHA    string `json:"sha"`
				} `json:"pulls"`
			} `json:"refs"`
		} `json:"spec"`
	}
	if err := c.fetchJSON(ctx, url, &job); err != nil {
		if errors.Is(err, errArtifactAbsent) {
			return "", nil, fmt.Errorf("%w: %s", err, url)
		}
		if errors.Is(err, errArtifactUnusable) {
			c.logger.Warn("Prow job artifact unusable; recording unknown refs", "url", url, "error", err)
			return statusUnavailable, nil, nil
		}
		return "", nil, err
	}
	if job.Spec.Refs == nil || len(job.Spec.Refs.Pulls) == 0 {
		return statusNone, nil, nil
	}
	refs := job.Spec.Refs
	if refs.Org == "" || refs.Repo == "" {
		c.logger.Warn("Prow job refs lack org or repo; recording unknown refs", "url", url)
		return statusUnavailable, nil, nil
	}
	pulls := make([]pull, 0, len(refs.Pulls))
	seen := map[int64]bool{}
	for _, p := range refs.Pulls {
		if p.Number <= 0 || p.SHA == "" {
			c.logger.Warn("Prow job pull lacks number or sha; recording unknown refs", "url", url)
			return statusUnavailable, nil, nil
		}
		if seen[p.Number] {
			continue
		}
		seen[p.Number] = true
		// GitHub names are case-insensitive; ciPullRequests stores the same lowercase spelling, so the join does not depend on how either source spelled them.
		pulls = append(pulls, pull{Org: strings.ToLower(refs.Org), Repo: strings.ToLower(refs.Repo), Number: p.Number, SHA: p.SHA})
	}
	return statusPresent, pulls, nil
}

func (c *Controller) fetchJSON(ctx context.Context, url string, into any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("build request for %s: %w", url, err)
	}
	response, err := c.client.Do(request)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", url, err)
	}
	defer func() { _ = response.Body.Close() }()
	switch {
	case response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusForbidden:
		// GCS answers 403 for an object that was never public or has been removed.
		return fmt.Errorf("%w: status %d for %s", errArtifactAbsent, response.StatusCode, url)
	case response.StatusCode != http.StatusOK:
		return fmt.Errorf("unexpected status %d fetching %s", response.StatusCode, url)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxArtifactBytes+1))
	if err != nil {
		return fmt.Errorf("read %s: %w", url, err)
	}
	if len(body) > maxArtifactBytes {
		return fmt.Errorf("%w: %s exceeds %d bytes", errArtifactUnusable, url, maxArtifactBytes)
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("%w: parse %s: %w", errArtifactUnusable, url, err)
	}
	return nil
}

func discoveryQuery(settings config.CIJobOutcomesConfig, refs string, limit int) *kql.Builder {
	return kql.New("").AddTable(settings.Outcomes.Table).AddLiteral(`
| where family in ("presubmit", "batch") and isnotempty(buildId)
| where isempty(tostring(request.before)) or strcmp(buildId, tostring(request.before)) < 0
| distinct buildId
| join kind=leftanti (`).AddTable(refs).AddLiteral(` | distinct buildId) on buildId
| order by buildId desc
| take `).AddInt(int32(limit))
}

func outcomeQuery(settings config.CIJobOutcomesConfig) *kql.Builder {
	return kql.New("").AddTable(settings.Outcomes.Table).AddLiteral(`
| where buildId == tostring(request.buildId)
| take 1
| project prowUrl, family, finishedAt`)
}

func visibleQuery(refs string) *kql.Builder {
	return kql.New("").AddTable(refs).AddLiteral(`
| where buildId == tostring(request.buildId)
| take 1
| project buildId`)
}
