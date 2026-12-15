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
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/kustotest"
)

// KUSTO_TEST_ENDPOINT=http://127.0.0.1:18095 go test ./pkg/cirunrefs -run TestControllerKustoIntegration -v
// Runs the real schemas, mappings, discovery, visibility and outcome queries
// against the emulator, with only the queued ingestion replaced by `.ingest inline`.
func TestControllerKustoIntegration(t *testing.T) {
	db := kustotest.New(t, "ciJobOutcomes.kql", "ciRunRefs.kql")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	outcome := func(build, url, family string) map[string]any {
		return map[string]any{"buildId": build, "jobName": "job", "prowUrl": url, "family": family, "overallResult": "SUCCESS", "failed": false}
	}
	const (
		presubmitBuild = "2128006394257870848"
		batchBuild     = "2100862764498030592"
		periodicBuild  = "2128006394257870849"
		goneBuild      = "2128006394257870850"
		prefix         = "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/8300/job/"
	)
	db.IngestRows(ctx, t, "ciJobOutcomes", "ciJobOutcomesMapping",
		outcome(presubmitBuild, presubmitURL, "presubmit"),
		outcome(batchBuild, batchURL, "batch"),
		outcome(periodicBuild, periodicURL, "periodic"),
		outcome(goneBuild, prefix+goneBuild, "presubmit"))

	var fetched atomic.Int32
	gcs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetched.Add(1)
		switch r.URL.Path {
		case presubmitJob:
			_, _ = w.Write([]byte(presubmitJSON(`[{"number":8277,"sha":"96cc77413ab8b37e14cb93247941ccabac087481"}]`)))
		case batchJob:
			_, _ = w.Write([]byte(presubmitJSON(`[{"number":1,"sha":"s1"},{"number":2,"sha":"s2"}]`)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer gcs.Close()

	cfg := &config.Config{
		CIJobOutcomes: config.CIJobOutcomesConfig{ClusterURI: db.Endpoint, IngestionURI: db.Endpoint, Database: db.Name, Outcomes: config.KustoTableConfig{Table: "ciJobOutcomes", IngestionMapping: "ciJobOutcomesMapping"},
			TestNames: config.KustoTableConfig{Table: "ciTestNames"}, TestResults: config.KustoTableConfig{Table: "ciTestResults"}},
		CIFailurePatterns: config.CIFailurePatternsConfig{Results: config.KustoTableConfig{Table: "p", IngestionMapping: "m"}, Control: config.KustoTableConfig{Table: "c", IngestionMapping: "m"}},
		CIPullRequests:    config.CIPullRequestsConfig{PullRequests: config.KustoTableConfig{Table: "ciPullRequests", IngestionMapping: "ciPullRequestsMapping"}, Repository: config.ProwRepositoryConfig{Org: "Azure", Name: "ARO-HCP"}},
		CIRunRefs:         config.CIRunRefsConfig{Refs: config.KustoTableConfig{Table: "ciRunRefs", IngestionMapping: "ciRunRefsMapping"}, Interval: "20ms", CacheTTL: "1h"},
		Tenants:           []config.TenantConfig{{TenantID: "t", ClientIDKeyVaultSecretName: "c", ClientSecretKeyVaultSecretName: "s"}},
	}
	require.NoError(t, cfg.Validate())
	c := NewController(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.gcsBase = gcs.URL
	c.client = gcs.Client()
	c.retryDelay, c.sweepPoll, c.initializeDelay = 10*time.Millisecond, 20*time.Millisecond, 10*time.Millisecond
	c.initialize = func(ctx context.Context) error {
		if err := c.initializeKustoWithCredential(ctx, nil); err != nil {
			return err
		}
		c.submit = func(ctx context.Context, payload *bytes.Buffer) error {
			return db.Ingest(ctx, "ciRunRefs", "ciRunRefsMapping", payload)
		}
		return nil
	}

	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { c.Start(run); close(done) }()
	require.Eventually(t, func() bool {
		return len(db.Rows(ctx, t, `ciRunRefs | distinct buildId`)) == 3
	}, time.Minute, 100*time.Millisecond, "every presubmit and batch run gets refs rows")
	time.Sleep(500 * time.Millisecond) // a further scan must find nothing missing
	stop()
	<-done

	rows := db.Rows(ctx, t, `ciRunRefs | project buildId, refsStatus, org, repo, prNumber, sha | order by buildId asc, prNumber asc`)
	var got []string
	for _, row := range rows {
		got = append(got, row.String())
	}
	require.Len(t, rows, 4, "%v", got)
	status := map[string]string{}
	for _, row := range rows {
		build, _ := row.StringByName("buildId")
		s, _ := row.StringByName("refsStatus")
		status[build] = s
	}
	require.Equal(t, map[string]string{presubmitBuild: "present", batchBuild: "present", goneBuild: "unavailable"}, status)
	require.NotContains(t, status, periodicBuild)

	present := db.Rows(ctx, t, `ciRunRefs | where buildId == "`+presubmitBuild+`" | project org, repo, prNumber, sha`)
	require.Len(t, present, 1)
	sha, err := present[0].StringByName("sha")
	require.NoError(t, err)
	require.Equal(t, "96cc77413ab8b37e14cb93247941ccabac087481", sha)
	n, err := present[0].LongByName("prNumber")
	require.NoError(t, err)
	require.EqualValues(t, 8277, *n)

	// Each run was read once: the second scan found nothing without refs.
	require.EqualValues(t, 3, fetched.Load())
}
