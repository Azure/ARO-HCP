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
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
)

const (
	maxResponseBodyBytes = 16 << 20
	maxResponseErrBytes  = 2048
	maxPages             = 20
	perPage              = 100

	holdLabelPrefix = "do-not-merge/"

	blockerConflict  = "conflict"
	blockerHold      = "hold"
	blockerFailingCI = "failing_ci"
	blockerPendingCI = "pending_ci"
	blockerReady     = "ready"
	blockerUnknown   = "unknown"
)

// Tide consumes the contexts announced for the head commit (combined status
// entries and check runs) and the branch-protection policy configured for
// main. Approval labels are not required by the bot's Tide query. Required and
// optional context membership is exact (TrimSpace only), matching Tide's
// set-membership comparison; optional contexts additionally honor the Tide
// optional-regex entries from the configuration.
//
// requiredAlwaysContexts are always obligations. They are the required
// always-run prow jobs on main plus ci/pipeline-gate.
var requiredAlwaysContexts = sets.New[string](
	"ci/pipeline-gate",
	"ci/prow/test-unit",
	"ci/prow/verify",
	"ci/prow/lint",
	"ci/prow/config-change-detection",
	"ci/prow/podman-mega-linter",
)

// requiredIfPresentContexts are required when they appear. Matching is exact,
// mirroring Tide's configured set in openshift/release
// (core-services/prow/02_config/_config.yaml under
// tide.context_options.orgs.Azure.repos.ARO-HCP.branches.main).
// Because skip-unknown-contexts is true, Tide skips the workflow's
// "Analyze (go shard ...)" / "Analyze (python)" check runs and gates only on
// these configured names when they appear.
var requiredIfPresentContexts = sets.New[string](
	"change-detection",
	"lint",
	"mega-linter",
	"test",
	"validate_bicep",
	"test-grafana-script",
	"test-prometheus-rules",
	"CodeQL Analysis / Analyze (go)",
	"CodeQL Analysis / Analyze (python)",
)

// tideOptionalContexts lists the optional contexts the Azure/ARO-HCP Tide
// configuration ignores (the two-human-approvals context). Optional regex
// contexts are compiled in tideOptionalRegexps.
var tideOptionalContexts = sets.New[string](
	"ci/prow/alert-gate",
	"ci/prow/grafana-preview",
	"two-human-approvals",
)
var tideOptionalRegexps = []*regexp.Regexp{
	regexp.MustCompile(`multi-pr-.*`),
}

// repoPresubmitNotOptional is the set of ci/prow/* contexts this repository
// configures as non-optional, non-conditional presubmits that report only when
// they run (jobs from Azure/ARO-HCP's Prow configuration without optional:
// true, skip_report unset, run_if_changed unset, always_run unset or true).
// Tide skips unknown contexts, so the alert scores only these as conditional
// obligations. The always-run subset is required even when absent; those live
// in requiredAlwaysContexts.
var repoPresubmitNotOptional = sets.New[string](
	"ci/prow/e2e-parallel",
	"ci/prow/e2e-parallel-inplace-upgrade",
	"ci/prow/e2e-images",
	"ci/prow/images",
	"ci/prow/api-validation",
	"ci/prow/secrets-validation",
	"ci/prow/bicep-lint",
	"ci/prow/observability-verify",
	"ci/prow/observability-prometheus",
	"ci/prow/podman-integration",
	"ci/prow/lint",
	"ci/prow/verify",
	"ci/prow/test-unit",
	"ci/prow/config-change-detection",
	"ci/prow/podman-mega-linter",
	"ci/prow/baseimage-generator-go-smoke-test",
	"ci/prow/baseimage-generator-images",
	"ci/prow/baseimage-generator-nested-podman-smoke-test",
	"ci/prow/capz-e2e-images",
)

var (
	prIdentityLabels = []string{"pr_number", "bundle", "html_url"}
	prInfoLabels     = []string{"pr_number", "bundle", "html_url", "blocker"}
)

type pullUser struct {
	Login string `json:"login"`
}

type pullHead struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

type pullLabel struct {
	Name string `json:"name"`
}

type pullRequest struct {
	Number         int         `json:"number"`
	HTMLURL        string      `json:"html_url"`
	CreatedAt      time.Time   `json:"created_at"`
	User           pullUser    `json:"user"`
	Head           pullHead    `json:"head"`
	Labels         []pullLabel `json:"labels"`
	Mergeable      *bool       `json:"mergeable"`
	MergeableState string      `json:"mergeable_state"`
}

type commitStatusEntry struct {
	ID        int64     `json:"id"`
	Context   string    `json:"context"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

type combinedStatusResponse struct {
	Statuses   []commitStatusEntry `json:"statuses"`
	TotalCount int                 `json:"total_count"`
}

type checkRun struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion"`
	CompletedAt time.Time `json:"completed_at"`
}

type checkRunsResponse struct {
	CheckRuns  []checkRun `json:"check_runs"`
	TotalCount int        `json:"total_count"`
}

type prState struct {
	number    string
	bundle    string
	htmlURL   string
	blocker   string
	createdAt time.Time
}

type cachedResponse struct {
	etag       string
	linkHeader string
	body       []byte
	terminal   bool
}

// Option configures an image bumper PR collector.
type Option func(*Collector)

// WithHTTPClient overrides the HTTP client used for GitHub API requests.
func WithHTTPClient(client *http.Client) Option {
	return func(c *Collector) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// WithToken sets a static GitHub bearer token for API requests.
func WithToken(token string) Option {
	return func(c *Collector) {
		c.tokenProvider = func() string { return token }
	}
}

// WithTokenProvider sets a callback that supplies the current GitHub bearer token.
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

// Collector polls open image-bumper pull requests and exports Prometheus gauges
// for open duration and current merge blockers.
type Collector struct {
	config        *config.Config
	logger        *slog.Logger
	httpClient    *http.Client
	tokenProvider func() string
	now           func() time.Time

	createdTimestampDesc  *prometheus.Desc
	infoDesc              *prometheus.Desc
	openTotalDesc         *prometheus.Desc
	collectionSuccessDesc *prometheus.Desc
	lastSuccessDesc       *prometheus.Desc
	apiRequests           *prometheus.CounterVec
	detailFailures        *prometheus.CounterVec

	etagCache map[string]cachedResponse

	mu                   sync.RWMutex
	prs                  map[int]prState
	collectionSuccess    float64
	lastSuccessTimestamp float64
}

// NewCollector builds an image bumper PR collector from config and options.
func NewCollector(cfg *config.Config, logger *slog.Logger, opts ...Option) *Collector {
	c := &Collector{
		config:        cfg,
		logger:        logger,
		httpClient:    &http.Client{Timeout: cfg.GetTimeout()},
		tokenProvider: func() string { return "" },
		now:           time.Now,
		etagCache:     make(map[string]cachedResponse),
		prs:           make(map[int]prState),
		createdTimestampDesc: prometheus.NewDesc(
			"image_bumper_pr_created_timestamp_seconds",
			"Unix creation timestamp of an open image bumper pull request; labels stay stable across head refreshes and blocker changes",
			prIdentityLabels,
			nil,
		),
		infoDesc: prometheus.NewDesc(
			"image_bumper_pr_info",
			"Current merge blocker metadata for an open image bumper pull request",
			prInfoLabels,
			nil,
		),
		openTotalDesc: prometheus.NewDesc(
			"image_bumper_prs_open_total",
			"Number of open image bumper pull requests currently tracked",
			nil,
			nil,
		),
		collectionSuccessDesc: prometheus.NewDesc(
			"image_bumper_prs_collection_success",
			"Whether the most recent image bumper pull request inventory collection succeeded",
			nil,
			nil,
		),
		lastSuccessDesc: prometheus.NewDesc(
			"image_bumper_prs_collection_last_success_timestamp_seconds",
			"Unix timestamp of the most recent successful image bumper pull request inventory collection",
			nil,
			nil,
		),
		apiRequests: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "image_bumper_prs_api_requests_total",
				Help: "GitHub REST API requests for image bumper pull requests by outcome.",
			},
			[]string{"result"},
		),
		detailFailures: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "image_bumper_prs_detail_failures_total",
				Help: "Image bumper pull request detail lookups (mergeability, commit status, or check runs) that failed, by failure class.",
			},
			[]string{"kind"},
		),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.createdTimestampDesc
	ch <- c.infoDesc
	ch <- c.openTotalDesc
	ch <- c.collectionSuccessDesc
	ch <- c.lastSuccessDesc
	c.apiRequests.Describe(ch)
	c.detailFailures.Describe(ch)
}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	states := make([]prState, 0, len(c.prs))
	for _, state := range c.prs {
		states = append(states, state)
	}
	collectionSuccess := c.collectionSuccess
	lastSuccessTimestamp := c.lastSuccessTimestamp
	c.mu.RUnlock()

	slices.SortFunc(states, func(a, b prState) int {
		return strings.Compare(a.number, b.number)
	})

	for _, state := range states {
		ch <- prometheus.MustNewConstMetric(
			c.createdTimestampDesc,
			prometheus.GaugeValue,
			float64(state.createdAt.Unix()),
			state.number,
			state.bundle,
			state.htmlURL,
		)
		ch <- prometheus.MustNewConstMetric(
			c.infoDesc,
			prometheus.GaugeValue,
			1,
			state.number,
			state.bundle,
			state.htmlURL,
			state.blocker,
		)
	}

	ch <- prometheus.MustNewConstMetric(c.openTotalDesc, prometheus.GaugeValue, float64(len(states)))
	ch <- prometheus.MustNewConstMetric(c.collectionSuccessDesc, prometheus.GaugeValue, collectionSuccess)
	ch <- prometheus.MustNewConstMetric(c.lastSuccessDesc, prometheus.GaugeValue, lastSuccessTimestamp)
	c.apiRequests.Collect(ch)
	c.detailFailures.Collect(ch)
}

// Start runs the image bumper PR polling loop until ctx is canceled.
func (c *Collector) Start(ctx context.Context) {
	defer utilruntime.HandleCrash()

	settings := c.config.ImageBumperPRs
	interval := settings.GetInterval()
	c.logger.Info(
		"Starting image bumper PR collection",
		"interval", interval,
		"repository", settings.Repository.Org+"/"+settings.Repository.Name,
		"authorLogin", settings.AuthorLogin,
		"branchPrefix", settings.BranchPrefix,
	)

	c.collect(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.logger.Info("Stopping image bumper PR collection")
			return
		case <-ticker.C:
			c.collect(ctx)
		}
	}
}

// collect runs one bounded collection cycle and logs failures.
func (c *Collector) collect(parentCtx context.Context) {
	ctx, cancel := context.WithTimeout(parentCtx, c.config.GetTimeout())
	defer cancel()

	if err := c.collectOnce(ctx); err != nil {
		c.logger.Error("Failed to collect image bumper PRs", "error", err)
	}
}

// collectOnce lists open image-bumper PRs and publishes membership and creation
// timestamps as soon as that list is complete. A failed detail lookup for one PR
// only degrades that PR's blocker to unknown; it is counted under
// image_bumper_prs_detail_failures_total and does not stop tracking the other PRs.
func (c *Collector) collectOnce(ctx context.Context) error {
	// Capture the observation timestamp before listing open PRs so slow detail
	// lookups across the 24h boundary cannot advance last_success past the time
	// the PR was confirmed open.
	observedAt := c.now().UTC()
	seenURLs := sets.New[string]()
	matched, err := c.listMatchedPullRequests(ctx, seenURLs)
	if err != nil {
		c.mu.Lock()
		c.collectionSuccess = 0
		c.mu.Unlock()
		return fmt.Errorf("list open pull requests: %w", err)
	}

	// A single PR's lookup must not consume the whole poll deadline and
	// starve every other PR's blocker. Each lookup gets a bounded share of
	// what is left before it starts; lookups that timed out are retried once
	// at the end of the poll when there is spare budget.
	res := make([]struct {
		pr       pullRequest
		blocker  string
		failure  string
		timedOut bool
	}, len(matched))
	deadline := c.now().Add(c.config.GetTimeout())
	if d, ok := ctx.Deadline(); ok {
		deadline = d
	}
	perLookupShare := func(remaining int) time.Duration {
		share := time.Until(deadline) / time.Duration(remaining)
		if share <= 0 || share > c.config.GetTimeout() {
			return c.config.GetTimeout()
		}
		return share
	}
	classifyOne := func(i, remaining int) {
		lookupCtx, cancel := context.WithTimeout(ctx, perLookupShare(remaining))
		blocker, failure := c.classifyPRBlocker(lookupCtx, matched[i], seenURLs)
		timedOut := failure != "" && lookupCtx.Err() == context.DeadlineExceeded && blocker == blockerUnknown
		cancel()
		res[i].pr = matched[i]
		res[i].blocker = blocker
		res[i].failure = failure
		res[i].timedOut = timedOut
	}
	for i := range matched {
		classifyOne(i, len(matched)-i)
	}
	retrying := 0
	for i := range res {
		if res[i].timedOut {
			retrying++
		}
	}
	for i := range res {
		if !res[i].timedOut {
			continue
		}
		// Retry the timed-out lookup once after every PR had a turn, sharing
		// whatever budget remains across the retries that do not yet have a turn.
		select {
		case <-ctx.Done():
		default:
			classifyOne(i, retrying)
		}
		retrying--
	}
	next := make(map[int]prState, len(matched))
	var detailFailures []string
	for i := range res {
		pr := res[i].pr
		blocker := res[i].blocker
		failure := res[i].failure
		if failure != "" {
			detailFailures = append(detailFailures, strconv.Itoa(pr.Number))
			c.detailFailures.WithLabelValues(failure).Inc()
		}
		bundle := strings.TrimPrefix(pr.Head.Ref, c.config.ImageBumperPRs.BranchPrefix)
		next[pr.Number] = prState{
			number:    strconv.Itoa(pr.Number),
			bundle:    bundle,
			htmlURL:   pr.HTMLURL,
			blocker:   blocker,
			createdAt: pr.CreatedAt.UTC(),
		}
	}

	c.mu.Lock()
	for cachedURL := range c.etagCache {
		if !seenURLs.Has(cachedURL) {
			delete(c.etagCache, cachedURL)
		}
	}
	c.prs = next
	c.collectionSuccess = 1
	c.lastSuccessTimestamp = float64(observedAt.Unix())
	c.mu.Unlock()

	c.logger.Info("Collected open image bumper PRs", "openCount", len(next), "detailFailures", strings.Join(detailFailures, ","))
	return nil
}

// listMatchedPullRequests returns open PRs authored by the configured bot on a
// branch matching the configured bundle prefix.
func (c *Collector) listMatchedPullRequests(ctx context.Context, seenURLs sets.Set[string]) ([]pullRequest, error) {
	settings := c.config.ImageBumperPRs
	nextURL := fmt.Sprintf(
		"%s/repos/%s/%s/pulls?state=open&per_page=%d",
		settings.GetBaseURL(),
		url.PathEscape(settings.Repository.Org),
		url.PathEscape(settings.Repository.Name),
		perPage,
	)

	var matched []pullRequest
	for page := 0; page < maxPages && nextURL != ""; page++ {
		body, linkHeader, err := c.fetchCached(ctx, nextURL, seenURLs)
		if err != nil {
			return nil, err
		}
		var pulls []pullRequest
		if err := json.Unmarshal(body, &pulls); err != nil {
			return nil, fmt.Errorf("decode open pull requests: %w", err)
		}
		for _, pr := range pulls {
			if !strings.EqualFold(pr.User.Login, settings.AuthorLogin) {
				continue
			}
			if !strings.HasPrefix(pr.Head.Ref, settings.BranchPrefix) {
				continue
			}
			bundle := strings.TrimPrefix(pr.Head.Ref, settings.BranchPrefix)
			if bundle == "" {
				continue
			}
			if pr.Number <= 0 || pr.CreatedAt.IsZero() || strings.TrimSpace(pr.HTMLURL) == "" {
				return nil, fmt.Errorf("open image bumper pull request %d has an unexpected shape", pr.Number)
			}
			matched = append(matched, pr)
		}
		nextURL = nextPageURL(linkHeader)
	}
	if nextURL != "" {
		return nil, fmt.Errorf("open pull request list exceeded %d pages", maxPages)
	}
	return matched, nil
}

// classifyPRBlocker fetches PR mergeability and commit CI state to report why
// an open proposal is blocked. The returned failure class names the lookup
// that failed ("detail", "head", "status", "check_run") for metrics; an empty
// failure class means the verdict is final from GitHub's point of view, even
// when it is unknown because mergeability is still pending. The
// detail response is authoritative for labels (the list response is the
// fallback); a do-not-merge/* label reports hold, the CI lookups are skipped
// because the verdict cannot change, and both of this repository's main merge
// queries exclude PRs carrying the hold, work-in-progress, or
// invalid-owners-file labels, so a held PR cannot be merged.
func (c *Collector) classifyPRBlocker(ctx context.Context, pr pullRequest, seenURLs sets.Set[string]) (string, string) {
	listLabels := labelSet(pr.Labels)

	detailed, err := c.fetchPullRequestDetail(ctx, pr.Number, seenURLs)
	if err != nil {
		c.logger.Warn("Failed to fetch image bumper PR details", "pr", pr.Number, "error", err)
		if hasDoNotMergeLabel(listLabels) {
			return blockerHold, "detail"
		}
		return blockerUnknown, "detail"
	}
	// The detail response is fresher than the list response; use its labels
	// when it succeeds, falling back to the list response only when it does not.
	labels := labelSet(detailed.Labels)
	if hasMergeConflict(detailed) {
		return blockerConflict, ""
	}
	if hasDoNotMergeLabel(labels) {
		// A confirmed hold decides the verdict; the CI lookups cannot change it.
		return blockerHold, ""
	}
	mergeability := classifyMergeability(detailed)

	headSHA := strings.TrimSpace(detailed.Head.SHA)
	if headSHA == "" {
		headSHA = strings.TrimSpace(pr.Head.SHA)
	}
	if headSHA == "" {
		return blockerUnknown, "head"
	}

	statuses, err := c.fetchCommitStatuses(ctx, headSHA, seenURLs)
	if err != nil {
		c.logger.Warn("Failed to fetch image bumper PR commit statuses", "pr", pr.Number, "head", headSHA, "error", err)
		return blockerUnknown, "status"
	}
	checks, err := c.fetchCheckRuns(ctx, headSHA, seenURLs)
	if err != nil {
		c.logger.Warn("Failed to fetch image bumper PR check runs", "pr", pr.Number, "head", headSHA, "error", err)
		return blockerUnknown, "check_run"
	}

	readiness := classifyPRReadiness(statuses, checks)
	// Green CI does not override a mergeability check GitHub has not
	// finished. A confirmed blocker already returned above.
	if readiness == blockerReady && mergeability == mergeabilityUnknown {
		return blockerUnknown, ""
	}
	return readiness, ""
}

// classifyPRReadiness rates the CI state of a head for this bot's merge
// policy (the Azure/ARO-HCP main Tide policy: ci/pipeline-gate plus the
// always-run required prow jobs, plus the branch-protection required-if-present
// contexts and the repository's conditional required prow jobs, plus the
// CodeQL analyses). A failing optional job (for example ci/prow/alert-gate) or
// an unknown non-required context never blocks a merge. Approval labels are
// not required by the bot's Tide query.
func classifyPRReadiness(statuses []commitStatusEntry, checks []checkRun) string {
	// Combined statuses: GitHub returns one row per posting. Select the
	// newest row per context (created_at, then id) so a stale entry cannot mask
	// a newer verdict.
	latestStatus := make(map[string]commitStatusEntry, len(statuses))
	for _, status := range statuses {
		context := strings.TrimSpace(status.Context)
		if context == "" || strings.EqualFold(context, "tide") {
			continue
		}
		current, ok := latestStatus[context]
		if !ok || current.CreatedAt.Before(status.CreatedAt) || (current.CreatedAt.Equal(status.CreatedAt) && current.ID < status.ID) {
			latestStatus[context] = status
		}
	}
	statusByContext := make(map[string]string, len(latestStatus))
	for context, status := range latestStatus {
		statusByContext[context] = tideStatusState(status.State)
	}
	// Tide deduplicates check runs per context, keeping the best state (a
	// success always wins, pending wins over failure, failure wins over an
	// expected entry). Apply the same ordering per name. The listing already
	// holds only current runs (filter=latest), so a rerun replaces its
	// predecessor rather than masking it.
	checkByName := make(map[string]checkRun, len(checks))
	for _, run := range checks {
		name := strings.TrimSpace(run.Name)
		if name == "" || strings.EqualFold(name, "tide") {
			continue
		}
		current, ok := checkByName[name]
		if !ok {
			checkByName[name] = run
			continue
		}
		if isStateBetter(checkRunStatusState(current), checkRunStatusState(run)) {
			checkByName[name] = run
		}
	}
	// Always-required contexts are obligations even when absent.
	failing := false
	pending := false
	for _, context := range sets.List(requiredAlwaysContexts) {
		status, hasStatus := statusByContext[context]
		run, hasCheck := checkByName[context]
		checkState := ""
		if hasCheck {
			checkState = checkRunStatusState(run)
		}
		switch obligationVerdict(status, hasStatus, checkState, hasCheck) {
		case verdictFailing:
			failing = true
		case verdictPending:
			pending = true
		default:
			if !hasStatus && !hasCheck {
				// Tide treats a required context that never reported as an expected
				// context that did not succeed, which is unsuccessful rather than
				// pending.
				failing = true
			}
		}
	}
	// Contexts that appear and are required when present: the branch-protection
	// required-if-present list and the repository's conditional required
	// non-optional presubmits (jobs whose triggers, matchers, or always_run flag
	// make them report only when they run). Status and check-run entries for the
	// same name are combined by preserving a known failure from either side.
	combine := func(context string) verdict {
		status, hasStatus := statusByContext[context]
		run, hasCheck := checkByName[context]
		if !hasStatus && !hasCheck {
			return verdictReady
		}
		checkState := ""
		if hasCheck {
			checkState = checkRunStatusState(run)
		}
		return obligationVerdict(status, hasStatus, checkState, hasCheck)
	}
	for context := range statusByContext {
		if requiredAlwaysContexts.Has(context) || isTideOptionalContext(context) {
			continue
		}
		if !isRequiredIfPresentContext(context) && !repoPresubmitNotOptional.Has(context) {
			continue
		}
		switch combine(context) {
		case verdictFailing:
			failing = true
		case verdictPending:
			pending = true
		}
	}
	for name := range checkByName {
		if requiredAlwaysContexts.Has(name) || isTideOptionalContext(name) {
			continue
		}
		if !isRequiredIfPresentContext(name) && !repoPresubmitNotOptional.Has(name) {
			continue
		}
		if _, ok := statusByContext[name]; ok {
			continue
		}
		switch obligationVerdict("", false, checkRunStatusState(checkByName[name]), true) {
		case verdictFailing:
			failing = true
		case verdictPending:
			pending = true
		}
	}
	if failing {
		return blockerFailingCI
	}
	if pending {
		return blockerPendingCI
	}
	return blockerReady
}

// isRequiredIfPresentContext reports whether a context is required when it
// appears. Comparison is exact (Tide uses exact set membership), trimmed of
// stray whitespace.
func isRequiredIfPresentContext(context string) bool {
	return requiredIfPresentContexts.Has(strings.TrimSpace(context))
}

// isTideOptionalContext reports whether a context is ignored by Tide (an
// optional context, or one matched by an optional regex, checked the same way
// Tide compiles it). Matching is case-sensitive; an unknown lower-case class
// such as multi-pr-* requires no case folding.
func isTideOptionalContext(context string) bool {
	context = strings.TrimSpace(context)
	if tideOptionalContexts.Has(context) {
		return true
	}
	for _, re := range tideOptionalRegexps {
		if re.MatchString(context) {
			return true
		}
	}
	return false
}

// obligationVerdict combines the selected status (empty when none) and check
// run state for one required obligation. Tide reads both sources and takes its
// verdict from the best entry per context; a known failure from either source
// is preserved rather than masked by the other side reporting success or
// pending. With no status and no check run there is nothing to fail, so the
// caller decides (always-required contexts treat absence as failing).
func obligationVerdict(status string, hasStatus bool, check string, hasCheck bool) verdict {
	if !hasStatus && !hasCheck {
		return verdictReady
	}
	failing := false
	pending := false
	if hasStatus {
		switch tideStatusState(status) {
		case "success":
		case "failure", "error":
			failing = true
		default:
			pending = true
		}
	}
	if hasCheck {
		switch check {
		case "success":
		case "pending":
			pending = true
		default:
			failing = true
		}
	}
	switch {
	case failing:
		return verdictFailing
	case pending:
		return verdictPending
	default:
		return verdictReady
	}
}

// tideStatusState normalizes a commit status state: only success is green,
// failure and error are failing, everything else (including expected and
// pending) counts as pending.
func tideStatusState(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "success":
		return "success"
	case "failure", "error":
		return "failure"
	default:
		return "pending"
	}
}

// checkRunStatusState applies Tide's check-run-to-context mapping. A completed
// run succeeds only for a success, neutral, or skipped conclusion; any other
// conclusion (or a stale/missing conclusion) is a failure. An in-flight run is
// pending.
func checkRunStatusState(run checkRun) string {
	if strings.EqualFold(strings.TrimSpace(run.Status), "completed") {
		switch strings.ToLower(strings.TrimSpace(run.Conclusion)) {
		case "success", "neutral", "skipped":
			return "success"
		default:
			return "failure"
		}
	}
	return "pending"
}

// isStateBetter measures which selected state is retained when several check
// runs report the same context: a success always wins, and a pending entry
// wins over a failure. This mirrors the reachable cases of Tide's check-run
// deduplication for the states this collector can produce (success, pending,
// failure).
func isStateBetter(previous, current string) bool {
	if current == "success" {
		return true
	}
	return current == "pending" && previous == "failure"
}

// verdict classifies one required context from its latest status and check run.
type verdict int

const (
	verdictReady verdict = iota
	verdictPending
	verdictFailing
)

// fetchPullRequestDetail retrieves mergeability and current labels for one PR.
func (c *Collector) fetchPullRequestDetail(ctx context.Context, number int, seenURLs sets.Set[string]) (pullRequest, error) {
	settings := c.config.ImageBumperPRs
	targetURL := fmt.Sprintf(
		"%s/repos/%s/%s/pulls/%d",
		settings.GetBaseURL(),
		url.PathEscape(settings.Repository.Org),
		url.PathEscape(settings.Repository.Name),
		number,
	)
	body, _, err := c.fetchCached(ctx, targetURL, seenURLs)
	if err != nil {
		return pullRequest{}, err
	}
	var pr pullRequest
	if err := json.Unmarshal(body, &pr); err != nil {
		return pullRequest{}, fmt.Errorf("decode pull request %d: %w", number, err)
	}
	return pr, nil
}

// fetchCommitStatuses retrieves all combined commit statuses for a commit SHA.
// Deduplication is by status ID because a context may report more than one
// combined-statuses entry across pages.
func (c *Collector) fetchCommitStatuses(ctx context.Context, sha string, seenURLs sets.Set[string]) ([]commitStatusEntry, error) {
	settings := c.config.ImageBumperPRs
	nextURL := fmt.Sprintf(
		"%s/repos/%s/%s/commits/%s/status?per_page=%d",
		settings.GetBaseURL(),
		url.PathEscape(settings.Repository.Org),
		url.PathEscape(settings.Repository.Name),
		url.PathEscape(sha),
		perPage,
	)

	seen := make(map[int64]commitStatusEntry)
	contexts := sets.New[string]()
	var totalCount int
	for page := 0; nextURL != ""; page++ {
		if page >= maxPages {
			return nil, fmt.Errorf("commit statuses for %s exceeded %d pages", sha, maxPages)
		}
		body, linkHeader, err := c.fetchCached(ctx, nextURL, seenURLs)
		if err != nil {
			return nil, err
		}
		var payload combinedStatusResponse
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("decode commit statuses for %s: %w", sha, err)
		}
		if page == 0 {
			totalCount = payload.TotalCount
		} else if payload.TotalCount != totalCount {
			return nil, fmt.Errorf("commit statuses for %s changed total_count across pages (%d to %d)", sha, totalCount, payload.TotalCount)
		}
		for _, status := range payload.Statuses {
			if _, ok := seen[status.ID]; ok {
				continue
			}
			seen[status.ID] = status
			if context := strings.ToLower(strings.TrimSpace(status.Context)); context != "" {
				contexts.Insert(context)
			}
		}
		nextURL = nextPageURL(linkHeader)
	}
	// GitHub's combined status returns one entry per context, but a retest
	// posted between page reads can make the post-fetch total different from
	// the total reported on page one. Every context must still be present in
	// the pages that were read; count contexts, not event IDs, because repeat
	// retesting inflates the event ID count without teaching anything about
	// coverage.
	if contexts.Len() < totalCount {
		return nil, fmt.Errorf("commit statuses for %s incomplete: got %d distinct contexts of %d", sha, contexts.Len(), totalCount)
	}
	return slices.Collect(maps.Values(seen)), nil
}

// fetchCheckRuns retrieves GitHub Actions check runs for a commit SHA.
// filter=latest restricts the listing to each name's current run, excluding
// superseded attempts; total_count is the size of that current set, not the
// number of distinct names. The collector counts distinct run IDs across
// pages (IDs are unique per run) and selects the best state per name as
// Tide does.
func (c *Collector) fetchCheckRuns(ctx context.Context, sha string, seenURLs sets.Set[string]) ([]checkRun, error) {
	settings := c.config.ImageBumperPRs
	nextURL := fmt.Sprintf(
		"%s/repos/%s/%s/commits/%s/check-runs?per_page=%d&filter=latest",
		settings.GetBaseURL(),
		url.PathEscape(settings.Repository.Org),
		url.PathEscape(settings.Repository.Name),
		url.PathEscape(sha),
		perPage,
	)

	seen := make(map[int64]checkRun)
	var totalCount int
	for page := 0; nextURL != ""; page++ {
		if page >= maxPages {
			return nil, fmt.Errorf("check runs for %s exceeded %d pages", sha, maxPages)
		}
		body, linkHeader, err := c.fetchCached(ctx, nextURL, seenURLs)
		if err != nil {
			return nil, err
		}
		var payload checkRunsResponse
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("decode check runs for %s: %w", sha, err)
		}
		if page == 0 {
			totalCount = payload.TotalCount
		} else if payload.TotalCount != totalCount {
			return nil, fmt.Errorf("check runs for %s changed total_count across pages (%d to %d)", sha, totalCount, payload.TotalCount)
		}
		for _, run := range payload.CheckRuns {
			existing, ok := seen[run.ID]
			if !ok || shouldReplaceCheckRun(existing, run) {
				seen[run.ID] = run
			}
		}
		nextURL = nextPageURL(linkHeader)
	}
	if len(seen) != totalCount {
		return nil, fmt.Errorf("check runs for %s incomplete or inconsistent: got %d distinct check runs of %d", sha, len(seen), totalCount)
	}
	return slices.Collect(maps.Values(seen)), nil
}

// shouldReplaceCheckRun reports whether incoming is a fresher snapshot of the
// same check run ID than existing, so overlapping pagination pages pick up a
// newly completed run without letting an older cached page overwrite it.
func shouldReplaceCheckRun(existing, incoming checkRun) bool {
	existingRank := checkRunLifecycleRank(existing)
	incomingRank := checkRunLifecycleRank(incoming)
	if incomingRank != existingRank {
		return incomingRank > existingRank
	}
	return existing.CompletedAt.Before(incoming.CompletedAt)
}

// checkRunLifecycleRank orders check-run states monotonically from queued
// through in-progress to completed with a conclusion.
func checkRunLifecycleRank(run checkRun) int {
	switch strings.ToLower(strings.TrimSpace(run.Status)) {
	case "completed":
		if strings.TrimSpace(run.Conclusion) != "" {
			return 3
		}
		return 2
	case "in_progress":
		return 1
	default:
		return 0
	}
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
	cached, hasCached := c.etagCache[targetURL]
	if hasCached && cached.etag != "" {
		// A cached non-terminal page (full page with no rel="next") is refetched
		// unconditionally so a reopened PR on the next page cannot hide behind a
		// 304.
		if cached.terminal {
			req.Header.Set("If-None-Match", cached.etag)
		}
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.apiRequests.WithLabelValues("error").Inc()
		return nil, "", fmt.Errorf("request %s: %w", targetURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && hasCached && cached.terminal {
		c.apiRequests.WithLabelValues("not_modified").Inc()
		if linkHeader := resp.Header.Get("Link"); linkHeader != "" && linkHeader != cached.linkHeader {
			cached.linkHeader = linkHeader
			c.etagCache[targetURL] = cached
		}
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

	if resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0") {
		c.apiRequests.WithLabelValues("rate_limited").Inc()
		return nil, "", fmt.Errorf("GitHub API rate limit exceeded (%d): %s", resp.StatusCode, truncateBody(body))
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		c.apiRequests.WithLabelValues("error").Inc()
		return nil, "", fmt.Errorf("GitHub API returned HTTP %d: %s", resp.StatusCode, truncateBody(body))
	}

	terminal := isTerminalPage(body, resp.Header.Get("Link"))
	c.apiRequests.WithLabelValues("ok").Inc()
	linkHeader := resp.Header.Get("Link")
	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	if etag == "" {
		delete(c.etagCache, targetURL)
		return body, linkHeader, nil
	}
	c.etagCache[targetURL] = cachedResponse{
		etag:       etag,
		linkHeader: linkHeader,
		body:       body,
		terminal:   terminal,
	}
	return body, linkHeader, nil
}

// isTerminalPage reports whether body is a complete final page. A full page with
// no Link rel="next" is terminal; a short page is terminal; anything else may not
// be the final page and must be revalidated to learn about later pages.
func isTerminalPage(body []byte, linkHeader string) bool {
	if nextPageURL(linkHeader) != "" {
		return false
	}
	for _, key := range []string{"pulls", "statuses", "check_runs"} {
		var wrapper map[string]json.RawMessage
		if err := json.Unmarshal(body, &wrapper); err == nil {
			if raw, ok := wrapper[key]; ok {
				var arr []json.RawMessage
				if err := json.Unmarshal(raw, &arr); err == nil {
					return len(arr) < perPage
				}
			}
		}
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(body, &arr); err == nil {
		return len(arr) < perPage
	}
	return true
}

// hasDoNotMergeLabel reports whether any Tide bot-missing label requires a hold.
func hasDoNotMergeLabel(labels sets.Set[string]) bool {
	for label := range labels {
		if strings.HasPrefix(label, holdLabelPrefix) {
			return true
		}
	}
	return false
}

// labelSet collects normalized lowercase label names from a pull request payload.
func labelSet(labels []pullLabel) sets.Set[string] {
	out := sets.New[string]()
	for _, l := range labels {
		name := strings.ToLower(strings.TrimSpace(l.Name))
		if name != "" {
			out.Insert(name)
		}
	}
	return out
}

// mergeabilityState classifies a pull request's GitHub-computed mergeability.
// GitHub can return mergeable: null while computing it, particularly after a
// head or base update.
type mergeabilityState int

const (
	mergeabilityUnknown mergeabilityState = iota
	mergeabilityReady
	mergeabilityConflict
)

// classifyMergeability reads the detail response. mergeable_state dirty or an
// explicit unmergeable flag is a conflict. Anything else with mergeable null is
// unknown: GitHub has not finished, so green CI must not report ready.
func classifyMergeability(pr pullRequest) mergeabilityState {
	if strings.EqualFold(strings.TrimSpace(pr.MergeableState), "dirty") {
		return mergeabilityConflict
	}
	if pr.Mergeable == nil {
		return mergeabilityUnknown
	}
	if *pr.Mergeable {
		return mergeabilityReady
	}
	return mergeabilityConflict
}

// hasMergeConflict reports whether GitHub flagged the pull request as unmergeable.
func hasMergeConflict(pr pullRequest) bool {
	return classifyMergeability(pr) == mergeabilityConflict
}

// nextPageURL extracts the rel="next" target from an RFC 8288 Link header.
// Every page is fetched unconditionally; the caller handles cache behavior.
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
