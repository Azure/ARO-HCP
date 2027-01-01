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

package cipullrequests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-github/v69/github"
	"github.com/stretchr/testify/require"

	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
)

type ghPull struct {
	number   int64
	state    string
	mergedAt string // RFC3339, empty when not merged
	closedAt string // RFC3339, empty when open
	head     string
	mergeSHA string
	updated  time.Time
}

// fakeGitHub serves the repository's pull requests as GitHub's list endpoint does:
// most recently updated first, paged by per_page/page, with a Link next header.
type fakeGitHub struct {
	mu      sync.Mutex
	gate    *gate
	pulls   []ghPull
	status  int
	body    string
	headers map[string]string
	count   int
	pages   []int
	auth    string
	perPage int
}

// gate holds one response after it was rendered, so a test can overlap a slow
// request that carries older data with later ones.
type gate struct{ entered, release chan struct{} }

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	recorder := httptest.NewRecorder()
	held := g.render(recorder, r)
	if held != nil {
		close(held.entered)
		<-held.release
	}
	for name, values := range recorder.Header() {
		w.Header()[name] = values
	}
	w.WriteHeader(recorder.Code)
	_, _ = w.Write(recorder.Body.Bytes())
}

func (g *fakeGitHub) render(w http.ResponseWriter, r *http.Request) *gate {
	g.mu.Lock()
	defer g.mu.Unlock()
	held := g.gate
	g.gate = nil
	g.auth = r.Header.Get("Authorization")
	g.count++
	for name, value := range g.headers {
		w.Header().Set(name, value)
	}
	if g.status != 0 {
		w.WriteHeader(g.status)
		_, _ = w.Write([]byte(g.body))
		return held
	}
	if r.URL.Path != "/repos/Azure/ARO-HCP/pulls" || r.URL.Query().Get("state") != "all" || r.URL.Query().Get("sort") != "updated" || r.URL.Query().Get("direction") != "desc" {
		http.Error(w, "unexpected request "+r.URL.String(), http.StatusBadRequest)
		return held
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	g.pages = append(g.pages, page)
	per := g.perPage
	if per == 0 {
		per = pageSize
	}
	start, end := (page-1)*per, min(page*per, len(g.pulls))
	if end < len(g.pulls) {
		w.Header().Set("Link", fmt.Sprintf(`<http://x/repos/Azure/ARO-HCP/pulls?page=%d>; rel="next", <http://x/repos/Azure/ARO-HCP/pulls?page=9>; rel="last"`, page+1))
	}
	var out []map[string]any
	for _, p := range g.pulls[min(start, end):end] {
		var mergedAt any
		if p.mergedAt != "" {
			mergedAt = p.mergedAt
		}
		var closedAt any
		if p.closedAt != "" {
			closedAt = p.closedAt
		}
		out = append(out, map[string]any{
			"number": p.number, "state": p.state, "merge_commit_sha": p.mergeSHA, "merged_at": mergedAt, "closed_at": closedAt,
			"created_at": "2026-12-01T00:00:00Z", "updated_at": p.updated.UTC().Format(time.RFC3339),
			"head": map[string]any{"sha": p.head}, "base": map[string]any{"ref": "main"},
		})
	}
	_ = json.NewEncoder(w).Encode(out)
	return held
}

func (g *fakeGitHub) set(f func(*fakeGitHub)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f(g)
}

// requests counts every request that reached the server, answered or refused.
func (g *fakeGitHub) requests() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.count
}

func (g *fakeGitHub) requested() []int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]int(nil), g.pages...)
}

// fakeKusto holds accepted snapshots; they become visible when publish is called.
type fakeKusto struct {
	mu       sync.Mutex
	accepted []snapshotRow
	visible  []snapshotRow
	failNext error
}

func (k *fakeKusto) publish() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.visible = append([]snapshotRow(nil), k.accepted...)
}

func (k *fakeKusto) submissions() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.accepted)
}

// attach points the controller's Kusto seams at k.
func (k *fakeKusto) attach(c *Controller) {
	c.readNewest = func(_ context.Context, numbers []int64) (map[int64]snapshotRow, error) {
		k.mu.Lock()
		defer k.mu.Unlock()
		wanted := map[int64]bool{}
		for _, n := range numbers {
			wanted[n] = true
		}
		newest := map[int64]snapshotRow{}
		for _, row := range k.visible {
			if current, ok := newest[row.PRNumber]; wanted[row.PRNumber] && (!ok || !row.ObservedAt.Before(current.ObservedAt)) {
				newest[row.PRNumber] = row
			}
		}
		return newest, nil
	}
	c.submit = func(_ context.Context, payload *bytes.Buffer) error {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.failNext != nil {
			err := k.failNext
			k.failNext = nil
			return err
		}
		decoder := json.NewDecoder(payload)
		for decoder.More() {
			var row snapshotRow
			if err := decoder.Decode(&row); err != nil {
				return err
			}
			k.accepted = append(k.accepted, row)
		}
		return nil
	}
}

var epoch = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

func newController(t *testing.T, pulls ...ghPull) (*Controller, *fakeGitHub, *fakeKusto) {
	return newControllerWithToken(t, "", pulls...)
}

func newControllerWithToken(t *testing.T, token string, pulls ...ghPull) (*Controller, *fakeGitHub, *fakeKusto) {
	t.Helper()
	gh := &fakeGitHub{pulls: pulls}
	server := httptest.NewServer(gh)
	t.Cleanup(server.Close)
	cfg := &config.Config{
		CIJobOutcomes: config.CIJobOutcomesConfig{ClusterURI: "http://127.0.0.1:8080", IngestionURI: "http://127.0.0.1:8081", Database: "test", Outcomes: config.KustoTableConfig{Table: "ciJobOutcomes", IngestionMapping: "m"},
			TestNames: config.KustoTableConfig{Table: "ciTestNames"}, TestResults: config.KustoTableConfig{Table: "ciTestResults"}},
		CIFailurePatterns: config.CIFailurePatternsConfig{Results: config.KustoTableConfig{Table: "p", IngestionMapping: "m"}, Control: config.KustoTableConfig{Table: "c", IngestionMapping: "m"}},
		CIRunRefs:         config.CIRunRefsConfig{Refs: config.KustoTableConfig{Table: "ciRunRefs", IngestionMapping: "ciRunRefsMapping"}},
		CIPullRequests: config.CIPullRequestsConfig{CacheTTL: "1h", Lookback: "720h",
			Repository:   config.ProwRepositoryConfig{Org: "Azure", Name: "ARO-HCP"},
			PullRequests: config.KustoTableConfig{Table: "ciPullRequests", IngestionMapping: "ciPullRequestsMapping"}},
		Tenants: []config.TenantConfig{{TenantID: "t", ClientIDKeyVaultSecretName: "c", ClientSecretKeyVaultSecretName: "s"}},
	}
	require.NoError(t, cfg.Validate())
	c := NewController(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), func() string { return token })
	baseURL, err := url.Parse(server.URL + "/")
	require.NoError(t, err)
	c.github.BaseURL = baseURL
	c.now = func() time.Time { return epoch }
	k := &fakeKusto{}
	k.attach(c)
	return c, gh, k
}

func open(number int64, head string, updated time.Time) ghPull {
	return ghPull{number: number, state: "open", head: head, updated: updated, mergeSHA: "test-merge-" + head}
}

func TestListedFieldsMapToSnapshots(t *testing.T) {
	c, _, k := newController(t,
		ghPull{number: 3, state: "closed", mergedAt: "2026-12-02T09:07:31Z", head: "96cc7741", mergeSHA: "mergecommit", updated: epoch},
		open(2, "c3c1f1e8", epoch.Add(-time.Hour)),
		ghPull{number: 1, state: "closed", head: "dead", mergeSHA: "abandoned-test-merge", updated: epoch.Add(-2 * time.Hour)})
	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, 3, k.submissions())
	byNumber := map[int64]snapshotRow{}
	for _, row := range k.accepted {
		byNumber[row.PRNumber] = row
	}
	merged := byNumber[3]
	require.NotNil(t, merged.MergedAt, "a merge is recorded by its merged_at, as GitHub's list reports it")
	require.Equal(t, "closed", merged.State)
	require.Equal(t, "mergecommit", merged.MergeCommitSHA)
	require.Equal(t, "96cc7741", merged.HeadSHA)
	require.Equal(t, "azure", merged.Org)
	require.Equal(t, "aro-hcp", merged.Repo)
	require.Equal(t, "main", merged.BaseRef)
	require.Equal(t, epoch, merged.ObservedAt)
	opened := byNumber[2]
	require.Nil(t, opened.MergedAt)
	require.Equal(t, "open", opened.State)
	require.Empty(t, opened.MergeCommitSHA, "an open pull request's merge_commit_sha is a moving test merge")
	abandoned := byNumber[1]
	require.Nil(t, abandoned.MergedAt)
	require.Equal(t, "closed", abandoned.State)
	require.Empty(t, abandoned.MergeCommitSHA)
}

func manyPulls(n int, updated time.Time) []ghPull {
	var pulls []ghPull
	for i := range n {
		pulls = append(pulls, open(int64(n-i), fmt.Sprintf("head%d", n-i), updated.Add(-time.Duration(i)*time.Minute)))
	}
	return pulls
}

func TestRequestVolumeIsPagesNotPullRequests(t *testing.T) {
	c, gh, k := newController(t, manyPulls(250, epoch)...)

	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, []int{1}, gh.requested(), "the head pass reads only the newest page")
	require.Equal(t, 100, k.submissions())

	require.NoError(t, c.sweep(t.Context()))
	require.Equal(t, []int{1, 1, 2, 3}, gh.requested(), "a sweep of 250 pull requests is 3 requests")
	require.Equal(t, 250, k.submissions())

	// Everything visible and unchanged: a later sweep reads the same 3 pages and writes nothing.
	k.publish()
	require.NoError(t, c.sweep(t.Context()))
	require.Equal(t, []int{1, 1, 2, 3, 1, 2, 3}, gh.requested())
	require.Equal(t, 250, k.submissions())
}

func TestSweepStopsAtTheLookback(t *testing.T) {
	old := epoch.Add(-40 * 24 * time.Hour) // beyond the 30-day lookback
	pulls := manyPulls(100, epoch)
	for i := range 100 {
		pulls = append(pulls, open(int64(1000+i), "old", old.Add(-time.Duration(i)*time.Minute)))
	}
	pulls = append(pulls, open(5000, "ancient", old.Add(-time.Hour)))
	c, gh, _ := newController(t, pulls...)
	require.NoError(t, c.sweep(t.Context()))
	require.Equal(t, []int{1, 2}, gh.requested(), "page 2 reaches pull requests older than the lookback, so page 3 is not read")
}

func TestSnapshotsFollowThePullRequestLifecycle(t *testing.T) {
	c, gh, k := newController(t, open(8277, "c3c1f1e8", epoch))
	pass := func() {
		t.Helper()
		require.NoError(t, c.scanHead(t.Context()))
		k.publish()
	}
	pass()
	require.Equal(t, 1, k.submissions())

	// A comment bumps updated_at only: no new row.
	gh.set(func(g *fakeGitHub) { g.pulls[0].updated = epoch.Add(time.Hour) })
	pass()
	require.Equal(t, 1, k.submissions())

	// A push changes the head.
	gh.set(func(g *fakeGitHub) { g.pulls[0].head = "96cc7741" })
	pass()
	require.Equal(t, 2, k.submissions())
	require.Equal(t, "96cc7741", k.accepted[1].HeadSHA)

	// The merge is observed after the run finished.
	gh.set(func(g *fakeGitHub) {
		g.pulls[0].state, g.pulls[0].mergedAt, g.pulls[0].mergeSHA = "closed", "2026-12-02T09:07:31Z", "mergecommit"
	})
	pass()
	require.Equal(t, 3, k.submissions())
	require.NotNil(t, k.accepted[2].MergedAt)
	require.Equal(t, "mergecommit", k.accepted[2].MergeCommitSHA)
}

func TestReopenedPullRequestIsNotHiddenByAnOlderIdenticalSnapshot(t *testing.T) {
	c, gh, k := newController(t, open(8277, "c3c1f1e8", epoch))
	now := epoch
	c.now = func() time.Time { return now }
	// open, close, reopen, close again: each transition is visible before the
	// next poll and well within the cache TTL.
	var written []string
	for _, state := range []string{"open", "closed", "open", "closed"} {
		gh.set(func(g *fakeGitHub) { g.pulls[0].state = state })
		now = now.Add(5 * time.Minute)
		require.NoError(t, c.scanHead(t.Context()))
		k.publish()
	}
	for _, row := range k.accepted {
		written = append(written, row.State)
	}
	require.Equal(t, []string{"open", "closed", "open", "closed"}, written,
		"a state matching an older row but not the newest is written again, including a repeated transition")
}

// TestOverlappingPassesDoNotSubmitStaleDataLater: the head pass reads "open",
// the pull request then merges, and a sweep starts while the head pass is still
// working. Whatever order the two finish in, the newest observedAt must be the merge.
func TestOverlappingPassesDoNotSubmitStaleDataLater(t *testing.T) {
	c, gh, k := newController(t, open(8277, "c3c1f1e8", epoch))
	var ticks atomic.Int64
	c.now = func() time.Time { return epoch.Add(time.Duration(ticks.Add(1)) * time.Second) }

	held := &gate{entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(held.release) }) }
	t.Cleanup(release) // a failed assertion must not leave the request blocked and the server open
	gh.set(func(g *fakeGitHub) { g.gate = held })
	head := make(chan error, 1)
	go func() { head <- c.scanHead(t.Context()) }()
	<-held.entered // the head pass holds the open response

	gh.set(func(g *fakeGitHub) {
		g.pulls[0].state, g.pulls[0].mergedAt, g.pulls[0].mergeSHA = "closed", "2026-12-02T09:07:31Z", "mergecommit"
	})
	sweep := make(chan error, 1)
	go func() { sweep <- c.sweep(t.Context()) }()
	require.Never(t, func() bool { return gh.requests() > 1 }, 300*time.Millisecond, 10*time.Millisecond,
		"a second pass must not read GitHub while the first one is still reconciling its response")

	release()
	require.NoError(t, <-head)
	require.NoError(t, <-sweep)

	newest := k.accepted[0]
	for _, row := range k.accepted {
		if row.ObservedAt.After(newest.ObservedAt) {
			newest = row
		}
	}
	require.NotNil(t, newest.MergedAt, "the snapshot with the newest observedAt is the merge")
}

// TestChangeObservedWhileASubmissionIsPendingWins: open is visible, a closure is
// submitted but not yet visible, and the pull request reopens. The reopen must be
// written with a later observedAt, so that once the closure arrives it does not
// become the newest snapshot of a pull request that GitHub reports open.
func TestChangeObservedWhileASubmissionIsPendingWins(t *testing.T) {
	c, gh, k := newController(t, open(8277, "c3c1f1e8", epoch))
	now := epoch
	c.now = func() time.Time { return now }
	poll := func(state string) {
		t.Helper()
		gh.set(func(g *fakeGitHub) { g.pulls[0].state = state })
		now = now.Add(5 * time.Minute)
		require.NoError(t, c.scanHead(t.Context()))
	}
	newest := func() snapshotRow {
		t.Helper()
		k.mu.Lock()
		defer k.mu.Unlock()
		require.NotEmpty(t, k.visible)
		n := k.visible[0]
		for _, row := range k.visible {
			if row.ObservedAt.After(n.ObservedAt) {
				n = row
			}
		}
		return n
	}
	poll("open")
	k.publish()
	poll("closed") // submitted, not visible yet
	poll("closed") // still pending: not written again
	require.Equal(t, 2, k.submissions())
	poll("open") // reopened before the closure is visible
	require.Equal(t, 3, k.submissions(), "the reopen is a newer observation than the pending closure")

	k.publish() // both arrive
	require.Equal(t, "open", newest().State)
	poll("open")
	require.Equal(t, 3, k.submissions(), "nothing left to correct")
}

func TestPullRequestClosingAgainBeforeTheNextPollKeepsTheLastState(t *testing.T) {
	c, gh, k := newController(t, open(8277, "c3c1f1e8", epoch))
	now := epoch
	c.now = func() time.Time { return now }
	for _, state := range []string{"open", "closed", "open", "closed", "closed"} {
		gh.set(func(g *fakeGitHub) { g.pulls[0].state = state })
		now = now.Add(5 * time.Minute)
		require.NoError(t, c.scanHead(t.Context()))
		if state == "open" && k.submissions() == 1 {
			k.publish()
		}
	}
	k.publish()
	var states []string
	for _, row := range k.accepted {
		states = append(states, row.State)
	}
	require.Equal(t, []string{"open", "closed", "open", "closed"}, states, "every observed change is written once; a repeat of the pending state is not")
	last := k.accepted[len(k.accepted)-1]
	for _, row := range k.accepted {
		require.False(t, row.ObservedAt.After(last.ObservedAt))
	}
}

// A pull request that reopens and closes again between two polls looks the same
// as before except for its closing time, which is the only thing that shows the
// second closure.
func TestClosureTimeDistinguishesTwoClosedObservations(t *testing.T) {
	closed := open(8277, "c3c1f1e8", epoch)
	closed.state, closed.closedAt = "closed", "2026-12-02T09:00:00Z"
	c, gh, k := newController(t, closed)
	now := epoch
	c.now = func() time.Time { return now }
	require.NoError(t, c.scanHead(t.Context()))
	k.publish()
	now = now.Add(5 * time.Minute)
	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, 1, k.submissions(), "the same closure is written once")

	gh.set(func(g *fakeGitHub) { g.pulls[0].closedAt = "2026-12-02T10:30:00Z" })
	now = now.Add(5 * time.Minute)
	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, 2, k.submissions(), "closed again with a later closing time is a new snapshot")
	require.Equal(t, "2026-12-02T10:30:00Z", k.accepted[1].ClosedAt.UTC().Format(time.RFC3339))
	now = now.Add(5 * time.Minute)
	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, 2, k.submissions(), "and is not written again while pending")
}

// A rate limit interrupts a sweep part way; the next window resumes at the
// limited page instead of spending its budget on pages already reconciled.
func TestInterruptedSweepResumesAtTheLimitedPage(t *testing.T) {
	c, gh, k := newController(t, manyPulls(250, epoch)...)
	list := c.listPage
	budget := 2
	c.listPage = func(ctx context.Context, page int) ([]snapshotRow, bool, error) {
		if budget == 0 {
			return nil, false, &github.RateLimitError{}
		}
		budget--
		return list(ctx, page)
	}
	require.NoError(t, c.sweep(t.Context()))
	require.Equal(t, []int{1, 2}, gh.requested(), "the budget ends before page 3")
	require.Equal(t, 200, k.submissions())

	budget = 2 // the limit reset
	require.NoError(t, c.sweep(t.Context()))
	require.Equal(t, []int{1, 2, 3}, gh.requested(), "the second window starts at page 3, not page 1")
	require.Equal(t, 250, k.submissions())

	budget = 3
	require.NoError(t, c.sweep(t.Context()))
	require.Equal(t, []int{1, 2, 3, 1, 2, 3}, gh.requested(), "a completed sweep starts over")
}

func TestAcceptedSnapshotIsNotVisibleData(t *testing.T) {
	c, gh, k := newController(t, open(8277, "c3c1f1e8", epoch))
	now := epoch
	c.now = func() time.Time { return now }

	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, 1, k.submissions())

	// Accepted but not visible: later passes wait instead of rewriting it.
	for range 3 {
		require.NoError(t, c.scanHead(t.Context()))
	}
	require.Equal(t, 1, k.submissions())

	// The submission was lost: once the cache entry expires it is written again.
	now = now.Add(2 * time.Hour)
	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, 2, k.submissions())

	// A restart empties memory and cache; visible data alone decides there is nothing to do.
	k.publish()
	restarted, _, _ := newController(t)
	restarted.github.BaseURL = c.github.BaseURL
	k.attach(restarted)
	require.NoError(t, restarted.scanHead(t.Context()))
	require.Equal(t, 2, k.submissions())
	require.NotEmpty(t, gh.requested())
}

func TestFailedSubmissionIsNotCachedAndRetries(t *testing.T) {
	c, _, k := newController(t, open(8277, "c3c1f1e8", epoch))
	k.failNext = fmt.Errorf("ingestion down")
	require.ErrorContains(t, c.scanHead(t.Context()), "ingestion down")
	require.Zero(t, k.submissions())

	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, 1, k.submissions())
}

func TestRateLimitPausesReadsWithoutFailing(t *testing.T) {
	c, gh, k := newController(t, open(8277, "c3c1f1e8", epoch))
	gh.set(func(g *fakeGitHub) {
		g.status = http.StatusForbidden
		g.headers = map[string]string{"X-RateLimit-Limit": "60", "X-RateLimit-Remaining": "0", "X-RateLimit-Reset": fmt.Sprint(time.Now().Add(20 * time.Minute).Unix())}
	})
	require.NoError(t, c.scanHead(t.Context()), "a rate limit is a wait, not a failure")
	require.Equal(t, 1, gh.requests(), "the limited request itself reached GitHub")
	require.NoError(t, c.sweep(t.Context()))
	require.Zero(t, k.submissions())

	// Paused: the client refuses locally until the limit resets, even once the server would answer.
	before := gh.requests()
	gh.set(func(g *fakeGitHub) { g.status, g.headers = 0, nil })
	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, before, gh.requests(), "nothing reaches GitHub while the limit holds")
	require.Zero(t, k.submissions())
}

func TestSecondaryRateLimitPausesReadsWithoutFailing(t *testing.T) {
	c, gh, k := newController(t, open(8277, "c3c1f1e8", epoch))
	gh.set(func(g *fakeGitHub) {
		g.status = http.StatusForbidden
		g.body = `{"message":"You have exceeded a secondary rate limit.","documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`
		g.headers = map[string]string{"Retry-After": "600"}
	})
	require.NoError(t, c.scanHead(t.Context()))
	before := gh.requests()
	gh.set(func(g *fakeGitHub) { g.status, g.body, g.headers = 0, "", nil })
	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, before, gh.requests())
	require.Zero(t, k.submissions())
}

func TestPlainForbiddenIsAFailureNotARateLimit(t *testing.T) {
	c, gh, _ := newController(t, open(1, "a", epoch))
	gh.set(func(g *fakeGitHub) { g.status = http.StatusForbidden })
	require.ErrorContains(t, c.scanHead(t.Context()), "403")
}

func TestTokenProviderIsConsultedPerRequest(t *testing.T) {
	var mu sync.Mutex
	token := "first"
	provider := func() string {
		mu.Lock()
		defer mu.Unlock()
		return token
	}
	gh := &fakeGitHub{pulls: []ghPull{open(1, "a", epoch)}}
	server := httptest.NewServer(gh)
	t.Cleanup(server.Close)
	cfg := &config.Config{
		CIJobOutcomes: config.CIJobOutcomesConfig{ClusterURI: "http://127.0.0.1:8080", IngestionURI: "http://127.0.0.1:8081", Database: "test", Outcomes: config.KustoTableConfig{Table: "ciJobOutcomes", IngestionMapping: "m"},
			TestNames: config.KustoTableConfig{Table: "ciTestNames"}, TestResults: config.KustoTableConfig{Table: "ciTestResults"}},
		CIFailurePatterns: config.CIFailurePatternsConfig{Results: config.KustoTableConfig{Table: "p", IngestionMapping: "m"}, Control: config.KustoTableConfig{Table: "c", IngestionMapping: "m"}},
		CIRunRefs:         config.CIRunRefsConfig{Refs: config.KustoTableConfig{Table: "ciRunRefs", IngestionMapping: "ciRunRefsMapping"}},
		CIPullRequests: config.CIPullRequestsConfig{CacheTTL: "1h", Lookback: "720h",
			Repository:   config.ProwRepositoryConfig{Org: "Azure", Name: "ARO-HCP"},
			PullRequests: config.KustoTableConfig{Table: "ciPullRequests", IngestionMapping: "ciPullRequestsMapping"}},
		Tenants: []config.TenantConfig{{TenantID: "t", ClientIDKeyVaultSecretName: "c", ClientSecretKeyVaultSecretName: "s"}},
	}
	require.NoError(t, cfg.Validate())
	c := NewController(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), provider)
	baseURL, err := url.Parse(server.URL + "/")
	require.NoError(t, err)
	c.github.BaseURL = baseURL
	c.now = func() time.Time { return epoch }
	k := &fakeKusto{}
	k.attach(c)

	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, "Bearer first", gh.auth)

	mu.Lock()
	token = "second"
	mu.Unlock()
	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, "Bearer second", gh.auth, "rotated token must be used on the next request")
}

func TestTokenIsSentOnlyWhenConfigured(t *testing.T) {
	c, gh, _ := newController(t, open(1, "a", epoch))
	require.NoError(t, c.scanHead(t.Context()))
	require.Empty(t, gh.auth)

	c, gh, _ = newControllerWithToken(t, "secret", open(1, "a", epoch))
	require.NoError(t, c.scanHead(t.Context()))
	require.Equal(t, "Bearer secret", gh.auth)
}

func TestEmptyRepositoryIsNotAnError(t *testing.T) {
	c, _, k := newController(t)
	require.NoError(t, c.scanHead(t.Context()))
	require.NoError(t, c.sweep(t.Context()))
	require.Zero(t, k.submissions())
}
