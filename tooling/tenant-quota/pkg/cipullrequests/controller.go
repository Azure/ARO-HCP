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

// Package cipullrequests records GitHub pull request snapshots of one
// repository in the ciPullRequests table. It lists the repository's pull
// requests, most recently updated first, so the request volume is a handful of
// pages however many pull requests exist: a head pass reads the newest page
// often, and a sweep reads every page within the lookback less often. The
// visibility check and submission cache follow pkg/cipatterns.
package cipullrequests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-github/v69/github"
	"github.com/prometheus/client_golang/prometheus"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	"github.com/Azure/azure-kusto-go/azkustodata/kql"

	"github.com/Azure/ARO-HCP/internal/utils"
	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/submissioncache"
)

const (
	ControllerName = "ci-pull-requests"
	// pageSize is GitHub's maximum.
	pageSize = 100
	// defaultOperationTimeout bounds a Kusto or GitHub operation when the config sets no timeout.
	defaultOperationTimeout = 2 * time.Minute
)

// pullRequestColumns is the contract with ciPullRequests.kql.
var pullRequestColumns = map[string]string{
	"org": "string", "repo": "string", "prNumber": "long", "state": "string",
	"baseRef": "string", "headSha": "string", "mergeCommitSha": "string",
	"createdAt": "datetime", "updatedAt": "datetime", "closedAt": "datetime", "mergedAt": "datetime",
	"observedAt": "datetime",
}

// snapshotRow is one row of ciPullRequests. observedAt is when the collector
// read GitHub; updatedAt is GitHub's own timestamp and is not part of the
// snapshot's identity, so comments and labels do not create rows.
type snapshotRow struct {
	Org            string     `json:"org"`
	Repo           string     `json:"repo"`
	PRNumber       int64      `json:"prNumber"`
	State          string     `json:"state"`
	BaseRef        string     `json:"baseRef"`
	HeadSHA        string     `json:"headSha"`
	MergeCommitSHA string     `json:"mergeCommitSha"`
	CreatedAt      *time.Time `json:"createdAt"`
	UpdatedAt      *time.Time `json:"updatedAt"`
	ClosedAt       *time.Time `json:"closedAt"`
	MergedAt       *time.Time `json:"mergedAt"`
	ObservedAt     time.Time  `json:"observedAt"`
}

// identity is what distinguishes one snapshot of a pull request from another: a
// pull request's state, head commit, base branch and, once merged, merge commit.
// An open pull request's GitHub merge_commit_sha is a test merge that changes
// whenever the base moves, so it is recorded only after the merge. The closing
// time is part of it, so a pull request that reopens and closes again between
// two polls (same state and commits) is still a new snapshot.
func (r snapshotRow) identity() string {
	closedAt := ""
	if r.ClosedAt != nil {
		closedAt = r.ClosedAt.UTC().Format(time.RFC3339)
	}
	return strings.Join([]string{strconv.FormatInt(r.PRNumber, 10), r.State, strconv.FormatBool(r.MergedAt != nil), r.BaseRef, r.HeadSHA, r.MergeCommitSHA, closedAt}, "|")
}

// pendingSnapshot is the newest snapshot this controller submitted for a pull
// request. Until it is visible it stands in for Kusto's newest snapshot, so a
// change observed meanwhile is compared with what Kusto is about to show, not
// with what it shows now.
type pendingSnapshot struct {
	identity   string
	observedAt time.Time
}

// Option configures a Controller instance.
type Option func(*Controller)

// WithTokenProvider sets a function called on each GitHub API request to
// obtain the current bearer token so rotated credentials take effect live.
func WithTokenProvider(provider func() string) Option {
	return func(c *Controller) {
		if provider != nil {
			c.tokenProvider = provider
		}
	}
}

type dynamicAuthTransport struct {
	base          http.RoundTripper
	tokenProvider func() string
}

// RoundTrip attaches the latest non-empty bearer token before forwarding the request.
func (t *dynamicAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if token := strings.TrimSpace(t.tokenProvider()); token != "" {
		cloned := req.Clone(req.Context())
		cloned.Header.Set("Authorization", "Bearer "+token)
		req = cloned
	}
	return t.base.RoundTrip(req)
}

// Controller records snapshots of the configured repository's pull requests.
type Controller struct {
	config        *config.Config
	logger        *slog.Logger
	client        *http.Client
	github        *github.Client
	tokenProvider func() string
	pending       *submissioncache.Cache[int64, pendingSnapshot]
	now           func() time.Time

	// initializeDelay paces initialization retries.
	initializeDelay time.Duration

	// sweepPage is the page an interrupted sweep resumes at (0 starts over); only
	// the sweep goroutine touches it.
	sweepPage int

	// processMu serializes page reconciliation so the head pass and the sweep
	// cannot both submit the same snapshot.
	processMu sync.Mutex

	// Seams for tests; initializeKusto wires them to live clients.
	initialize   func(context.Context) error
	closeClients func()
	// readNewest returns the newest visible snapshot of each listed pull request.
	readNewest func(ctx context.Context, numbers []int64) (map[int64]snapshotRow, error)
	submit     func(context.Context, *bytes.Buffer) error
	// listPage reads one page of the repository's pull requests, most recently
	// updated first, and whether another page follows.
	listPage func(ctx context.Context, page int) ([]snapshotRow, bool, error)

	scans     *prometheus.CounterVec
	failures  *prometheus.CounterVec
	accepted  prometheus.Counter
	unchanged prometheus.Counter
	cacheHits prometheus.Counter
	requests  *prometheus.CounterVec
}

// NewController reads an optional GitHub token from token or WithTokenProvider;
// an empty token means unauthenticated requests, limited to 60 per hour.
func NewController(cfg *config.Config, logger *slog.Logger, token string, opts ...Option) *Controller {
	settings := cfg.CIPullRequests
	c := &Controller{
		config: cfg, logger: logger.With(utils.LogValues{}.AddControllerName(ControllerName)...),
		tokenProvider:   func() string { return token },
		now:             time.Now,
		client:          &http.Client{Timeout: defaultOperationTimeout},
		initializeDelay: 5 * time.Second,

		scans:     prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ci_pull_requests_scans_total", Help: "Completed passes: newest-page reads (head) and full sweeps (sweep)."}, []string{"kind"}),
		failures:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ci_pull_requests_failures_total", Help: "Retryable failures by bounded operation."}, []string{"operation"}),
		accepted:  prometheus.NewCounter(prometheus.CounterOpts{Name: "ci_pull_requests_accepted_batches_total", Help: "Queued snapshot batches accepted, not proof of visibility."}),
		unchanged: prometheus.NewCounter(prometheus.CounterOpts{Name: "ci_pull_requests_unchanged_total", Help: "Listed pull requests whose newest visible snapshot already matched GitHub."}),
		cacheHits: prometheus.NewCounter(prometheus.CounterOpts{Name: "ci_pull_requests_submission_cache_hits_total", Help: "Listed pull requests whose changed snapshot was recently submitted and is awaiting visibility."}),
		requests:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ci_pull_requests_github_requests_total", Help: "GitHub pull request list reads by result."}, []string{"result"}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	c.github = github.NewClient(&http.Client{
		Timeout:   defaultOperationTimeout,
		Transport: &dynamicAuthTransport{base: http.DefaultTransport, tokenProvider: c.tokenProvider},
	})
	// Read the clock when used, so that replacing c.now (as tests do) is followed.
	c.pending = submissioncache.New[int64, pendingSnapshot](settings.GetCacheSize(), settings.GetCacheTTL(), func() time.Time { return c.now() })
	c.listPage = c.listFromGitHub
	c.initialize = c.initializeKusto
	return c
}

// RegisterMetrics returns registration errors to the binary instead of panicking.
func (c *Controller) RegisterMetrics(registerer prometheus.Registerer) error {
	for _, collector := range []prometheus.Collector{c.scans, c.failures, c.accepted, c.unchanged, c.cacheHits, c.requests} {
		if err := registerer.Register(collector); err != nil {
			return fmt.Errorf("register pull request metrics: %w", err)
		}
	}
	return nil
}

// Start blocks until both passes have stopped.
func (c *Controller) Start(ctx context.Context) {
	ctx = utils.ContextWithLogger(utils.ContextWithControllerName(ctx, ControllerName), logr.FromSlogHandler(c.logger.Handler()))
	defer utilruntime.HandleCrashWithContext(ctx)
	settings := c.config.CIPullRequests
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
	c.logger.Info("Reconciliation started", "table", settings.PullRequests.Table,
		"repository", settings.Repository.Org+"/"+settings.Repository.Name, "interval", settings.GetInterval(),
		"sweepInterval", settings.GetSweepInterval(), "lookback", settings.GetLookback(), "authenticated", strings.TrimSpace(c.tokenProvider()) != "")
	var passes sync.WaitGroup
	for _, pass := range []struct {
		kind     string
		interval time.Duration
		run      func(context.Context) error
	}{
		{"head", settings.GetInterval(), c.scanHead},
		{"sweep", settings.GetSweepInterval(), c.sweep},
	} {
		passes.Add(1)
		go func() {
			defer utilruntime.HandleCrashWithContext(ctx)
			defer passes.Done()
			ticker := time.NewTicker(pass.interval)
			defer ticker.Stop()
			for {
				if err := recoverError(ctx, func() error { return pass.run(ctx) }); err != nil && ctx.Err() == nil {
					c.failures.WithLabelValues(pass.kind).Inc()
					c.logger.Error("Pull request pass failed; retrying next interval", "pass", pass.kind, "error", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	passes.Wait()
}

func recoverError(ctx context.Context, fn func() error) (err error) {
	defer utilruntime.HandleCrashWithContext(ctx, func(_ context.Context, value any) { err = fmt.Errorf("controller panic: %v", value) })
	return fn()
}

// scanHead reconciles the most recently updated page, where every change since
// the last pass appears.
func (c *Controller) scanHead(ctx context.Context) error {
	_, _, paused, err := c.processPage(ctx, 1)
	if err != nil || paused {
		return err
	}
	c.scans.WithLabelValues("head").Inc()
	return nil
}

// sweep reconciles every page, newest update first, until a page reaches pull
// requests last updated before the lookback or the listing ends. It persists no
// cursor, but an interrupted pass (rate limit or failure) remembers its page in
// memory and resumes there, so a listing longer than one rate-limit window still
// completes. Pages move only toward the end as pull requests are updated, so
// resuming never skips one; the head pass covers the newest page meanwhile.
func (c *Controller) sweep(ctx context.Context) error {
	cutoff := c.now().Add(-c.config.CIPullRequests.GetLookback())
	pulls := 0
	for page := max(c.sweepPage, 1); ; page++ {
		rows, next, paused, err := c.processPage(ctx, page)
		if err != nil || paused {
			c.sweepPage = page
			return err
		}
		pulls += len(rows)
		var oldest *time.Time
		if len(rows) > 0 {
			oldest = rows[len(rows)-1].UpdatedAt
		}
		if !next || len(rows) == 0 || (oldest != nil && oldest.Before(cutoff)) {
			c.sweepPage = 0
			c.scans.WithLabelValues("sweep").Inc()
			c.logger.Info("Pull request sweep complete", "pages", page, "pullRequests", pulls)
			return nil
		}
	}
}

// processPage reads one page and reconciles it. The read and the reconciliation
// are one critical section: reconciliation stamps what it submits with the time
// it runs, and arg_max(observedAt) picks the newest snapshot, so a response read
// before a newer one must never be reconciled after it (an older "open" would
// get a later observedAt than a "merged" already submitted and hide the merge).
func (c *Controller) processPage(ctx context.Context, page int) (rows []snapshotRow, next, paused bool, err error) {
	c.processMu.Lock()
	defer c.processMu.Unlock()
	rows, next, paused, err = c.readPage(ctx, page)
	if err != nil || paused {
		return nil, false, paused, err
	}
	return rows, next, false, c.reconcilePage(ctx, rows)
}

// readPage lists one page. A rate-limited read reports paused with no error:
// go-github remembers the limit and refuses further requests locally until it
// resets, so later passes retry without reaching GitHub.
func (c *Controller) readPage(ctx context.Context, page int) (rows []snapshotRow, next, paused bool, err error) {
	rows, next, err = c.listPage(ctx, page)
	var primary *github.RateLimitError
	var secondary *github.AbuseRateLimitError
	if errors.As(err, &primary) || errors.As(err, &secondary) {
		c.logger.Warn("GitHub rate limit reached; pausing reads", "authenticated", strings.TrimSpace(c.tokenProvider()) != "", "error", err)
		return nil, false, true, nil
	}
	return rows, next, false, err
}

// reconcilePage writes the snapshots of listed pull requests that differ from
// their newest visible snapshot. It never treats acceptance as visibility: a
// recently submitted snapshot is not written again until its cache entry
// expires, and a lost submission is therefore written again by a later pass.
// The caller holds processMu.
func (c *Controller) reconcilePage(ctx context.Context, rows []snapshotRow) error {
	if len(rows) == 0 {
		return nil
	}
	// Kusto stores datetimes with 100ns precision; a coarser stamp compares equal once visible.
	observedAt := c.now().UTC().Truncate(time.Microsecond)
	numbers := make([]int64, len(rows))
	for i, row := range rows {
		numbers[i] = row.PRNumber
	}
	newest, err := c.readNewest(ctx, numbers)
	if err != nil {
		return fmt.Errorf("read visible snapshots: %w", err)
	}
	// What Kusto shows (or is about to show) is the newest visible snapshot, or
	// a newer submission that is still waiting for visibility. Comparing with
	// that, and only that, handles every sequence: an older identical snapshot
	// does not prove nothing changed (close, then reopen), a pending submission
	// is not repeated, and a change observed while an earlier submission is
	// pending is written with a later observedAt so it wins once both arrive.
	var changed []snapshotRow
	for _, row := range rows {
		visible, seen := newest[row.PRNumber]
		believed, awaiting := "", false
		if seen {
			believed = visible.identity()
		}
		if pending, ok := c.pending.Get(row.PRNumber); ok && (!seen || pending.observedAt.After(visible.ObservedAt)) {
			believed, awaiting = pending.identity, true
		}
		if believed == row.identity() {
			if awaiting {
				c.cacheHits.Inc()
			} else {
				c.unchanged.Inc()
			}
			continue
		}
		row.ObservedAt = observedAt
		changed = append(changed, row)
	}
	if len(changed) == 0 {
		return nil
	}
	payload := &bytes.Buffer{}
	encoder := json.NewEncoder(payload)
	for _, row := range changed {
		if err := encoder.Encode(row); err != nil {
			return fmt.Errorf("encode pull request snapshot: %w", err)
		}
	}
	if err := c.submit(ctx, payload); err != nil {
		return fmt.Errorf("submit pull request snapshots: %w", err)
	}
	c.accepted.Inc()
	for _, row := range changed {
		// Put keeps a live entry's value, so replace it explicitly.
		c.pending.Remove(row.PRNumber)
		c.pending.Put(row.PRNumber, pendingSnapshot{identity: row.identity(), observedAt: row.ObservedAt})
	}
	c.logger.Debug("Submitted pull request snapshots", "snapshots", len(changed))
	return nil
}

func newestQuery(table string) *kql.Builder {
	return kql.New("").AddTable(table).AddLiteral(`
| where org == tostring(request.org) and repo == tostring(request.repo) and prNumber in (request.numbers)
| summarize arg_max(observedAt, state, closedAt, mergedAt, baseRef, headSha, mergeCommitSha) by prNumber
| project prNumber, observedAt, state, closedAt, mergedAt, baseRef, headSha, mergeCommitSha`)
}
