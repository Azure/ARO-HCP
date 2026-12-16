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
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/submissioncache"
)

const (
	presubmitURL = "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/8277/pull-ci-Azure-ARO-HCP-main-e2e-parallel/2128006394257870848"
	batchURL     = "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/batch/pull-ci-Azure-ARO-HCP-main-e2e-parallel/2100862764498030592"
	periodicURL  = "https://prow.ci.openshift.org/view/gs/test-platform-results-public/logs/periodic-ci-x/2128006394257870849"
	presubmitJob = "/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/8277/pull-ci-Azure-ARO-HCP-main-e2e-parallel/2128006394257870848/prowjob.json"
	batchJob     = "/test-platform-results-public/pr-logs/pull/batch/pull-ci-Azure-ARO-HCP-main-e2e-parallel/2100862764498030592/prowjob.json"
)

func presubmitJSON(pulls string) string {
	return `{"spec":{"refs":{"org":"Azure","repo":"ARO-HCP","base_sha":"base","pulls":` + pulls + `}}}`
}

// fakeKusto is the visibility the controller sees: accepted rows become
// visible only when the test says so.
type fakeKusto struct {
	mu       sync.Mutex
	outcomes map[string]runOutcome
	visible  map[string]bool
	accepted []refRow
	submits  int
	failNext error
}

func newController(t *testing.T, artifacts http.Handler) (*Controller, *fakeKusto) {
	t.Helper()
	server := httptest.NewServer(artifacts)
	t.Cleanup(server.Close)
	cfg := &config.Config{
		CIJobOutcomes: config.CIJobOutcomesConfig{ClusterURI: "http://127.0.0.1:8080", IngestionURI: "http://127.0.0.1:8081", Database: "test", Outcomes: config.KustoTableConfig{Table: "ciJobOutcomes", IngestionMapping: "m"},
			TestNames: config.KustoTableConfig{Table: "ciTestNames"}, TestResults: config.KustoTableConfig{Table: "ciTestResults"}},
		CIFailurePatterns: config.CIFailurePatternsConfig{Results: config.KustoTableConfig{Table: "p", IngestionMapping: "m"}, Control: config.KustoTableConfig{Table: "c", IngestionMapping: "m"}},
		CIPullRequests:    config.CIPullRequestsConfig{PullRequests: config.KustoTableConfig{Table: "ciPullRequests", IngestionMapping: "ciPullRequestsMapping"}, Repository: config.ProwRepositoryConfig{Org: "Azure", Name: "ARO-HCP"}},
		CIRunRefs:         config.CIRunRefsConfig{Refs: config.KustoTableConfig{Table: "ciRunRefs", IngestionMapping: "ciRunRefsMapping"}, CacheTTL: "1h"},
		Tenants:           []config.TenantConfig{{TenantID: "t", ClientIDKeyVaultSecretName: "c", ClientSecretKeyVaultSecretName: "s"}},
	}
	require.NoError(t, cfg.Validate())
	c := NewController(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.gcsBase = server.URL
	c.client = server.Client()
	c.retryDelay = time.Millisecond
	k := &fakeKusto{outcomes: map[string]runOutcome{}, visible: map[string]bool{}}
	c.readRunOutcome = func(_ context.Context, build string) (runOutcome, bool, error) {
		k.mu.Lock()
		defer k.mu.Unlock()
		o, ok := k.outcomes[build]
		return o, ok, nil
	}
	c.refsVisible = func(_ context.Context, build string) (bool, error) {
		k.mu.Lock()
		defer k.mu.Unlock()
		return k.visible[build], nil
	}
	c.submit = func(_ context.Context, payload *bytes.Buffer) error {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.failNext != nil {
			err := k.failNext
			k.failNext = nil
			return err
		}
		k.submits++
		decoder := json.NewDecoder(payload)
		for decoder.More() {
			var row refRow
			if err := decoder.Decode(&row); err != nil {
				return err
			}
			k.accepted = append(k.accepted, row)
		}
		return nil
	}
	t.Cleanup(c.queue.ShutDown)
	return c, k
}

func artifactAt(routes map[string]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	})
}

func TestReconcileRecordsRefsForPresubmitAndBatchRuns(t *testing.T) {
	c, k := newController(t, artifactAt(map[string]string{
		presubmitJob: presubmitJSON(`[{"number":8277,"sha":"96cc77413ab8b37e14cb93247941ccabac087481","author":"a"}]`),
		batchJob:     presubmitJSON(`[{"number":1,"sha":"s1"},{"number":2,"sha":"s2"},{"number":2,"sha":"s2"},{"number":3,"sha":"s3"}]`),
	}))
	k.outcomes["2128006394257870848"] = runOutcome{ProwURL: presubmitURL, Family: "presubmit"}
	k.outcomes["2100862764498030592"] = runOutcome{ProwURL: batchURL, Family: "batch"}

	delay, err := c.reconcile(t.Context(), "2128006394257870848")
	require.NoError(t, err)
	require.Positive(t, delay, "an accepted submission waits for visibility")
	_, err = c.reconcile(t.Context(), "2100862764498030592")
	require.NoError(t, err)

	byBuild := map[string][]refRow{}
	for _, row := range k.accepted {
		byBuild[row.BuildID] = append(byBuild[row.BuildID], row)
	}
	single := byBuild["2128006394257870848"]
	require.Len(t, single, 1)
	require.Equal(t, "present", single[0].RefsStatus)
	require.Equal(t, "azure", single[0].Org, "stored lowercase so it joins ciPullRequests whatever Prow spelled")
	require.Equal(t, "aro-hcp", single[0].Repo)
	require.EqualValues(t, 8277, single[0].PRNumber)
	require.Equal(t, "96cc77413ab8b37e14cb93247941ccabac087481", single[0].SHA, "the tested head, not base_sha")
	batch := byBuild["2100862764498030592"]
	require.Len(t, batch, 3, "one row per distinct pull, never just the first")
	require.Equal(t, []int64{1, 2, 3}, []int64{batch[0].PRNumber, batch[1].PRNumber, batch[2].PRNumber})
	require.Equal(t, 2, k.submits, "each run's rows travel in one submission")
}

func TestReconcileRecordsMarkerForRunsWithoutUsableRefs(t *testing.T) {
	cases := map[string]struct {
		routes map[string]string
		status string
	}{
		"no pulls":          {map[string]string{presubmitJob: presubmitJSON(`[]`)}, statusNone},
		"no refs":           {map[string]string{presubmitJob: `{"spec":{}}`}, statusNone},
		"artifact expired":  {map[string]string{}, statusUnavailable},
		"malformed":         {map[string]string{presubmitJob: `{`}, statusUnavailable},
		"pull without sha":  {map[string]string{presubmitJob: presubmitJSON(`[{"number":5,"sha":""}]`)}, statusUnavailable},
		"pull without repo": {map[string]string{presubmitJob: `{"spec":{"refs":{"pulls":[{"number":5,"sha":"x"}]}}}`}, statusUnavailable},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, k := newController(t, artifactAt(tc.routes))
			k.outcomes["2128006394257870848"] = runOutcome{ProwURL: presubmitURL, Family: "presubmit"}
			_, err := c.reconcile(t.Context(), "2128006394257870848")
			require.NoError(t, err)
			require.Len(t, k.accepted, 1)
			row := k.accepted[0]
			require.Equal(t, tc.status, row.RefsStatus)
			require.Empty(t, row.Org+row.Repo+row.SHA)
			require.Zero(t, row.PRNumber)
		})
	}
}

// The outcome can be visible before Prow has uploaded prowjob.json, and a
// marker is terminal, so a recently finished run is retried, not marked.
func TestMissingArtifactOfARecentRunIsRetriedUntilItAppears(t *testing.T) {
	var gets int
	available := false
	c, k := newController(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets++
		if !available {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(presubmitJSON(`[{"number":8277,"sha":"96cc774"}]`)))
	}))
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	k.outcomes["2128006394257870848"] = runOutcome{ProwURL: presubmitURL, Family: "presubmit", FinishedAt: now.Add(-time.Minute)}

	delay, err := c.reconcile(t.Context(), "2128006394257870848")
	require.NoError(t, err)
	require.Positive(t, delay, "a retry is scheduled")
	require.Empty(t, k.accepted, "no terminal marker for a run that just finished")

	available = true
	now = now.Add(2 * time.Minute)
	_, err = c.reconcile(t.Context(), "2128006394257870848")
	require.NoError(t, err)
	require.Equal(t, 2, gets)
	require.Len(t, k.accepted, 1)
	require.Equal(t, "present", k.accepted[0].RefsStatus)
}

func TestMissingArtifactOfAnOldRunGetsTheUnavailableMarker(t *testing.T) {
	c, k := newController(t, artifactAt(map[string]string{}))
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	k.outcomes["2128006394257870848"] = runOutcome{ProwURL: presubmitURL, Family: "presubmit", FinishedAt: now.Add(-missingArtifactGrace - time.Minute)}
	_, err := c.reconcile(t.Context(), "2128006394257870848")
	require.NoError(t, err)
	require.Len(t, k.accepted, 1)
	require.Equal(t, statusUnavailable, k.accepted[0].RefsStatus)
}

func TestReconcileNeverFetchesPeriodicRuns(t *testing.T) {
	var requests int
	c, k := newController(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	k.outcomes["2128006394257870849"] = runOutcome{ProwURL: periodicURL, Family: "periodic"}
	delay, err := c.reconcile(t.Context(), "2128006394257870849")
	require.NoError(t, err)
	require.Zero(t, delay)
	require.Zero(t, requests)
	require.Empty(t, k.accepted)
}

func TestReconcileTransientFailuresWriteNothingAndRetry(t *testing.T) {
	status := http.StatusInternalServerError
	c, k := newController(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		_, _ = w.Write([]byte(presubmitJSON(`[{"number":8277,"sha":"abc"}]`)))
	}))
	k.outcomes["2128006394257870848"] = runOutcome{ProwURL: presubmitURL, Family: "presubmit"}
	_, err := c.reconcile(t.Context(), "2128006394257870848")
	require.Error(t, err)
	require.Empty(t, k.accepted, "a server error is not a permanent unknown")

	status = http.StatusOK
	k.failNext = errors.New("ingestion down")
	_, err = c.reconcile(t.Context(), "2128006394257870848")
	require.ErrorContains(t, err, "ingestion down")
	_, cached := c.batches.Get("2128006394257870848")
	require.False(t, cached, "only a successful submission is cached")

	_, err = c.reconcile(t.Context(), "2128006394257870848")
	require.NoError(t, err)
	require.Len(t, k.accepted, 1)
}

func TestAcceptedSubmissionIsNotVisibleData(t *testing.T) {
	var fetches int
	c, k := newController(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		_, _ = w.Write([]byte(presubmitJSON(`[{"number":8277,"sha":"abc"}]`)))
	}))
	k.outcomes["2128006394257870848"] = runOutcome{ProwURL: presubmitURL, Family: "presubmit"}
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }

	_, err := c.reconcile(t.Context(), "2128006394257870848")
	require.NoError(t, err)
	require.Equal(t, 1, k.submits)

	// Still invisible: the cache suppresses a second write and a second fetch.
	delay, err := c.reconcile(t.Context(), "2128006394257870848")
	require.NoError(t, err)
	require.Positive(t, delay)
	require.Equal(t, 1, k.submits)
	require.Equal(t, 1, fetches)

	// The submission was lost: after the cache entry expires it is written again.
	now = now.Add(2 * time.Hour)
	_, err = c.reconcile(t.Context(), "2128006394257870848")
	require.NoError(t, err)
	require.Equal(t, 2, k.submits)

	// Once visible (also after a restart, which empties the cache) nothing is written.
	k.visible["2128006394257870848"] = true
	c.batches = submissioncache.New[string, struct{}](c.config.CIRunRefs.GetCacheSize(), c.config.CIRunRefs.GetCacheTTL(), func() time.Time { return c.now() })
	delay, err = c.reconcile(t.Context(), "2128006394257870848")
	require.NoError(t, err)
	require.Zero(t, delay)
	require.Equal(t, 2, k.submits)
	require.Equal(t, 2, fetches)
}

// TestStartDiscoversEveryRunRetriesAndSettles drives the whole loop through
// the seams: initialization that fails twice, a panicking reconcile, refs that
// only become visible some time after they are accepted, and more runs than the
// newest-build poll returns, so the history sweep has to page past the head.
func TestStartDiscoversEveryRunRetriesAndSettles(t *testing.T) {
	previous := utilruntime.ReallyCrash
	utilruntime.ReallyCrash = false
	t.Cleanup(func() { utilruntime.ReallyCrash = previous })

	const runs = headPageSize + discoveryPageSize/2
	c, k := newController(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(presubmitJSON(`[{"number":8277,"sha":"abc"}]`)))
	}))
	c.config.CIRunRefs.Interval = "20ms"
	c.maxRetryDelay, c.sweepPoll, c.initializeDelay = 2*time.Millisecond, time.Millisecond, time.Millisecond
	builds := make([]string, runs) // newest first
	for i := range builds {
		builds[i] = fmt.Sprintf("%019d", runs-i)
		k.outcomes[builds[i]] = runOutcome{ProwURL: presubmitURL, Family: "presubmit"}
	}
	var mu sync.Mutex
	submitted, polls := map[string]bool{}, map[string]int{}
	c.readBuildIDs = func(_ context.Context, before string, limit int) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		var page []string
		for _, build := range builds {
			if !submitted[build] && (before == "" || build < before) {
				page = append(page, build)
			}
		}
		return page[:min(limit, len(page))], nil
	}
	// A build's refs become visible on its third poll after acceptance.
	c.refsVisible = func(_ context.Context, build string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if !submitted[build] {
			return false, nil
		}
		polls[build]++
		return polls[build] >= 3, nil
	}
	accept := c.submit
	c.submit = func(ctx context.Context, payload *bytes.Buffer) error {
		var row refRow
		require.NoError(t, json.Unmarshal(payload.Bytes()[:bytes.IndexByte(payload.Bytes(), '\n')], &row))
		if err := accept(ctx, payload); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		submitted[row.BuildID] = true
		return nil
	}
	panicked := false
	read := c.readRunOutcome
	c.readRunOutcome = func(ctx context.Context, build string) (runOutcome, bool, error) {
		mu.Lock()
		first := !panicked
		panicked = true
		mu.Unlock()
		if first {
			panic("boom")
		}
		return read(ctx, build)
	}
	attempts := 0
	c.initialize = func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		if attempts < 3 {
			return errors.New("schema not deployed")
		}
		return nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { c.Start(ctx); close(done) }()
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		settled := 0
		for _, build := range builds {
			if polls[build] >= 3 {
				settled++
			}
		}
		return settled == runs
	}, 30*time.Second, 5*time.Millisecond, "every run is submitted and revisited until its refs are visible")
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 3, attempts, "initialization is retried until it succeeds")
	require.Equal(t, runs, k.submits, "each run is written once despite the panic and the repeated discovery")
}
