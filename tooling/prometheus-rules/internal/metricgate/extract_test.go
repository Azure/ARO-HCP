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

package metricgate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMetricNames(t *testing.T) {
	for _, tc := range []struct {
		name         string
		expr         string
		want         []string
		wantWarnings int
		wantErr      bool
	}{
		{name: "plain selector", expr: `foo`, want: []string{"foo"}},
		{name: "selector with matchers", expr: `foo{a="b", c=~"d.*"}`, want: []string{"foo"}},
		{name: "rate over range", expr: `rate(foo_total[5m])`, want: []string{"foo_total"}},
		{name: "subquery", expr: `max_over_time(foo[1h:5m])`, want: []string{"foo"}},
		{name: "offset", expr: `foo offset 5m`, want: []string{"foo"}},
		{name: "range with offset", expr: `increase(foo_total[1h] offset 1d)`, want: []string{"foo_total"}},
		{
			name: "histogram quantile",
			expr: `histogram_quantile(0.99, sum by (le) (rate(foo_bucket[5m])))`,
			want: []string{"foo_bucket"},
		},
		{
			name: "binary join with two metrics",
			expr: `sum by (cluster) (rate(errors_total[5m])) / on (cluster) group_left (region) requests_total > 0.1`,
			want: []string{"errors_total", "requests_total"},
		},
		{name: "duplicates are reported once", expr: `foo + foo * bar`, want: []string{"bar", "foo"}},
		{name: "equality __name__ matcher", expr: `{__name__="foo", job="x"}`, want: []string{"foo"}},
		{name: "regex __name__ matcher", expr: `{__name__=~"foo.*"}`, want: []string{}, wantWarnings: 1},
		{name: "negative __name__ matcher", expr: `{__name__!="foo", job="x"}`, want: []string{}, wantWarnings: 1},
		{
			name:         "regex __name__ matcher next to a named selector",
			expr:         `bar > on () group_left count({__name__=~"foo_.*"})`,
			want:         []string{"bar"},
			wantWarnings: 1,
		},
		{name: "vector literal", expr: `vector(1)`, want: []string{}},
		{name: "time function", expr: `time() - foo_timestamp_seconds > 3600`, want: []string{"foo_timestamp_seconds"}},
		{name: "absent", expr: `absent(foo{job="x"})`, want: []string{"foo"}},
		{name: "recording rule name with colons", expr: `job:foo:rate5m > 0`, want: []string{"job:foo:rate5m"}},
		{name: "string arguments are not metrics", expr: `label_replace(foo, "dst", "$1", "src", "(.*)")`, want: []string{"foo"}},
		{name: "count by rewrite", expr: `count by (cluster) (up{job="x"} == 1) == 0`, want: []string{"up"}},
		{name: "invalid PromQL", expr: `rate(foo[5m]`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names, warnings, err := MetricNames(tc.expr)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, names)
			assert.Len(t, warnings, tc.wantWarnings, "warnings: %v", warnings)
		})
	}
}

func TestParseExprNormalizesFormatting(t *testing.T) {
	format := func(expr string) string {
		t.Helper()
		parsed, err := parseExpr(expr)
		require.NoError(t, err)
		return parsed.String()
	}
	assert.Equal(t,
		format(`sum by (cluster) (rate(foo_total{job="x"}[5m])) > 0`),
		format("sum by(cluster)(\n  rate(\n    foo_total{job=\"x\"}[5m]\n  )\n)\n  > 0\n"),
		"formatting-only edits must normalize to the same expression")
	assert.NotEqual(t,
		format(`sum by (cluster) (rate(foo_total[5m])) > 0`),
		format(`sum by (cluster) (rate(foo_total[10m])) > 0`),
		"a real change must not normalize away")
}

func TestMetricStem(t *testing.T) {
	for name, want := range map[string]string{
		"foo_bucket":         "foo",
		"foo_count":          "foo",
		"foo_sum":            "foo",
		"foo_total":          "foo",
		"foo_created":        "foo",
		"foo":                "foo",
		"foo_seconds":        "foo_seconds",
		"_total":             "_total",
		"job:foo_total:sum":  "job:foo_total:sum",
		"foo_total_count":    "foo_total",
		"apiserver_requests": "apiserver_requests",
	} {
		assert.Equal(t, want, metricStem(name), name)
	}
}
