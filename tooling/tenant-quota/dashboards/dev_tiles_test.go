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

package dashboards

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-kusto-go/azkustodata/kql"
	azkquery "github.com/Azure/azure-kusto-go/azkustodata/query"

	"github.com/Azure/ARO-HCP/tooling/hcpctl/pkg/kusto"
	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/adxdashboard"
)

// TestDevTiles runs every tile of the dashboard on the DEV cluster with default
// parameters (read-only) and checks that the columns its configuration names
// exist, plus the lane invariants. It needs a login that can read ServiceLogs:
//
//	ADX_DEV_TILE_CHECK=1 AZURE_TOKEN_CREDENTIALS=dev go test ./dashboards -run TestDevTiles -v
//
// It never runs in CI.
func TestDevTiles(t *testing.T) {
	if os.Getenv("ADX_DEV_TILE_CHECK") != "1" {
		t.Skip("set ADX_DEV_TILE_CHECK=1 to query the DEV cluster")
	}
	spec := loadCIHealth(t)
	endpoint, err := url.Parse(spec.DataSource.ClusterURI)
	require.NoError(t, err)
	client, err := kusto.NewClient(endpoint, 5*time.Minute)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	// compose is what the dashboard evaluates: parameter lets, every base query, then the tile.
	compose := func(tileKQL string, overrides map[string]string) string {
		var b strings.Builder
		for _, p := range spec.Params {
			value := p.HarnessDefault
			if o, ok := overrides[p.VariableName]; ok {
				value = o
			}
			fmt.Fprintf(&b, "let %s = %s;\n", p.VariableName, value)
		}
		for _, q := range spec.Bases {
			fmt.Fprintf(&b, "let %s = (\n%s\n);\n", q.Name, q.Text)
		}
		return b.String() + tileKQL
	}
	run := func(t *testing.T, text string) ([]string, []azkquery.Row) {
		t.Helper()
		dataset, err := client.Query(t.Context(), spec.DataSource.Database, kql.New("").AddUnsafe(text))
		require.NoError(t, err, "query:\n%s", text)
		table, err := kusto.PrimaryTable(dataset)
		require.NoError(t, err)
		var columns []string
		for _, c := range table.Columns() {
			columns = append(columns, c.Name())
		}
		return columns, table.Rows()
	}
	checkTile := func(t *testing.T, tile adxdashboard.Tile, overrides map[string]string) {
		columns, _ := run(t, compose(tile.KQL, overrides))
		var want []string
		for _, key := range []string{"xColumn", "multiStat__labelColumn", "multiStat__valueColumn"} {
			if v, ok := tile.VisualOptions[key].(string); ok {
				want = append(want, v)
			}
		}
		for _, key := range []string{"yColumns", "seriesColumns"} {
			if list, ok := tile.VisualOptions[key].([]any); ok {
				for _, v := range list {
					want = append(want, v.(string))
				}
			}
		}
		for _, c := range tile.CrossFilter {
			want = append(want, c.Column)
		}
		for _, d := range tile.Drillthrough {
			for _, p := range d.Pairs {
				want = append(want, p.Column)
			}
		}
		for _, l := range tile.RenderLinks {
			want = append(want, l.URLColumn)
			if l.DisplayColumn != "" {
				want = append(want, l.DisplayColumn)
			}
		}
		for _, r := range tile.ColorRules {
			want = append(want, r.Column)
		}
		for _, c := range want {
			require.Contains(t, columns, c, "tile %q configures column %q", tile.ID, c)
		}
	}

	for _, page := range spec.Pages {
		for _, tile := range page.Tiles {
			if tile.VisualType != "markdownCard" {
				t.Run(page.ID+"/"+tile.ID, func(t *testing.T) { checkTile(t, tile, nil) })
			}
		}
	}

	// Test detail only shows data once a Test / step is selected: pick the most common failing one.
	t.Run("test-detail with a selected test", func(t *testing.T) {
		_, rows := run(t, compose("_failItems | summarize n = count() by testKey | top 1 by n desc | project testKey", nil))
		if len(rows) == 0 {
			t.Skip("no failing test in the default window")
		}
		key, err := rows[0].StringByIndex(0)
		require.NoError(t, err)
		for _, page := range spec.Pages {
			if page.ID != "test-detail" {
				continue
			}
			for _, tile := range page.Tiles {
				if tile.VisualType != "markdownCard" {
					checkTile(t, tile, map[string]string{"_failTest": fmt.Sprintf("dynamic([%q])", key)})
				}
			}
		}
	})

	tileKQL := func(page, id string) string {
		for _, p := range spec.Pages {
			for _, tile := range p.Tiles {
				if p.ID == page && tile.ID == id {
					return tile.KQL
				}
			}
		}
		t.Fatalf("no tile %s/%s", page, id)
		return ""
	}

	// A one-day window plots the days it touches (two at most), not a week of zeros.
	t.Run("trends stay inside a short window", func(t *testing.T) {
		_, rows := run(t, compose("_failures | where isnotempty(key) | summarize n = count() by key | top 1 by n desc | project key", nil))
		if len(rows) == 0 {
			t.Skip("no failure pattern in the default window")
		}
		pattern, err := rows[0].StringByIndex(0)
		require.NoError(t, err)
		_, rows = run(t, compose("_failItems | summarize n = count() by testKey | top 1 by n desc | project testKey", nil))
		require.NotEmpty(t, rows)
		testKey, err := rows[0].StringByIndex(0)
		require.NoError(t, err)
		short := map[string]string{"_startTime": "ago(1d)", "_pattern": fmt.Sprintf("%q", pattern), "_failTest": fmt.Sprintf("dynamic([%q])", testKey)}
		for _, id := range []string{"failure-patterns/trend", "test-detail/trend"} {
			page, tile, _ := strings.Cut(id, "/")
			_, days := run(t, compose(tileKQL(page, tile), short))
			require.NotEmpty(t, days, id)
			require.LessOrEqual(t, len(days), 2, id)
		}
	})

	// A range ending at midnight has no row for the day that starts at its end.
	t.Run("daily outcomes do not add a day after a midnight end", func(t *testing.T) {
		_, rows := run(t, compose(tileKQL("overview", "daily-outcomes"), map[string]string{
			"_startTime": "datetime(2026-11-24)", "_endTime": "datetime(2026-11-25)",
		}))
		require.Len(t, rows, 1)
	})

	// The failures of one run come out rp-provision, e2e, observability, rp-upgrade (union does not keep order unless numbered).
	t.Run("run failures keep their order", func(t *testing.T) {
		_, rows := run(t, compose("_failures | summarize n = count(), at = min(runStartedAt) by buildId | where n > 1 | top 1 by n desc | project buildId, day = tostring(startofday(at))", nil))
		if len(rows) == 0 {
			t.Skip("no run with several failures in the default window")
		}
		buildID, err := rows[0].StringByIndex(0)
		require.NoError(t, err)
		day, err := rows[0].StringByIndex(1)
		require.NoError(t, err)
		columns, failures := run(t, compose(tileKQL("run-log", "run-failures"), map[string]string{"_runId": fmt.Sprintf("%q", buildID), "_day": fmt.Sprintf("datetime(%s)", day)}))
		at := indexOf(columns, "Failed at")
		require.GreaterOrEqual(t, at, 0)
		rank := map[string]int{"rp-provision": 0, "e2e": 1, "observability": 2, "rp-upgrade": 3}
		last := -1
		for _, row := range failures {
			source, err := row.StringByIndex(at)
			require.NoError(t, err)
			require.GreaterOrEqual(t, rank[source], last, "run %s: %s after a later source", buildID, source)
			last = rank[source]
		}
	})

	t.Run("lanes partition the runs", func(t *testing.T) {
		text, err := os.ReadFile("ci-health/checks/lane-invariants.kql")
		require.NoError(t, err)
		columns, rows := run(t, compose(string(text), nil))
		require.Len(t, rows, 1)
		require.Equal(t, []bool{true, true}, boolColumns(t, rows[0], columns, "partitionOk", "laneMatchesRunFailed"))
	})

	t.Run("previous-window helper agrees with _runs", func(t *testing.T) {
		text, err := os.ReadFile("ci-health/checks/prev-window.kql")
		require.NoError(t, err)
		check := strings.ReplaceAll(string(text), "{{DATA_FLOOR}}", spec.DataFloor)
		_, jobRows := run(t, compose("_runsPool | summarize n = count() by jobName | top 1 by n desc | project jobName", nil))
		require.Len(t, jobRows, 1)
		job, err := jobRows[0].StringByIndex(0)
		require.NoError(t, err)
		for name, overrides := range map[string]map[string]string{
			"defaults":         nil,
			"presubmit family": {"_family": `dynamic(["presubmit"])`},
			"gating family":    {"_family": `dynamic(["gating"])`},
			"one job":          {"_job": fmt.Sprintf("dynamic([%q])", job)},
			"dev environment":  {"_env": `dynamic(["dev"])`},
		} {
			t.Run(name, func(t *testing.T) {
				columns, rows := run(t, compose(check, overrides))
				require.Len(t, rows, 1)
				require.Equal(t, []bool{true, true}, boolColumns(t, rows[0], columns, "matchN", "matchS"))
			})
		}
	})
}

func boolColumns(t *testing.T, row azkquery.Row, columns []string, names ...string) []bool {
	t.Helper()
	var out []bool
	for _, name := range names {
		i := indexOf(columns, name)
		require.GreaterOrEqual(t, i, 0, "column %s", name)
		v, err := row.BoolByIndex(i)
		require.NoError(t, err)
		require.NotNil(t, v, "column %s is null", name)
		out = append(out, *v)
	}
	return out
}

func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return -1
}
