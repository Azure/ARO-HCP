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
	"io"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/kustotest"
)

// KUSTO_TEST_ENDPOINT=http://127.0.0.1:18095 go test ./pkg/cipullrequests -run TestControllerKustoIntegration -v
// Runs the real schema, mapping and newest-snapshot query against the emulator
// through the controller's own Start loop, with only the queued ingestion
// replaced by `.ingest inline`.
func TestControllerKustoIntegration(t *testing.T) {
	db := kustotest.New(t, "ciRunRefs.kql", "ciPullRequests.kql")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	now := time.Now().UTC()
	gh := &fakeGitHub{pulls: []ghPull{
		open(8300, "aaaa", now),
		open(8277, "c3c1f1e8", now.Add(-time.Hour)),
	}}
	server := httptest.NewServer(gh)
	defer server.Close()

	cfg := &config.Config{
		CIJobOutcomes:     config.CIJobOutcomesConfig{ClusterURI: db.Endpoint, IngestionURI: db.Endpoint, Database: db.Name, Outcomes: config.KustoTableConfig{Table: "ciJobOutcomes", IngestionMapping: "m"}, TestNames: config.KustoTableConfig{Table: "ciTestNames"}, TestResults: config.KustoTableConfig{Table: "ciTestResults"}},
		CIFailurePatterns: config.CIFailurePatternsConfig{Results: config.KustoTableConfig{Table: "p", IngestionMapping: "m"}, Control: config.KustoTableConfig{Table: "c", IngestionMapping: "m"}},
		CIRunRefs:         config.CIRunRefsConfig{Refs: config.KustoTableConfig{Table: "ciRunRefs", IngestionMapping: "ciRunRefsMapping"}},
		CIPullRequests: config.CIPullRequestsConfig{Interval: "100ms", SweepInterval: "300ms", CacheTTL: "1h",
			Repository:   config.ProwRepositoryConfig{Org: "Azure", Name: "ARO-HCP"},
			PullRequests: config.KustoTableConfig{Table: "ciPullRequests", IngestionMapping: "ciPullRequestsMapping"}},
		Tenants: []config.TenantConfig{{TenantID: "t", ClientIDKeyVaultSecretName: "c", ClientSecretKeyVaultSecretName: "s"}},
	}
	require.NoError(t, cfg.Validate())
	c := NewController(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	baseURL, err := url.Parse(server.URL + "/")
	require.NoError(t, err)
	c.github.BaseURL = baseURL
	c.initializeDelay = 10 * time.Millisecond
	c.initialize = func(ctx context.Context) error {
		if err := c.initializeKustoWithCredential(ctx, nil); err != nil {
			return err
		}
		c.submit = func(ctx context.Context, payload *bytes.Buffer) error {
			return db.Ingest(ctx, "ciPullRequests", "ciPullRequestsMapping", payload)
		}
		return nil
	}

	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { c.Start(run); close(done) }()
	count := func(pr int) int {
		return len(db.Rows(ctx, t, "ciPullRequests | where prNumber == "+itoa(pr)))
	}
	require.Eventually(t, func() bool { return count(8277) == 1 && count(8300) == 1 }, time.Minute, 50*time.Millisecond)

	// The pull request merges after its runs finished; the next pass records it.
	gh.set(func(g *fakeGitHub) {
		g.pulls[1].state, g.pulls[1].mergedAt, g.pulls[1].mergeSHA, g.pulls[1].updated = "closed", "2026-12-02T09:07:31Z", "mergecommit", time.Now().UTC()
		g.pulls[0], g.pulls[1] = g.pulls[1], g.pulls[0] // most recently updated first
	})
	require.Eventually(t, func() bool { return count(8277) == 2 }, time.Minute, 50*time.Millisecond)
	time.Sleep(time.Second) // further passes must not rewrite unchanged snapshots
	stop()
	<-done

	require.Equal(t, 1, count(8300), "an unchanged pull request is listed repeatedly but written once")
	require.Equal(t, 2, count(8277))
	current := db.Rows(ctx, t, `ciPullRequests | summarize arg_max(observedAt, *) by org, repo, prNumber | order by prNumber asc
| project prNumber, state, mergedAt, headSha, mergeCommitSha, baseRef`)
	require.Len(t, current, 2)
	state, _ := current[0].StringByName("state")
	mergeSHA, _ := current[0].StringByName("mergeCommitSha")
	require.Equal(t, "closed", state)
	require.Equal(t, "mergecommit", mergeSHA)
	openMerge, _ := current[1].StringByName("mergeCommitSha")
	require.Empty(t, openMerge, "an open pull request's test merge commit is not recorded")

	// The post-good question the table exists to answer: runs of the merged PR
	// that tested its final head.
	run1 := func(build, sha string, pr int64) map[string]any {
		// ci-run-refs writes the lowercase spelling whatever Prow used; the
		// snapshots come from a repository configured as Azure/ARO-HCP.
		return map[string]any{"buildId": build, "refsStatus": "present", "org": "azure", "repo": "aro-hcp", "prNumber": pr, "sha": sha, "observedAt": time.Now().UTC()}
	}
	// Build 1's rows were written twice (an ingestion retry).
	db.IngestRows(ctx, t, "ciRunRefs", "ciRunRefsMapping", run1("1", "c3c1f1e8", 8277), run1("1", "c3c1f1e8", 8277), run1("2", "c3c1f1e8", 8277), run1("3", "aaaa", 8300))
	good := db.Rows(ctx, t, `ciRunRefs | where refsStatus == "present"
| distinct buildId, org, repo, prNumber, sha
| join kind=inner (ciPullRequests | summarize arg_max(observedAt, *) by org, repo, prNumber | where isnotnull(mergedAt)) on org, repo, prNumber
| where sha == headSha | project buildId`)
	require.Len(t, good, 2, "the run-side head matches the merged head: builds 1 and 2")
}

func itoa(n int) string {
	encoded, _ := json.Marshal(n)
	return string(encoded)
}
