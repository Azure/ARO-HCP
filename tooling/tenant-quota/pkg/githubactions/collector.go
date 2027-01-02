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

// Package githubactions polls GitHub Actions workflow runs and exports
// Prometheus gauges for failing workflows and collector health.
package githubactions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
)

const (
	perPage                  = 100
	maxPages                 = 10
	defaultHTTPTimeout       = 30 * time.Second
	defaultRateLimitCooldown = 1 * time.Minute
	maxResponseBodyBytes     = 4 * 1024 * 1024
	maxResponseErrBytes      = 512

	retryBaseDelay = 5 * time.Minute
	retryMaxDelay  = 60 * time.Minute
)

// Option configures a Collector instance.
type Option func(*Collector)

// WithHTTPClient overrides the HTTP client used for GitHub API requests.
func WithHTTPClient(client *http.Client) Option {
	return func(c *Collector) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// WithToken sets a static GitHub bearer token for API authentication.
func WithToken(token string) Option {
	return func(c *Collector) {
		c.tokenProvider = func() string { return token }
	}
}

// WithTokenProvider sets a function called on each request to obtain a GitHub bearer token.
func WithTokenProvider(provider func() string) Option {
	return func(c *Collector) {
		if provider != nil {
			c.tokenProvider = provider
		}
	}
}

// WithNow overrides the clock used for collection timestamps.
func WithNow(now func() time.Time) Option {
	return func(c *Collector) {
		if now != nil {
			c.now = now
		}
	}
}

type workflow struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Path  string `json:"path"`
	State string `json:"state"`
}

type workflowsResponse struct {
	Workflows []workflow `json:"workflows"`
}

type workflowRun struct {
	ID         int64     `json:"id"`
	Conclusion string    `json:"conclusion"`
	HTMLURL    string    `json:"html_url"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type workflowRunsResponse struct {
	TotalCount   int           `json:"total_count"`
	WorkflowRuns []workflowRun `json:"workflow_runs"`
}

// scanOutcome describes how far a scan of completed workflow runs progressed.
type scanOutcome int

const (
	// scanFoundDecisive means a decisive completed run was observed.
	scanFoundDecisive scanOutcome = iota
	// scanNoDecisiveRuns means the full completed history was read and no decisive run exists.
	scanNoDecisiveRuns
	// scanTruncated means the page cap stopped the scan with unread completed history remaining.
	scanTruncated
)

type workflowState struct {
	workflowID   string
	workflowName string
	workflowPath string
	runID        string
	conclusion   string
	htmlURL      string
	failing      bool
	completedAt  time.Time
	lastPollAt   time.Time

	failedAttempts int
	nextPollAt     time.Time
	// unverified marks a placeholder that exists only to carry retry backoff for a
	// workflow whose scan never produced verified state; it is not exported as a metric.
	unverified bool
}

type cachedResponse struct {
	etag       string
	linkHeader string
	body       []byte
}

type rateLimitError struct {
	retryAt time.Time
	err     error
}

func (e *rateLimitError) Error() string {
	return e.err.Error()
}

func (e *rateLimitError) Unwrap() error {
	return e.err
}

// Collector polls GitHub Actions workflow runs and exports Prometheus metrics.
type Collector struct {
	config        *config.Config
	logger        *slog.Logger
	httpClient    *http.Client
	tokenProvider func() string
	now           func() time.Time

	cacheMu          sync.Mutex
	etagCache        map[string]cachedResponse
	rateLimitedUntil time.Time

	mu                      sync.RWMutex
	workflows               map[int64]workflowState
	trackedWorkflows        int
	collectionSuccess       float64
	lastSuccessTimestamp    float64
	discoveryFailedAttempts int
	discoveryNextPollAt     time.Time

	workflowFailingDesc        *prometheus.Desc
	workflowLastRunInfoDesc    *prometheus.Desc
	workflowLastCompletionDesc *prometheus.Desc
	workflowLastPollDesc       *prometheus.Desc
	workflowUnverifiedDesc     *prometheus.Desc
	trackedWorkflowsDesc       *prometheus.Desc
	collectionSuccessDesc      *prometheus.Desc
	lastSuccessTimestampDesc   *prometheus.Desc
	apiRequests                *prometheus.CounterVec
}

// NewCollector creates a GitHub Actions workflow collector from config.
func NewCollector(cfg *config.Config, logger *slog.Logger, opts ...Option) *Collector {
	c := &Collector{
		config:        cfg,
		logger:        logger,
		httpClient:    &http.Client{Timeout: defaultHTTPTimeout},
		tokenProvider: func() string { return "" },
		now:           time.Now,
		etagCache:     make(map[string]cachedResponse),
		workflows:     make(map[int64]workflowState),
		workflowFailingDesc: prometheus.NewDesc(
			"github_actions_workflow_failing",
			"Whether the latest decisive completed GitHub Actions run failed (1 = failing, 0 = healthy)",
			[]string{"workflow_id", "workflow_name", "workflow_path"},
			nil,
		),
		workflowLastRunInfoDesc: prometheus.NewDesc(
			"github_actions_workflow_last_run_info",
			"Metadata for the latest decisive completed GitHub Actions workflow run",
			[]string{"workflow_id", "workflow_name", "workflow_path", "run_id", "conclusion", "html_url"},
			nil,
		),
		workflowLastCompletionDesc: prometheus.NewDesc(
			"github_actions_workflow_last_completion_timestamp_seconds",
			"Unix timestamp of the latest decisive completed GitHub Actions workflow run",
			[]string{"workflow_id", "workflow_name", "workflow_path"},
			nil,
		),
		workflowLastPollDesc: prometheus.NewDesc(
			"github_actions_workflow_last_poll_timestamp_seconds",
			"Unix timestamp of the last successful poll for this GitHub Actions workflow",
			[]string{"workflow_id", "workflow_name", "workflow_path"},
			nil,
		),
		workflowUnverifiedDesc: prometheus.NewDesc(
			"github_actions_workflow_unverified",
			"Whether the collector currently cannot verify this GitHub Actions workflow (1 = unreadable, 0 = verified)",
			[]string{"workflow_id", "workflow_name", "workflow_path"},
			nil,
		),
		trackedWorkflowsDesc: prometheus.NewDesc(
			"github_actions_tracked_workflows",
			"Number of active GitHub Actions workflows matching the configured prefix",
			nil,
			nil,
		),
		collectionSuccessDesc: prometheus.NewDesc(
			"github_actions_collection_success",
			"Whether the last GitHub Actions workflow collection succeeded (1 = success, 0 = failure)",
			nil,
			nil,
		),
		lastSuccessTimestampDesc: prometheus.NewDesc(
			"github_actions_collection_last_success_timestamp_seconds",
			"Unix timestamp of the last successful GitHub Actions workflow collection",
			nil,
			nil,
		),
		apiRequests: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "github_actions_api_requests_total",
				Help: "Total GitHub Actions API requests by result",
			},
			[]string{"result"},
		),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Describe sends metric descriptors to Prometheus.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.workflowFailingDesc
	ch <- c.workflowLastRunInfoDesc
	ch <- c.workflowLastCompletionDesc
	ch <- c.workflowLastPollDesc
	ch <- c.workflowUnverifiedDesc
	ch <- c.trackedWorkflowsDesc
	ch <- c.collectionSuccessDesc
	ch <- c.lastSuccessTimestampDesc
	c.apiRequests.Describe(ch)
}

// Collect exports the latest GitHub Actions workflow metrics to Prometheus.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, state := range c.workflows {
		unverifiedVal := 0.0
		if state.unverified {
			// An unreadable workflow keeps its last verified failure state exported so a stale
			// failure cannot silently clear; the unverified gauge marks it unreadable.
			unverifiedVal = 1.0
		}
		ch <- prometheus.MustNewConstMetric(
			c.workflowUnverifiedDesc,
			prometheus.GaugeValue,
			unverifiedVal,
			state.workflowID,
			state.workflowName,
			state.workflowPath,
		)
		// Outcome metrics are only known after a decisive run has been observed; verification
		// metrics, including unverified and last-success state, remain exported independently.
		if state.runID != "" {
			failingVal := 0.0
			if state.failing {
				failingVal = 1.0
			}
			ch <- prometheus.MustNewConstMetric(
				c.workflowFailingDesc,
				prometheus.GaugeValue,
				failingVal,
				state.workflowID,
				state.workflowName,
				state.workflowPath,
			)
			ch <- prometheus.MustNewConstMetric(
				c.workflowLastRunInfoDesc,
				prometheus.GaugeValue,
				1,
				state.workflowID,
				state.workflowName,
				state.workflowPath,
				state.runID,
				state.conclusion,
				state.htmlURL,
			)
			if !state.completedAt.IsZero() {
				ch <- prometheus.MustNewConstMetric(
					c.workflowLastCompletionDesc,
					prometheus.GaugeValue,
					float64(state.completedAt.Unix()),
					state.workflowID,
					state.workflowName,
					state.workflowPath,
				)
			}
		}
		if !state.lastPollAt.IsZero() {
			ch <- prometheus.MustNewConstMetric(
				c.workflowLastPollDesc,
				prometheus.GaugeValue,
				float64(state.lastPollAt.Unix()),
				state.workflowID,
				state.workflowName,
				state.workflowPath,
			)
		}
	}

	ch <- prometheus.MustNewConstMetric(c.trackedWorkflowsDesc, prometheus.GaugeValue, float64(c.trackedWorkflows))
	ch <- prometheus.MustNewConstMetric(c.collectionSuccessDesc, prometheus.GaugeValue, c.collectionSuccess)
	if c.lastSuccessTimestamp > 0 {
		ch <- prometheus.MustNewConstMetric(c.lastSuccessTimestampDesc, prometheus.GaugeValue, c.lastSuccessTimestamp)
	}
	c.apiRequests.Collect(ch)
}

// Start polls GitHub Actions workflows on the configured interval until ctx is cancelled.
// The first poll happens immediately; every tick runs a sweep and schedules the next one
// from the sweep result: sooner with capped retries until the first success, then at the
// configured interval (or the rate-limit cooldown after a rate-limited sweep).
func (c *Collector) Start(ctx context.Context) {
	interval := c.config.GitHubActions.GetInterval()
	c.logger.Info(
		"Starting GitHub Actions workflow collection",
		"repository", c.config.GitHubActions.Repository.Org+"/"+c.config.GitHubActions.Repository.Name,
		"workflowNamePrefix", c.config.GitHubActions.WorkflowNamePrefix,
		"interval", interval,
	)

	for {
		delay := c.collect(ctx)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			c.logger.Info("Stopping GitHub Actions workflow collection")
			return
		case <-timer.C:
			timer.Stop()
		}
	}
}

// collect runs a single bounded collection cycle and returns the delay before the next poll.
func (c *Collector) collect(parentCtx context.Context) time.Duration {
	ctx, cancel := context.WithTimeout(parentCtx, c.config.GetTimeout())
	defer cancel()

	interval := c.config.GitHubActions.GetInterval()
	err := c.collectOnce(ctx)
	if err != nil {
		c.logger.Error("Failed to collect GitHub Actions workflows", "error", err)
	}

	now := c.now().UTC()
	c.cacheMu.Lock()
	cooldownUntil := c.rateLimitedUntil
	c.cacheMu.Unlock()
	if !cooldownUntil.IsZero() && now.Before(cooldownUntil) {
		// A rate-limit cooldown is already bounded; honor it instead of polling again sooner.
		return cooldownUntil.Sub(now)
	}
	// Schedule the next sweep from the discovery backoff deadline first: while discovery is
	// in backoff, workflow deadlines are meaningless and must not wake the loop.
	c.mu.RLock()
	if !c.discoveryNextPollAt.IsZero() && now.Before(c.discoveryNextPollAt) {
		next := c.discoveryNextPollAt.Sub(now)
		c.mu.RUnlock()
		return next
	}
	nextPoll := interval
	for _, state := range c.workflows {
		if state.nextPollAt.IsZero() {
			continue
		}
		if delay := state.nextPollAt.Sub(now); delay < nextPoll {
			nextPoll = delay
		}
	}
	c.mu.RUnlock()
	if nextPoll < 0 {
		nextPoll = 0
	}
	return nextPoll
}

// retryDelayForAttempt computes the capped exponential backoff for a workflow failure streak.
func retryDelayForAttempt(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	delay := retryBaseDelay << (attempts - 1)
	if delay <= 0 || delay > retryMaxDelay {
		return retryMaxDelay
	}
	return delay
}

// retainWorkflowAfterError keeps the previously verified state for a workflow whose scan failed
// and schedules a capped exponential retry so the shared API budget stays intact during outages.
func retainWorkflowAfterError(prev workflowState, now time.Time) workflowState {
	prev.failedAttempts++
	prev.unverified = true
	prev.nextPollAt = now.Add(retryDelayForAttempt(prev.failedAttempts))
	return prev
}

// collectOnce queries matched workflows and their latest decisive completed runs.
func (c *Collector) collectOnce(ctx context.Context) error {
	now := c.now().UTC()
	c.cacheMu.Lock()
	cooldownUntil := c.rateLimitedUntil
	c.cacheMu.Unlock()
	if !cooldownUntil.IsZero() && now.Before(cooldownUntil) {
		c.mu.Lock()
		c.collectionSuccess = 0
		c.mu.Unlock()
		return fmt.Errorf("GitHub API rate limit cooldown active until %s", cooldownUntil.Format(time.RFC3339))
	}

	c.mu.RLock()
	discoveryNext := c.discoveryNextPollAt
	c.mu.RUnlock()
	if !discoveryNext.IsZero() && now.Before(discoveryNext) {
		c.mu.Lock()
		c.collectionSuccess = 0
		c.mu.Unlock()
		return fmt.Errorf("GitHub workflow discovery backoff active until %s", discoveryNext.Format(time.RFC3339))
	}

	seenURLs := sets.New[string]()
	matched, err := c.listMatchedWorkflows(ctx, seenURLs)
	if err != nil {
		// A workflow-list failure is not a per-workflow failure; keep the last verified timestamps
		// and let the next sweep retry on the normal schedule.
		var rlErr *rateLimitError
		if errors.As(err, &rlErr) {
			c.cacheMu.Lock()
			c.rateLimitedUntil = rlErr.retryAt
			c.cacheMu.Unlock()
		}
		// Discovery has no per-workflow state to back off on, so track its own backoff
		// separately; the next sweep is delayed until the backoff elapses rather than
		// hammering the workflow list endpoint after a 503.
		c.mu.Lock()
		c.discoveryFailedAttempts++
		c.discoveryNextPollAt = now.Add(retryDelayForAttempt(c.discoveryFailedAttempts))
		c.collectionSuccess = 0
		c.mu.Unlock()
		return fmt.Errorf("list workflows: %w", err)
	}

	c.mu.RLock()
	prevWorkflows := make(map[int64]workflowState, len(c.workflows))
	for id, state := range c.workflows {
		prevWorkflows[id] = state
	}
	c.mu.RUnlock()

	c.mu.Lock()
	c.discoveryFailedAttempts = 0
	c.discoveryNextPollAt = time.Time{}
	c.mu.Unlock()

	nextWorkflows := make(map[int64]workflowState, len(matched))
	var firstErr error
	tracked := 0
	for i, wf := range matched {
		if prev, ok := prevWorkflows[wf.ID]; ok {
			// Every workflow has its own due time: a succeeded workflow stays on the
			// configured interval and a failed workflow retries with capped exponential
			// backoff, so a sweep triggered for one workflow never costs requests for the
			// others before their due time.
			if !prev.nextPollAt.IsZero() && now.Before(prev.nextPollAt) {
				nextWorkflows[wf.ID] = prev
				continue
			}
		}
		tracked++
		state, outcome, runErr := c.latestDecisiveRun(ctx, wf, seenURLs)
		if runErr != nil {
			state := workflowState{workflowID: strconv.FormatInt(wf.ID, 10), workflowName: wf.Name, workflowPath: wf.Path, unverified: true}
			if prev, ok := prevWorkflows[wf.ID]; ok {
				state = prev
			}
			nextWorkflows[wf.ID] = retainWorkflowAfterError(state, now)
			if firstErr == nil {
				firstErr = fmt.Errorf("workflow %q (%d): %w", wf.Name, wf.ID, runErr)
			}
			var rlErr *rateLimitError
			if errors.As(runErr, &rlErr) {
				c.cacheMu.Lock()
				c.rateLimitedUntil = rlErr.retryAt
				c.cacheMu.Unlock()
				for _, remaining := range matched[i+1:] {
					if prev, ok := prevWorkflows[remaining.ID]; ok {
						nextWorkflows[remaining.ID] = prev
					}
				}
				break
			}
			continue
		}
		interval := c.config.GitHubActions.GetInterval()
		switch outcome {
		case scanFoundDecisive:
			state.lastPollAt = now
			state.failedAttempts = 0
			state.unverified = false
			state.nextPollAt = now.Add(interval)
			nextWorkflows[wf.ID] = state
		case scanTruncated:
			// The scan hit the page cap with history unread; report it as inconclusive
			// and keep the prior verified state and timestamps untouched.
			if firstErr == nil {
				firstErr = fmt.Errorf("workflow %q (%d): scan truncated with unread completed history", wf.Name, wf.ID)
			}
			state := workflowState{workflowID: strconv.FormatInt(wf.ID, 10), workflowName: wf.Name, workflowPath: wf.Path, unverified: true}
			if prev, ok := prevWorkflows[wf.ID]; ok {
				state = prev
			}
			nextWorkflows[wf.ID] = retainWorkflowAfterError(state, now)
		case scanNoDecisiveRuns:
			// A complete scan with no decisive runs is verified-empty: schedule the next poll
			// even for brand-new workflows so they never stay unscheduled, and retain the
			// prior decisive state when only non-decisive runs remain.
			if prev, ok := prevWorkflows[wf.ID]; ok {
				prev.lastPollAt = now
				prev.failedAttempts = 0
				prev.unverified = false
				prev.nextPollAt = now.Add(interval)
				nextWorkflows[wf.ID] = prev
				continue
			}
			nextWorkflows[wf.ID] = workflowState{
				workflowID:   strconv.FormatInt(wf.ID, 10),
				workflowName: wf.Name,
				workflowPath: wf.Path,
				lastPollAt:   now,
				nextPollAt:   now.Add(interval),
			}
		}
	}

	// Only prune ETag entries on a clean sweep so transient or rate-limited errors do not
	// drop cached pages for unvisited workflows. Tracked workflows that were not due keep
	// their cache entries so their next due poll still reuses If-None-Match.
	if firstErr == nil {
		settings := c.config.GitHubActions
		retainedPrefixes := make([]string, 0, len(matched))
		for _, wf := range matched {
			prev, ok := nextWorkflows[wf.ID]
			if !ok {
				continue
			}
			// Not-due workflows were not scanned this sweep; keep their cached pages so the
			// next due poll still sends If-None-Match.
			if prev.nextPollAt.After(now) {
				retainedPrefixes = append(retainedPrefixes, fmt.Sprintf(
					"%s/repos/%s/%s/actions/workflows/%d/runs",
					settings.GetBaseURL(),
					url.PathEscape(settings.Repository.Org),
					url.PathEscape(settings.Repository.Name),
					wf.ID,
				))
			}
		}
		c.cacheMu.Lock()
		for cachedURL := range c.etagCache {
			if seenURLs.Has(cachedURL) {
				continue
			}
			keep := false
			for _, prefix := range retainedPrefixes {
				if strings.HasPrefix(cachedURL, prefix) {
					keep = true
					break
				}
			}
			if !keep {
				delete(c.etagCache, cachedURL)
			}
		}
		c.cacheMu.Unlock()
	}

	// The collection reports success only when every outstanding scan is verified: a
	// sweep that scanned only backed-off workflows, or one still holding an unverified
	// workflow, keeps the last verified timestamp so the stale alert can fire.
	outstanding := false
	for _, state := range nextWorkflows {
		if state.failedAttempts > 0 {
			outstanding = true
			break
		}
	}

	c.mu.Lock()
	c.workflows = nextWorkflows
	c.trackedWorkflows = len(matched)
	c.collectionSuccess = 0
	if firstErr == nil && !outstanding && (tracked > 0 || len(matched) == 0) {
		c.collectionSuccess = 1
		c.lastSuccessTimestamp = float64(now.Unix())
	}
	c.mu.Unlock()

	if firstErr != nil {
		return firstErr
	}

	c.logger.Info(
		"Collected GitHub Actions workflows",
		"matchedWorkflows", len(matched),
		"exportedWorkflows", len(nextWorkflows),
	)
	return nil
}

// listMatchedWorkflows lists active repository workflows matching the configured prefix and exclusions.
func (c *Collector) listMatchedWorkflows(ctx context.Context, seenURLs sets.Set[string]) ([]workflow, error) {
	settings := c.config.GitHubActions
	baseURL := fmt.Sprintf(
		"%s/repos/%s/%s/actions/workflows?per_page=%d",
		settings.GetBaseURL(),
		url.PathEscape(settings.Repository.Org),
		url.PathEscape(settings.Repository.Name),
		perPage,
	)

	excluded := sets.New(settings.ExcludeWorkflows...)
	var matched []workflow
	nextURL := baseURL
	for page := 0; page < maxPages && nextURL != ""; page++ {
		body, linkHeader, err := c.fetchCached(ctx, nextURL, seenURLs)
		if err != nil {
			return nil, err
		}
		var payload workflowsResponse
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("decode workflows response: %w", err)
		}
		for _, wf := range payload.Workflows {
			if wf.State != "active" {
				continue
			}
			if !strings.HasPrefix(wf.Name, settings.WorkflowNamePrefix) {
				continue
			}
			if excluded.Has(wf.Name) || excluded.Has(path.Base(wf.Path)) {
				continue
			}
			matched = append(matched, wf)
		}
		nextURL = nextPageURL(linkHeader)
	}
	return matched, nil
}

// latestDecisiveRun scans completed runs newest-first until one with a decisive conclusion is found.
// It reports scanTruncated when the page cap stops the scan with completed history unread.
func (c *Collector) latestDecisiveRun(ctx context.Context, wf workflow, seenURLs sets.Set[string]) (workflowState, scanOutcome, error) {
	settings := c.config.GitHubActions
	nextURL := fmt.Sprintf(
		"%s/repos/%s/%s/actions/workflows/%d/runs?status=completed&per_page=%d",
		settings.GetBaseURL(),
		url.PathEscape(settings.Repository.Org),
		url.PathEscape(settings.Repository.Name),
		wf.ID,
		perPage,
	)

	totalCount := -1
	read := 0
	hitPageCap := false
	for page := 0; page < maxPages && nextURL != ""; page++ {
		body, linkHeader, err := c.fetchCached(ctx, nextURL, seenURLs)
		if err != nil {
			return workflowState{}, scanNoDecisiveRuns, err
		}
		var payload workflowRunsResponse
		if err := json.Unmarshal(body, &payload); err != nil {
			return workflowState{}, scanNoDecisiveRuns, fmt.Errorf("decode workflow runs response: %w", err)
		}
		if payload.TotalCount > 0 {
			totalCount = payload.TotalCount
		}
		read += len(payload.WorkflowRuns)
		for _, run := range payload.WorkflowRuns {
			failing, decisive := classifyConclusion(run.Conclusion)
			if !decisive {
				continue
			}
			completedAt := run.UpdatedAt.UTC()
			if completedAt.IsZero() {
				completedAt = run.CreatedAt.UTC()
			}
			return workflowState{
				workflowID:   strconv.FormatInt(wf.ID, 10),
				workflowName: wf.Name,
				workflowPath: wf.Path,
				runID:        strconv.FormatInt(run.ID, 10),
				conclusion:   strings.ToLower(strings.TrimSpace(run.Conclusion)),
				htmlURL:      run.HTMLURL,
				failing:      failing,
				completedAt:  completedAt,
			}, scanFoundDecisive, nil
		}
		nextURL = nextPageURL(linkHeader)
		hitPageCap = page+1 >= maxPages
	}
	if totalCount >= 0 && read >= totalCount {
		// total_count is the authoritative ledger: once every reported run has been read,
		// a missing or empty final page is still a complete scan, not a truncated one.
		return workflowState{}, scanNoDecisiveRuns, nil
	}
	if hitPageCap || nextURL != "" || (totalCount >= 0 && read < totalCount) {
		// The scan hit the page cap with completed runs unread, including histories
		// whose final page omitted the next link despite total_count reporting more runs.
		return workflowState{}, scanTruncated, nil
	}
	return workflowState{}, scanNoDecisiveRuns, nil
}

// fetchCached fetches a GitHub API URL using If-None-Match when an ETag is cached.
func (c *Collector) fetchCached(ctx context.Context, targetURL string, seenURLs sets.Set[string]) ([]byte, string, error) {
	seenURLs.Insert(targetURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		c.apiRequests.WithLabelValues("error").Inc()
		return nil, "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "aro-hcp-tenant-quota")
	if token := strings.TrimSpace(c.tokenProvider()); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	c.cacheMu.Lock()
	cached, hasCached := c.etagCache[targetURL]
	c.cacheMu.Unlock()
	if hasCached && cached.etag != "" {
		req.Header.Set("If-None-Match", cached.etag)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.apiRequests.WithLabelValues("error").Inc()
		return nil, "", fmt.Errorf("request %s: %w", targetURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && hasCached {
		c.apiRequests.WithLabelValues("not_modified").Inc()
		return cached.body, cached.linkHeader, nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		c.apiRequests.WithLabelValues("error").Inc()
		return nil, "", fmt.Errorf("read response %s: %w", targetURL, err)
	}
	if len(body) > maxResponseBodyBytes {
		c.apiRequests.WithLabelValues("error").Inc()
		return nil, "", fmt.Errorf("response from %s exceeded %d bytes", targetURL, maxResponseBodyBytes)
	}

	if isRateLimitedWithBody(resp, body) {
		c.apiRequests.WithLabelValues("rate_limited").Inc()
		retryAt := parseRetryAt(c.now().UTC(), resp.Header)
		return nil, "", &rateLimitError{
			retryAt: retryAt,
			err:     fmt.Errorf("GitHub API rate limit exceeded (%d, retry after %s): %s", resp.StatusCode, retryAt.Format(time.RFC3339), truncateBody(body)),
		}
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		c.apiRequests.WithLabelValues("error").Inc()
		return nil, "", fmt.Errorf("GitHub API returned HTTP %d: %s", resp.StatusCode, truncateBody(body))
	}

	c.apiRequests.WithLabelValues("ok").Inc()
	linkHeader := resp.Header.Get("Link")
	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	c.cacheMu.Lock()
	if etag == "" {
		delete(c.etagCache, targetURL)
		c.cacheMu.Unlock()
		return body, linkHeader, nil
	}
	c.etagCache[targetURL] = cachedResponse{
		etag:       etag,
		linkHeader: linkHeader,
		body:       body,
	}
	c.cacheMu.Unlock()
	return body, linkHeader, nil
}

// isRateLimitedWithBody reports whether an HTTP response signals primary or secondary GitHub rate limiting.
// The body is supplied when the caller already read it; nil body only considers headers and status.
func isRateLimitedWithBody(resp *http.Response, body []byte) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" || strings.TrimSpace(resp.Header.Get("Retry-After")) != "" {
		return true
	}
	lower := strings.ToLower(string(body))
	if strings.Contains(lower, "secondary rate limit") || strings.Contains(lower, "abuse detection") {
		return true
	}
	return false
}

// parseRetryAt computes the cooldown deadline from Retry-After or X-RateLimit-Reset headers.
func parseRetryAt(now time.Time, headers http.Header) time.Time {
	if retryAfter := strings.TrimSpace(headers.Get("Retry-After")); retryAfter != "" {
		if seconds, err := strconv.Atoi(retryAfter); err == nil && seconds > 0 {
			return now.Add(time.Duration(seconds) * time.Second)
		}
		if parsed, err := http.ParseTime(retryAfter); err == nil && parsed.After(now) {
			return parsed.UTC()
		}
	}
	if resetRaw := strings.TrimSpace(headers.Get("X-RateLimit-Reset")); resetRaw != "" {
		if epoch, err := strconv.ParseInt(resetRaw, 10, 64); err == nil {
			resetAt := time.Unix(epoch, 0).UTC()
			if resetAt.After(now) {
				return resetAt
			}
		}
	}
	return now.Add(defaultRateLimitCooldown)
}

// classifyConclusion reports whether a completed conclusion is failing and decisive.
// Non-decisive conclusions (such as cancelled, skipped, and stale) neither
// trigger nor clear a failure alert.
func classifyConclusion(conclusion string) (failing bool, decisive bool) {
	switch strings.ToLower(strings.TrimSpace(conclusion)) {
	case "success", "neutral":
		return false, true
	case "failure", "timed_out", "startup_failure", "action_required":
		return true, true
	default:
		return false, false
	}
}

// nextPageURL extracts the rel="next" target from an RFC 8288 Link header.
func nextPageURL(linkHeader string) string {
	for _, part := range strings.Split(linkHeader, ",") {
		segments := strings.Split(strings.TrimSpace(part), ";")
		if len(segments) < 2 {
			continue
		}
		rawURL := strings.TrimSpace(segments[0])
		if !strings.HasPrefix(rawURL, "<") || !strings.HasSuffix(rawURL, ">") {
			continue
		}
		for _, param := range segments[1:] {
			trimmed := strings.TrimSpace(param)
			if trimmed == `rel="next"` || trimmed == "rel=next" {
				return rawURL[1 : len(rawURL)-1]
			}
		}
	}
	return ""
}

// truncateBody returns a bounded error snippet from an HTTP response body.
func truncateBody(body []byte) string {
	text := strings.TrimSpace(string(body))
	if len(text) <= maxResponseErrBytes {
		return text
	}
	return text[:maxResponseErrBytes] + "..."
}
