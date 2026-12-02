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
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func gatedNames(report *Report) []string {
	var names []string
	for _, g := range report.Gated {
		names = append(names, g.Group+"/"+g.Alert)
	}
	return names
}

func violationSummaries(report *Report) []string {
	var out []string
	for _, v := range report.Violations {
		out = append(out, v.Alert+": "+v.Metric+" ["+string(v.Classification)+"]")
	}
	return out
}

func TestEvaluateChangeDetection(t *testing.T) {
	const (
		config    = "observability/alerts-a.yaml"
		fileA     = "observability/alerts/a-prometheusRule.yaml"
		fileB     = "observability/alerts/b-prometheusRule.yaml"
		existing  = `sum by (cluster) (rate(foo_total{job="x"}[5m])) > 0`
		reformat  = "sum by(cluster)(\n  rate(foo_total{job=\"x\"}[5m])\n) > 0"
		toDelete  = `bar > 1`
		newRuleB1 = `foo_total > 10`
		newRuleB2 = `bar < 0`
	)
	baseRules := []testRule{
		{alert: "Existing", expr: existing, forDuration: "5m", severity: "3", summary: "Foo"},
		{alert: "ToDelete", expr: toDelete},
	}
	fileBContent := promRuleYAML(testGroup{name: "b", rules: []testRule{
		{alert: "NewFileAlert1", expr: newRuleB1},
		{alert: "NewFileAlert2", expr: newRuleB2},
	}})
	baseFiles := mapReader{
		config: configYAML([]string{"alerts/a-prometheusRule.yaml"}),
		fileA:  promRuleYAML(testGroup{name: "a", rules: baseRules}),
		// b exists on the base branch but no config references it.
		fileB: fileBContent,
	}

	for _, tc := range []struct {
		name      string
		headRules []testRule
		withFileB bool
		wantGated []string
	}{
		{name: "unchanged", headRules: baseRules},
		{
			name:      "new alert",
			headRules: append(append([]testRule{}, baseRules...), testRule{alert: "New", expr: `foo_total > 5`}),
			wantGated: []string{"a/New"},
		},
		{
			name:      "expression changed",
			headRules: []testRule{{alert: "Existing", expr: `sum by (cluster) (rate(foo_total{job="x"}[10m])) > 0`, forDuration: "5m", severity: "3", summary: "Foo"}, baseRules[1]},
			wantGated: []string{"a/Existing"},
		},
		{
			name:      "formatting-only expression change",
			headRules: []testRule{{alert: "Existing", expr: reformat, forDuration: "5m", severity: "3", summary: "Foo"}, baseRules[1]},
		},
		{
			name:      "annotation, label, for and severity changes",
			headRules: []testRule{{alert: "Existing", expr: existing, forDuration: "15m", severity: "2", summary: "Something else"}, baseRules[1]},
		},
		{
			name:      "renamed alert",
			headRules: []testRule{{alert: "Renamed", expr: existing}, baseRules[1]},
			wantGated: []string{"a/Renamed"},
		},
		{
			name:      "deleted alert",
			headRules: baseRules[:1],
		},
		{
			name:      "rule file that only the head config references",
			headRules: baseRules,
			withFileB: true,
			wantGated: []string{"b/NewFileAlert1", "b/NewFileAlert2"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			folders := []string{"alerts/a-prometheusRule.yaml"}
			if tc.withFileB {
				folders = append(folders, "alerts/b-prometheusRule.yaml")
			}
			headFiles := mapReader{
				config: configYAML(folders),
				fileA:  promRuleYAML(testGroup{name: "a", rules: tc.headRules}),
				fileB:  fileBContent,
			}
			lookups := &fakeLookups{}
			report, err := Evaluate(mustLoad(t, baseFiles, config), mustLoad(t, headFiles, config), nil, lookups)
			require.NoError(t, err)
			assert.Equal(t, tc.wantGated, gatedNames(report))
			assert.True(t, report.Passed(), "all metrics are known on the base branch: %v", violationSummaries(report))
			assert.Zero(t, lookups.addedCalls, "the diff is only consulted for unresolved metrics")
		})
	}
}

func TestEvaluateDuplicateAlertNames(t *testing.T) {
	const file = "observability/alerts/dup-prometheusRule.yaml"
	base := rules(
		alertRule(file, "g", "Dup", `queue_depth > 10 unless on (cluster) mode == 1`),
		alertRule(file, "g", "Dup", `queue_depth > 10 and on (cluster) mode == 1`),
	)

	t.Run("reordered variants are unchanged", func(t *testing.T) {
		head := rules(base.Rules[1], base.Rules[0])
		report, err := Evaluate(base, head, nil, &fakeLookups{})
		require.NoError(t, err)
		assert.Empty(t, report.Gated)
	})
	t.Run("changing one variant gates the alert once", func(t *testing.T) {
		head := rules(base.Rules[0], alertRule(file, "g", "Dup", `queue_depth > 10 and on (cluster) new_mode == 1`))
		report, err := Evaluate(base, head, nil, &fakeLookups{})
		require.NoError(t, err)
		require.Equal(t, []string{"g/Dup"}, gatedNames(report))
		assert.Equal(t, []string{"Dup: new_mode [unknown-metric]"}, violationSummaries(report))
	})
	t.Run("adding a variant gates the alert", func(t *testing.T) {
		head := rules(base.Rules[0], base.Rules[1], alertRule(file, "g", "Dup", `queue_depth > 100`))
		report, err := Evaluate(base, head, nil, &fakeLookups{})
		require.NoError(t, err)
		assert.Equal(t, []string{"g/Dup"}, gatedNames(report))
		assert.True(t, report.Passed())
	})
}

func TestEvaluateClassification(t *testing.T) {
	const (
		alerts  = "observability/alerts/svc-prometheusRule.yaml"
		records = "observability/recording-rules/svc-recordingRule.yaml"
	)
	baseRules := []Rule{
		recordRule(records, "rec", "job:existing:rate5m", `sum by (job) (rate(existing_total[5m]))`),
		alertRule(alerts, "svc", "OldAlert", `raw_metric_seconds > 1 and on () histo_count > 0 and on () migrated:metric > 0`),
	}
	withHead := func(extra ...Rule) *RuleSet {
		return rules(append(append([]Rule{}, baseRules...), extra...)...)
	}

	for _, tc := range []struct {
		name           string
		head           *RuleSet
		added          map[string]string
		baseTree       map[string]bool
		exemptions     string
		wantViolations []string
		wantVerdict    string
		wantDetail     string
	}{
		{
			name: "alert on a recording rule added in the same change",
			head: withHead(
				recordRule(records, "rec", "job:new:rate5m", `sum by (job) (rate(existing_total[1m]))`),
				alertRule(alerts, "svc", "NewAlert", `job:new:rate5m > 1`),
			),
			wantViolations: []string{"NewAlert: job:new:rate5m [recorded-in-same-pr]"},
			wantDetail:     "recording rule added in " + records,
		},
		{
			name:        "alert on a recording rule that exists on the base branch",
			head:        withHead(alertRule(alerts, "svc", "NewAlert", `job:existing:rate5m > 1`)),
			wantVerdict: verdictKnown,
		},
		{
			name:        "alert on a raw metric another base rule references",
			head:        withHead(alertRule(alerts, "svc", "NewAlert", `raw_metric_seconds > 5`)),
			wantVerdict: verdictKnown,
		},
		{
			name:        "alert on the input of a base recording rule",
			head:        withHead(alertRule(alerts, "svc", "NewAlert", `rate(existing_total[5m]) > 0`)),
			wantVerdict: verdictKnown,
		},
		{
			name:           "metric that first appears in added instrumentation",
			head:           withHead(alertRule(alerts, "svc", "NewAlert", `rate(brand_new_total[5m]) > 0`)),
			added:          map[string]string{"brand_new_total": "frontend/pkg/metrics/metrics.go"},
			wantViolations: []string{"NewAlert: brand_new_total [introduced-in-same-pr]"},
			wantDetail:     "first appears in this change in frontend/pkg/metrics/metrics.go",
		},
		{
			name:           "histogram added in the same change",
			head:           withHead(alertRule(alerts, "svc", "NewAlert", `histogram_quantile(0.99, sum by (le) (rate(new_latency_seconds_bucket[5m]))) > 1`)),
			added:          map[string]string{"new_latency_seconds": "backend/pkg/metrics.go"},
			wantViolations: []string{"NewAlert: new_latency_seconds_bucket [introduced-in-same-pr]"},
			wantDetail:     "first appears in this change in backend/pkg/metrics.go (as new_latency_seconds)",
		},
		{
			name:           "added name that already appears in the base tree",
			head:           withHead(alertRule(alerts, "svc", "NewAlert", `dashboard_metric > 0`)),
			added:          map[string]string{"dashboard_metric": "observability/grafana-dashboards/x.json"},
			baseTree:       map[string]bool{"dashboard_metric": true},
			wantViolations: []string{"NewAlert: dashboard_metric [unknown-metric]"},
			wantDetail:     "no rule on the base branch records or references it",
		},
		{
			name:           "metric found nowhere",
			head:           withHead(alertRule(alerts, "svc", "NewAlert", `nowhere_metric > 0`)),
			wantViolations: []string{"NewAlert: nowhere_metric [unknown-metric]"},
		},
		{
			name:        "exact exemption",
			head:        withHead(alertRule(alerts, "svc", "NewAlert", `nowhere_metric > 0`)),
			exemptions:  "exemptions:\n- metric: nowhere_metric\n  reason: emitted in PROD by an upstream exporter\n",
			wantVerdict: verdictExempted,
		},
		{
			name:        "regex exemption",
			head:        withHead(alertRule(alerts, "svc", "NewAlert", `nowhere_metric > 0`)),
			exemptions:  "exemptions:\n- regex: 'nowhere_.*'\n  reason: emitted in PROD by an upstream exporter\n  jira: ARO-1\n",
			wantVerdict: verdictExempted,
		},
		{
			name:        "exemption overrides recorded-in-same-pr",
			head:        withHead(recordRule(records, "rec", "job:moved:rate5m", `sum(existing_total)`), alertRule(alerts, "svc", "NewAlert", `job:moved:rate5m > 1`)),
			exemptions:  "exemptions:\n- metric: job:moved:rate5m\n  reason: recording rule moved from Bicep, already evaluated in PROD\n",
			wantVerdict: verdictExempted,
		},
		{
			name:        "histogram sibling of a known series",
			head:        withHead(alertRule(alerts, "svc", "NewAlert", `histogram_quantile(0.9, rate(histo_bucket[5m])) > 1`)),
			wantVerdict: verdictKnown,
		},
		{
			name:        "recording rule for a name base rules already reference",
			head:        withHead(recordRule(records, "rec", "migrated:metric", `sum(existing_total)`), alertRule(alerts, "svc", "NewAlert", `migrated:metric > 2`)),
			wantVerdict: verdictKnown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var exemptions *Exemptions
			if tc.exemptions != "" {
				exemptions = mustExemptions(t, tc.exemptions)
			}
			lookups := &fakeLookups{added: tc.added, baseTree: tc.baseTree}
			report, err := Evaluate(rules(baseRules...), tc.head, exemptions, lookups)
			require.NoError(t, err)
			require.Equal(t, []string{"svc/NewAlert"}, gatedNames(report))
			assert.Equal(t, tc.wantViolations, violationSummaries(report))
			assert.Equal(t, len(tc.wantViolations) == 0, report.Passed())
			if tc.wantVerdict != "" {
				require.Len(t, report.Gated[0].Metrics, 1)
				assert.Equal(t, tc.wantVerdict, report.Gated[0].Metrics[0].Verdict)
			}
			if tc.wantDetail != "" {
				require.Len(t, report.Violations, 1)
				assert.Equal(t, tc.wantDetail, report.Violations[0].Detail)
			}
		})
	}
}

func TestEvaluateOnlyConsultsTheDiffForUnresolvedMetrics(t *testing.T) {
	base := rules(alertRule("a.yaml", "g", "Old", `known_total > 0`))
	lookups := &fakeLookups{
		added:    map[string]string{"unknown_total": "x.go", "unrelated_name": "y.go", "known_total": "z.go"},
		baseTree: map[string]bool{},
	}
	head := rules(base.Rules[0], alertRule("a.yaml", "g", "New", `known_total > 1 and on () unknown_total > 0`))
	report, err := Evaluate(base, head, nil, lookups)
	require.NoError(t, err)
	assert.Equal(t, 1, lookups.addedCalls)
	assert.Equal(t, []string{"unknown_total"}, lookups.grepped, "only names related to unresolved metrics are searched in the base tree")
	assert.Equal(t, []string{"New: unknown_total [introduced-in-same-pr]"}, violationSummaries(report))
}

func TestEvaluateReportsEveryViolationInOrder(t *testing.T) {
	base := rules(recordRule("observability/recording-rules/r.yaml", "rec", "job:old:rate5m", `sum(rate(old_total[5m]))`))
	head := rules(
		base.Rules[0],
		recordRule("observability/recording-rules/r.yaml", "rec", "job:new:rate5m", `sum(rate(old_total[1m]))`),
		alertRule("service/alerts/z-prometheusRule.yaml", "z", "ZAlert", `zz_unknown > 0`),
		alertRule("observability/alerts/b-prometheusRule.yaml", "b", "BAlert", `b_unknown > 0 or job:new:rate5m > 1`),
		alertRule("observability/alerts/b-prometheusRule.yaml", "a", "AAlert", `new_total > 0 and on () job:old:rate5m > 0`),
	)
	lookups := &fakeLookups{added: map[string]string{"new_total": "backend/metrics.go"}}

	report, err := Evaluate(base, head, nil, lookups)
	require.NoError(t, err)
	assert.False(t, report.Passed())
	assert.Equal(t, []string{
		"AAlert: new_total [introduced-in-same-pr]",
		"BAlert: b_unknown [unknown-metric]",
		"BAlert: job:new:rate5m [recorded-in-same-pr]",
		"ZAlert: zz_unknown [unknown-metric]",
	}, violationSummaries(report), "violations are sorted by file, group, alert and metric")

	// Evaluating again yields the same report.
	again, err := Evaluate(base, head, nil, &fakeLookups{added: lookups.added})
	require.NoError(t, err)
	assert.Equal(t, report, again)
}

func TestEvaluateWarnings(t *testing.T) {
	base := rules(
		alertRule("a.yaml", "g", "Old", `known_metric > 0`),
		alertRule("a.yaml", "g", "Broken", `rate(broken_metric[5m]`),
	)

	t.Run("unresolvable selector", func(t *testing.T) {
		head := rules(alertRule("a.yaml", "g", "New", `count({__name__=~"known_.*"}) > 0`))
		report, err := Evaluate(base, head, nil, &fakeLookups{})
		require.NoError(t, err)
		assert.True(t, report.Passed())
		assert.Contains(t, strings.Join(report.Warnings, "\n"), `a.yaml: group g / alert New: cannot resolve the metric name of selector {__name__=~"known_.*"}`)
	})
	t.Run("base expression that does not parse", func(t *testing.T) {
		report, err := Evaluate(base, rules(), nil, &fakeLookups{})
		require.NoError(t, err)
		require.Len(t, report.Warnings, 1)
		assert.Contains(t, report.Warnings[0], "base revision: a.yaml: group g / alert Broken: cannot parse the expression")
	})
	t.Run("head expression that does not parse is an error", func(t *testing.T) {
		_, err := Evaluate(base, rules(alertRule("a.yaml", "g", "New", `sum(`)), nil, &fakeLookups{})
		require.ErrorContains(t, err, "a.yaml: group g / alert New: invalid PromQL")
	})
	t.Run("stale and unused exemptions", func(t *testing.T) {
		exemptions := mustExemptions(t, `exemptions:
- metric: known_metric
  reason: stale
- metric: not_referenced_anywhere
  reason: unused
- regex: 'known_.*'
  reason: stale regex
- regex: 'nothing_.*'
  reason: unused regex
- metric: needed_metric
  reason: needed
`)
		head := rules(base.Rules[0], alertRule("a.yaml", "g", "New", `needed_metric > 0`))
		report, err := Evaluate(base, head, exemptions, &fakeLookups{})
		require.NoError(t, err)
		assert.True(t, report.Passed(), "unneeded exemptions only warn")
		warnings := strings.Join(report.Warnings, "\n")
		assert.Contains(t, warnings, "stale exemption for metric known_metric")
		assert.Contains(t, warnings, "unused exemption for metric not_referenced_anywhere")
		assert.Contains(t, warnings, "stale exemption for regex known_.*")
		assert.Contains(t, warnings, "unused exemption for regex nothing_.*")
		assert.NotContains(t, warnings, "needed_metric")
	})
}

func TestReportWrite(t *testing.T) {
	report := &Report{
		BaseCommit:     "1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b",
		BaseSource:     "PULL_BASE_SHA",
		ExemptionsFile: "observability/alert-metric-exemptions.yaml",
		Gated: []GatedAlert{{
			File: "observability/alerts/frontend-slo-prometheusRule.yaml", Group: "frontend-slo", Alert: "FrontendFooErrorBudgetBurn",
			Metrics: []MetricCheck{{Metric: "frontend:foo_errors:rate5m", Verdict: string(RecordedInSamePR)}, {Metric: "up", Verdict: verdictKnown}},
		}},
		Violations: []Violation{{
			File: "observability/alerts/frontend-slo-prometheusRule.yaml", Group: "frontend-slo", Alert: "FrontendFooErrorBudgetBurn",
			Metric: "frontend:foo_errors:rate5m", Classification: RecordedInSamePR,
			Detail: "recording rule added in observability/recording-rules/frontend-slo-recordingRule.yaml",
		}},
		Warnings: []string{"something to look at"},
	}
	var out bytes.Buffer
	report.Write(&out)
	assert.Equal(t, `alert metric gate: base 1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b (PULL_BASE_SHA)
alert metric gate: 1 new or changed alert(s)
  observability/alerts/frontend-slo-prometheusRule.yaml: group frontend-slo / alert FrontendFooErrorBudgetBurn: frontend:foo_errors:rate5m (recorded-in-same-pr), up (known on base)
WARNING: something to look at
ERROR: alert metric gate failed (base 1a2b3c4d5e6f)
  observability/alerts/frontend-slo-prometheusRule.yaml
    group frontend-slo / alert FrontendFooErrorBudgetBurn
      - frontend:foo_errors:rate5m  [recorded-in-same-pr]
        recording rule added in observability/recording-rules/frontend-slo-recordingRule.yaml
  New metrics must land in a separate PR and reach PROD before an alert uses them.
  See docs/alerts.md "New metrics: use a separate PR".
  If the metric already exists in PROD, add it to observability/alert-metric-exemptions.yaml.
`, out.String())

	passing := &Report{BaseCommit: "abc", BaseSource: "git merge-base HEAD origin/main"}
	out.Reset()
	passing.Write(&out)
	assert.Equal(t, "alert metric gate: base abc (git merge-base HEAD origin/main)\nalert metric gate: 0 new or changed alert(s)\nalert metric gate: PASS\n", out.String())
}

func TestEvaluateExternalBaseRecords(t *testing.T) {
	base := rules(alertRule("a.yaml", "g", "Old", `up == 0`))
	base.ExternalRecords = []string{"underlay_clusters"}

	t.Run("alert on a recording rule declared in Bicep", func(t *testing.T) {
		head := rules(base.Rules[0], alertRule("a.yaml", "g", "New", `underlay_clusters unless on (cluster) group by (cluster) (up)`))
		report, err := Evaluate(base, head, nil, &fakeLookups{})
		require.NoError(t, err)
		assert.True(t, report.Passed(), "%v", violationSummaries(report))
		assert.Equal(t, verdictKnown, report.Gated[0].Metrics[1].Verdict)
	})
	t.Run("recording rule moved from Bicep to a rule file", func(t *testing.T) {
		head := rules(base.Rules[0],
			recordRule("r.yaml", "rec", "underlay_clusters", `vector(1)`),
			alertRule("a.yaml", "g", "New", `underlay_clusters > 0`),
		)
		report, err := Evaluate(base, head, nil, &fakeLookups{})
		require.NoError(t, err)
		assert.True(t, report.Passed(), "%v", violationSummaries(report))
	})
}
