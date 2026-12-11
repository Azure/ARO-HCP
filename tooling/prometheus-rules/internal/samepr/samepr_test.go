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

package samepr

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	alertsFile  = "observability/alerts/foo-prometheusRule.yaml"
	sloFile     = "observability/alerts/foo-slo-prometheusRule.yaml"
	recordsFile = "observability/recording-rules/foo-recordingRule.yaml"
	unusedFile  = "observability/recording-rules/unused-recordingRule.yaml"
	goFile      = "frontend/pkg/metrics/metrics.go"
	valuesFile  = "observability/prometheus/values-mgmt.yaml"
	split       = "Please split this PR: add the metric/recording rule first, let it be promoted to PROD, then make the alert or recording rule use it in a follow-up PR."
)

func ruleFile(rules ...string) string {
	return "apiVersion: monitoring.coreos.com/v1\nkind: PrometheusRule\nmetadata:\n  name: foo\nspec:\n  groups:\n  - name: foo\n    rules:\n" + strings.Join(rules, "")
}

func alertRule(name, expr string, extra ...string) string {
	rule := fmt.Sprintf("    - alert: %s\n      expr: '%s'\n", name, expr)
	for _, line := range extra {
		rule += "      " + line + "\n"
	}
	return rule
}

func recordRule(name, expr string) string {
	return fmt.Sprintf("    - record: %s\n      expr: '%s'\n", name, expr)
}

// ksmValues renders Helm values shaped like observability/prometheus/values-mgmt.yaml,
// template actions included, with a HostedCluster custom resource metric per name.
// The first metric is on line 15, the second on line 18.
func ksmValues(metrics ...string) string {
	values := `kube-prometheus-stack:
  kube-state-metrics:
    image:
      registry: "{{ .mgmt.prometheus.kubeStateMetrics.image.registry }}"
    customResourceState:
      config:
        spec:
          resources:
          - groupVersionKind:
              group: hypershift.openshift.io
              kind: "HostedCluster"
              version: "v1beta1"
            metricNamePrefix: hostedClusterAPI
            metrics:
`
	for _, metric := range metrics {
		values += fmt.Sprintf("            - name: %q\n              each:\n                type: Gauge\n", metric)
	}
	return values + "prometheusSpec:\n  zoneCount: {{ .azureRegionAvailabilityZoneCount }}\n"
}

var (
	existingAlert = alertRule("FooErrorsHigh", "foo:errors:rate5m > 1")
	slowAlert     = alertRule("FooSlow", "histogram_quantile(0.99, sum by (le) (rate(foo_latency_seconds_bucket[5m]))) > 1")
	baseRecord    = recordRule("foo:errors:rate5m", "sum(rate(foo_errors_total[5m]))")
	baseTree      = map[string]string{
		alertsFile:  ruleFile(existingAlert),
		recordsFile: ruleFile(baseRecord),
		// FooErrorBudgetBurn uses foo:errors:rate5m through another recording rule.
		sloFile:    ruleFile(recordRule("foo:errors:ratio_rate1h", "avg_over_time(foo:errors:rate5m[1h])"), alertRule("FooErrorBudgetBurn", "foo:errors:ratio_rate1h > 0.1")),
		unusedFile: ruleFile(recordRule("foo:requests:rate5m", "sum(rate(frontend_requests_total[5m]))")),
		goFile:     "package metrics\n\nconst requests = \"frontend_requests_total\"\n",
		valuesFile: ksmValues("kubeapiserver_available"),
	}
	// newRecords adds foo:errors:rate1h on line 11; newGoMetric adds foo_latency_seconds
	// on line 4, newErrorsMetric foo_new_errors_total.
	newRecords      = ruleFile(baseRecord, recordRule("foo:errors:rate1h", "sum(rate(foo_errors_total[1h]))"))
	newGoMetric     = baseTree[goFile] + "const latency = \"foo_latency_seconds\"\n"
	newErrorsMetric = baseTree[goFile] + "const newErrors = \"foo_new_errors_total\"\n"
	violating       = map[string]string{recordsFile: newRecords, alertsFile: ruleFile(existingAlert, alertRule("FooErrorsSpike", "foo:errors:rate1h > 10"))}
	// invalidAlert does not parse as a PrometheusRule: labels is a map, not a list.
	invalidAlert = ruleFile(alertRule("FooErrorsHigh", "foo:errors:rate5m > 1", "labels: [severity]"))
)

func TestRun(t *testing.T) {
	for _, tc := range []struct {
		name         string
		base         map[string]string // files changed in baseTree; "" deletes the file
		head         map[string]string // files changed on top of base; "" deletes the file
		env          map[string]string // nil means BASE_REF=base
		noOriginMain bool
		wantErr      string
		want         []string
	}{{
		name: "existing alert threshold and annotation change",
		head: map[string]string{alertsFile: ruleFile(alertRule("FooErrorsHigh", "foo:errors:rate5m > 5", "annotations: {summary: Foo errors are high}"))},
		want: []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name: "new alert on a metric and recording rule that exist on base",
		head: map[string]string{alertsFile: ruleFile(existingAlert, alertRule("FooRequestsLow", "sum(rate(frontend_requests_total[5m])) < 1 and foo:errors:rate5m > 0"))},
		want: []string{"PASS (1 alerts checked"},
	}, {
		name: "only a new recording rule",
		head: map[string]string{recordsFile: newRecords},
		want: []string{"PASS (0 alerts checked, 1 record/metric names added in PR)"},
	}, {
		name: "only a new Go metric",
		head: map[string]string{goFile: newGoMetric},
		want: []string{"PASS (0 alerts checked, 1 record/metric names added in PR)"},
	}, {
		name: "new recording rule on a new Go metric",
		head: map[string]string{goFile: newErrorsMetric, recordsFile: ruleFile(baseRecord, recordRule("foo:new_errors:rate5m", "sum(rate(foo_new_errors_total[5m]))"))},
		want: []string{"PASS (0 alerts checked, 2 record/metric names added in PR)"},
	}, {
		name:    "new alert and the new recording rule it uses",
		head:    violating,
		wantErr: "1 alert(s)",
		want: []string{
			`ERROR: alert "FooErrorsSpike" (observability/alerts/foo-prometheusRule.yaml)`,
			`uses "foo:errors:rate1h", which is added in this same PR`,
			"(observability/recording-rules/foo-recordingRule.yaml:11).",
			split,
		},
	}, {
		name: "new alert and a new recording rule it does not use",
		head: map[string]string{recordsFile: newRecords, alertsFile: ruleFile(existingAlert, alertRule("FooErrorsCritical", "foo:errors:rate5m > 10"))},
		want: []string{"PASS (1 alerts checked, 1 record/metric names added in PR)"},
	}, {
		name:    "existing alert expr changed to use a new recording rule",
		head:    map[string]string{recordsFile: newRecords, alertsFile: ruleFile(alertRule("FooErrorsHigh", "foo:errors:rate1h > 1"))},
		wantErr: "1 alert(s)",
		want:    []string{`alert "FooErrorsHigh"`, `uses "foo:errors:rate1h"`, split},
	}, {
		name:    "new alert selects a new recording rule by __name__",
		head:    map[string]string{recordsFile: newRecords, alertsFile: ruleFile(existingAlert, alertRule("FooErrorsSpike", `{__name__="foo:errors:rate1h"} > 10`))},
		wantErr: "1 alert(s)",
		want:    []string{`alert "FooErrorsSpike"`, `uses "foo:errors:rate1h"`, split},
	}, {
		name:    "new alert uses the histogram buckets of a new Go metric",
		head:    map[string]string{goFile: newGoMetric, alertsFile: ruleFile(existingAlert, slowAlert)},
		wantErr: "1 alert(s)",
		want:    []string{`alert "FooSlow"`, `uses "foo_latency_seconds"`, "(frontend/pkg/metrics/metrics.go:4).", split},
	}, {
		name: "new label name and value from Go in an alert are not metrics",
		head: map[string]string{
			goFile:     baseTree[goFile] + "const operation, createNodePool = \"nodepool_operation\", \"create_nodepool\"\n",
			alertsFile: ruleFile(existingAlert, alertRule("FooNodePoolCreateErrors", `sum by (nodepool_operation) (rate(frontend_requests_total{nodepool_operation="create_nodepool"}[5m])) > 1`)),
		},
		want: []string{"PASS (1 alerts checked, 2 record/metric names added in PR)"},
	}, {
		name: "metric-like string in a Go test file is not a metric",
		head: map[string]string{
			"frontend/pkg/metrics/metrics_test.go": "package metrics\n\nconst fake = \"foo_test_only_total\"\n",
			alertsFile:                             ruleFile(existingAlert, alertRule("FooTestOnly", "rate(foo_test_only_total[5m]) > 1")),
		},
		want: []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name: "recording rule moved to another file is not added",
		head: map[string]string{
			recordsFile: "",
			"observability/recording-rules/bar-recordingRule.yaml": ruleFile(baseRecord),
			alertsFile: ruleFile(existingAlert, alertRule("FooErrorsCritical", "foo:errors:rate5m > 10")),
		},
		want: []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name: "recording rule added only in a promtool test file is ignored",
		head: map[string]string{
			"observability/alerts/foo-prometheusRule_test.yaml": "# record: foo:test_only:rate5m\n",
			alertsFile: ruleFile(existingAlert, alertRule("FooTestOnly", "foo:test_only:rate5m > 1")),
		},
		want: []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name: "a name split out of a __name__ regex alternation is not a metric",
		head: map[string]string{
			goFile:     baseTree[goFile] + "const other = \"new_metric\"\n",
			alertsFile: ruleFile(existingAlert, alertRule("FooOtherPrefix", `count({__name__=~"other_(foo|new_metric|bar)"}) > 1`)),
		},
		want: []string{"PASS (1 alerts checked, 1 record/metric names added in PR)"},
	}, {
		name: "a new metric that a base recording rule name contains is new",
		base: map[string]string{unusedFile: ruleFile(recordRule("frontend_errors:rate5m", "sum(rate(frontend_errors_total[5m]))"))},
		head: map[string]string{
			goFile:     baseTree[goFile] + "const frontendErrors = \"frontend_errors\"\n",
			alertsFile: ruleFile(existingAlert, alertRule("FrontendErrors", "rate(frontend_errors[5m]) > 1")),
		},
		wantErr: "1 alert(s)",
		want:    []string{`alert "FrontendErrors"`, `uses "frontend_errors"`, split},
	}, {
		name: "recording rule and alert in a testdata fixture are ignored",
		head: map[string]string{
			"tooling/prometheus-rules/testdata/alerts/testing-prometheusRule.yaml": ruleFile(
				recordRule("foo:testdata:rate5m", "sum(rate(foo_errors_total[5m]))"),
				alertRule("FooTestData", "foo:testdata:rate5m > 1"),
			),
		},
		want: []string{"PASS (0 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name: "recording rule in a Markdown example is ignored",
		head: map[string]string{
			"docs/foo.md": "```yaml\n- record: foo:docs_only:rate5m\n  expr: sum(rate(foo_errors_total[5m]))\n```\n",
			alertsFile:    ruleFile(existingAlert, alertRule("FooDocsOnly", "foo:docs_only:rate5m > 1")),
		},
		want: []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name: "commented-out recording rule is ignored",
		head: map[string]string{
			recordsFile: ruleFile(baseRecord) + "    # - record: foo:commented:rate5m\n    #   expr: sum(rate(foo_errors_total[5m]))\n",
			alertsFile:  ruleFile(existingAlert, alertRule("FooCommented", "foo:commented:rate5m > 1")),
		},
		want: []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name:    "recording rule added in hand-written Bicep",
		head:    map[string]string{"dev-infrastructure/modules/metrics/foo-rules.bicep": "rules: [\n  {\n    record: 'foo:bicep:rate5m'\n  }\n]\n", alertsFile: ruleFile(existingAlert, alertRule("FooBicep", "foo:bicep:rate5m > 1"))},
		wantErr: "1 alert(s)",
		want:    []string{`uses "foo:bicep:rate5m"`, "(dev-infrastructure/modules/metrics/foo-rules.bicep:3).", split},
	}, {
		name: "commented-out recording rule in hand-written Bicep is ignored",
		head: map[string]string{"dev-infrastructure/modules/metrics/foo-rules.bicep": "rules: [\n  // { record: 'foo:bicep:rate5m' }\n]\n", alertsFile: ruleFile(existingAlert, alertRule("FooBicep", "foo:bicep:rate5m > 1"))},
		want: []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name: "recording rule in generated Bicep is ignored",
		head: map[string]string{"dev-infrastructure/modules/metrics/rules/generatedRecordingRules.bicep": "record: 'foo:generated:rate5m'\n", alertsFile: ruleFile(existingAlert, alertRule("FooGenerated", "foo:generated:rate5m > 1"))},
		want: []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name: "recording rules and alerts of the upstream rule file are skipped",
		head: map[string]string{
			"observability/alerts/kubernetesControlPlane-prometheusRule.yaml": ruleFile(
				recordRule("apiserver_request:burnrate5m", "sum(rate(apiserver_request_total[5m]))"),
				alertRule("KubeAPIErrorBudgetBurn", "apiserver_request:burnrate5m > 0.1"),
			),
			alertsFile: ruleFile(existingAlert, alertRule("FooAPIErrorBudgetBurn", "apiserver_request:burnrate5m > 0.2")),
		},
		want: []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name: "new alert on an existing kube-state-metrics metric",
		head: map[string]string{
			valuesFile: ksmValues("kubeapiserver_available", "deletion_timestamp_seconds"),
			alertsFile: ruleFile(existingAlert, alertRule("HostedClusterAPIUnavailable", `hostedClusterAPI_kubeapiserver_available{status="False"} == 1`)),
		},
		want: []string{"PASS (1 alerts checked, 1 record/metric names added in PR)"},
	}, {
		name: "new kube-state-metrics metric and an alert using it",
		head: map[string]string{
			valuesFile: ksmValues("kubeapiserver_available", "deletion_timestamp_seconds"),
			alertsFile: ruleFile(existingAlert, alertRule("userJourneyClusterDeletionStuck", "time() - max by (name, namespace) (hostedClusterAPI_deletion_timestamp_seconds > 0) > 172800")),
		},
		wantErr: "1 alert(s)",
		want: []string{
			`ERROR: alert "userJourneyClusterDeletionStuck" (observability/alerts/foo-prometheusRule.yaml)`,
			`uses "hostedClusterAPI_deletion_timestamp_seconds", which is added in this same PR`,
			"(observability/prometheus/values-mgmt.yaml:18, a kube-state-metrics custom resource metric).",
			split,
		},
	}, {
		name:    "existing recording rule changed to use a new metric that unchanged alerts use",
		head:    map[string]string{goFile: newErrorsMetric, recordsFile: ruleFile(recordRule("foo:errors:rate5m", "sum(rate(foo_new_errors_total[5m]))"))},
		wantErr: "2 alert(s)",
		want: []string{
			`ERROR: alert "FooErrorsHigh" (observability/alerts/foo-prometheusRule.yaml)
       uses recording rule "foo:errors:rate5m",
       whose expr this PR changes to use "foo_new_errors_total", which is added in this same PR
       (frontend/pkg/metrics/metrics.go:4).`,
			`ERROR: alert "FooErrorBudgetBurn" (observability/alerts/foo-slo-prometheusRule.yaml)
       uses recording rule "foo:errors:ratio_rate1h", which uses "foo:errors:rate5m",
       whose expr this PR changes to use "foo_new_errors_total", which is added in this same PR
       (frontend/pkg/metrics/metrics.go:4).`,
			split,
		},
	}, {
		name: "existing recording rule that no alert uses changed to use a new metric",
		head: map[string]string{goFile: newErrorsMetric, unusedFile: ruleFile(recordRule("foo:requests:rate5m", "sum(rate(foo_new_errors_total[5m]))"))},
		want: []string{"PASS (0 alerts checked, 1 record/metric names added in PR)"},
	}, {
		name: "existing recording rule changed to use only existing metrics",
		head: map[string]string{recordsFile: ruleFile(recordRule("foo:errors:rate5m", "sum(rate(foo_errors_total[10m]))"))},
		want: []string{"PASS (0 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name:    "multiple violations are all reported",
		head:    map[string]string{recordsFile: newRecords, goFile: newGoMetric, alertsFile: ruleFile(existingAlert, alertRule("FooErrorsSpike", "foo:errors:rate1h > 10"), slowAlert)},
		wantErr: "2 alert(s)",
		want:    []string{`alert "FooErrorsSpike"`, `uses "foo:errors:rate1h"`, `alert "FooSlow"`, `uses "foo_latency_seconds"`, split},
	}, {
		name: "whitespace-only expr change is not selected",
		head: map[string]string{alertsFile: ruleFile(alertRule("FooErrorsHigh", "  foo:errors:rate5m  >   1 "))},
		want: []string{"PASS (0 alerts checked"},
	}, {
		name:    "PrometheusRule that does not parse at HEAD is an error",
		head:    map[string]string{alertsFile: invalidAlert},
		wantErr: "observability/alerts/foo-prometheusRule.yaml at HEAD: PrometheusRule does not parse",
	}, {
		name:    "PrometheusRule that does not parse at base is an error",
		base:    map[string]string{alertsFile: invalidAlert},
		head:    map[string]string{alertsFile: ruleFile(existingAlert)},
		wantErr: "observability/alerts/foo-prometheusRule.yaml at base: PrometheusRule does not parse",
	}, {
		name:    "alert expr that is not PromQL is an error",
		head:    map[string]string{alertsFile: ruleFile(existingAlert, alertRule("FooBroken", "sum(rate(foo_errors_total[5m]) > 1"))},
		wantErr: `alert "FooBroken" (observability/alerts/foo-prometheusRule.yaml): expr is not valid PromQL`,
	}, {
		name: "Helm template that is not YAML is skipped",
		head: map[string]string{
			"observability/prometheus/deploy/templates/rules.yaml": "{{- if .Values.rules }}\napiVersion: monitoring.coreos.com/v1\nkind: PrometheusRule\n{{- end }}\n",
			alertsFile: ruleFile(existingAlert, alertRule("FooErrorsCritical", "foo:errors:rate5m > 10")),
		},
		want: []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name: "rehearsal job is skipped",
		head: violating,
		env:  map[string]string{"JOB_NAME": "rehearse-123-pull-ci-Azure-ARO-HCP-main-observability-prometheus", "JOB_TYPE": "presubmit", "PULL_BASE_SHA": "base"},
		want: []string{"alert metric check: SKIP (openshift/release rehearsal"},
	}, {
		name: "periodic job is skipped",
		head: violating,
		env:  map[string]string{"JOB_TYPE": "periodic"},
		want: []string{"alert metric check: SKIP (JOB_TYPE=periodic)"},
	}, {
		name:    "presubmit without PULL_BASE_SHA is an error",
		head:    violating,
		env:     map[string]string{"JOB_TYPE": "presubmit"},
		wantErr: "PULL_BASE_SHA is not set",
	}, {
		name:    "presubmit with a PULL_BASE_SHA missing from the clone is an error",
		head:    violating,
		env:     map[string]string{"JOB_TYPE": "presubmit", "PULL_BASE_SHA": "0123abcd"},
		wantErr: "is not a commit in this clone",
	}, {
		name:    "BASE_REF that is not a commit is an error",
		head:    violating,
		env:     map[string]string{"BASE_REF": "nope"},
		wantErr: `BASE_REF "nope" is not a commit in this clone`,
	}, {
		name:         "local run without origin/main warns and skips",
		head:         violating,
		env:          map[string]string{},
		noOriginMain: true,
		want:         []string{"WARNING: alert metric check skipped"},
	}, {
		name:    "BASE_REF wins over the rehearsal skip",
		head:    violating,
		env:     map[string]string{"BASE_REF": "base", "JOB_NAME": "rehearse-123-pull-ci-Azure-ARO-HCP-main-observability-prometheus"},
		wantErr: "1 alert(s)",
	}, {
		name:    "presubmit compares with PULL_BASE_SHA",
		head:    violating,
		env:     map[string]string{"JOB_TYPE": "presubmit", "PULL_BASE_SHA": "base"},
		wantErr: "1 alert(s)",
	}, {
		name:    "local run compares with the merge base of origin/main",
		head:    violating,
		env:     map[string]string{},
		wantErr: "1 alert(s)",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			env := tc.env
			if env == nil {
				env = map[string]string{"BASE_REF": "base"}
			}
			base := apply(baseTree, tc.base)
			repo := fakeRepo{base: base, head: apply(base, tc.head), noOriginMain: tc.noOriginMain}

			var out bytes.Buffer
			err := Run(&out, repo.git, func(key string) string { return env[key] })
			if tc.wantErr == "" {
				require.NoError(t, err, out.String())
			} else {
				require.ErrorContains(t, err, tc.wantErr, out.String())
			}
			for _, want := range tc.want {
				require.Contains(t, out.String(), want)
			}
		})
	}
}

func TestMetricNames(t *testing.T) {
	for _, tc := range []struct {
		expr string
		want []string
	}{
		{expr: `sum by (operation) (rate(frontend_requests_total{operation="create_nodepool"}[5m])) > 1`, want: []string{"frontend_requests_total"}},
		{expr: `histogram_quantile(0.99, sum by (le) (rate(foo_latency_seconds_bucket[5m])))`, want: []string{"foo_latency_seconds_bucket"}},
		{expr: `{__name__="foo:errors:rate1h"} > 10`, want: []string{"foo:errors:rate1h"}},
		{expr: `count({__name__=~"foo_total|bar_total", job="x"})`, want: []string{"bar_total", "foo_total"}},
		{expr: `count({__name__=~"other_(foo|new_metric|bar)"})`, want: nil},
		{expr: `label_replace(up, "dst", "$1", "src", "(new_value)")`, want: []string{"up"}},
		{expr: `absent(foo_new_total) or count(foo{a="b"}) unless on (cluster) bar offset 5m`, want: []string{"bar", "foo", "foo_new_total"}},
		{expr: `max_over_time(foo:errors:rate5m[1h:5m]) > 0.1`, want: []string{"foo:errors:rate5m"}},
	} {
		t.Run(tc.expr, func(t *testing.T) {
			got, err := metricNames(tc.expr)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
	_, err := metricNames("sum(rate(foo[5m])")
	require.Error(t, err)
}

func TestKSMMetrics(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		want          []ksmMetric
		wantErr       bool
	}{{
		name:    "Helm values with template actions",
		content: ksmValues("kubeapiserver_available", "deletion_timestamp_seconds"),
		want:    []ksmMetric{{"hostedClusterAPI_deletion_timestamp_seconds", 18}, {"hostedClusterAPI_kubeapiserver_available", 15}},
	}, {
		name: "ConfigMap holding the configuration as a string",
		content: `apiVersion: v1
data:
  config.yaml: |
    spec:
      resources:
      - groupVersionKind:
          group: operator.openshift.io
          kind: IngressController
          version: v1
        metricNamePrefix: ingresscontroller
        metrics:
        - name: "info"
          each:
            type: Info
kind: ConfigMap
`,
		want: []ksmMetric{{"ingresscontroller_info", 12}},
	}, {
		name:    "no metricNamePrefix",
		content: "spec:\n  resources:\n  - groupVersionKind: {group: example.com, kind: Foo, version: v1}\n    metrics:\n    - name: foo_ready\n",
		want:    []ksmMetric{{"kube_customresource_foo_ready", 5}},
	}, {
		name:    "empty metricNamePrefix",
		content: "spec:\n  resources:\n  - groupVersionKind: {group: example.com, kind: Foo, version: v1}\n    metricNamePrefix: \"\"\n    metrics:\n    - name: foo_ready\n",
		want:    []ksmMetric{{"foo_ready", 6}},
	}, {
		name:    "scalar value that mentions groupVersionKind is not a configuration",
		content: "help: Resource groupVersionKind\n",
	}, {
		name:    "no custom resource state configuration",
		content: "foo: bar\n",
	}, {
		name:    "configuration that does not parse",
		content: "resources:\n- groupVersionKind: [\n",
		wantErr: true,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ksmMetrics(tc.content)
			require.Equal(t, tc.wantErr, err != nil, "err: %v", err)
			require.Equal(t, tc.want, got)
		})
	}
}

// apply returns tree with changes on top; "" deletes a file.
func apply(tree, changes map[string]string) map[string]string {
	out := maps.Clone(tree)
	for file, content := range changes {
		if content == "" {
			delete(out, file)
		} else {
			out[file] = content
		}
	}
	return out
}

// fakeRepo answers the git commands that Run uses from two in-memory trees,
// the commit "base" and HEAD.
type fakeRepo struct {
	base, head   map[string]string
	noOriginMain bool
}

func (r fakeRepo) tree(rev string) map[string]string {
	return map[string]map[string]string{"base": r.base, "HEAD": r.head}[rev]
}

func (r fakeRepo) git(args ...string) (string, error) {
	switch args[0] {
	case "cat-file": // cat-file -e <rev>^{commit}
		if args[2] == "base^{commit}" {
			return "", nil
		}
	case "merge-base": // merge-base base HEAD, or merge-base HEAD origin/main
		if args[1] == "base" || (args[2] == "origin/main" && !r.noOriginMain) {
			return "base\n", nil
		}
	case "show": // show <rev>:<path>
		rev, file, _ := strings.Cut(args[1], ":")
		if content, ok := r.tree(rev)[file]; ok {
			return content, nil
		}
	case "diff":
		if slices.Contains(args, "--name-status") {
			return r.nameStatus(), nil
		}
		return r.diff(args[slices.Index(args, "--")+1:]), nil
	case "grep": // grep <flags> -E <name>|<name>... <rev> -- <pathspec>...
		i := slices.Index(args, "-E")
		names, rev, pathspecs := strings.Split(args[i+1], "|"), args[i+2], args[i+4:]
		tree := r.tree(rev)
		listFiles := slices.Contains(args, "-l")
		var found []string
		for _, file := range slices.Sorted(maps.Keys(tree)) {
			if !matches(file, pathspecs) {
				continue
			}
			content := tree[file]
			if listFiles {
				if slices.ContainsFunc(names, func(name string) bool { return containsWord(content, name) }) {
					found = append(found, rev+":"+file)
				}
				continue
			}
			for _, line := range strings.Split(content, "\n") {
				if slices.ContainsFunc(names, func(name string) bool { return strings.Contains(line, name) }) {
					found = append(found, line)
				}
			}
		}
		slices.Sort(found)
		return strings.Join(slices.Compact(found), "\n"), nil
	}
	return "", fmt.Errorf("fake git cannot run: git %s", strings.Join(args, " "))
}

// nameStatus renders `git diff --name-status`.
func (r fakeRepo) nameStatus() string {
	var b strings.Builder
	all := maps.Clone(r.base)
	maps.Copy(all, r.head)
	for _, file := range slices.Sorted(maps.Keys(all)) {
		old, inBase := r.base[file]
		content, inHead := r.head[file]
		switch {
		case !inBase:
			fmt.Fprintf(&b, "A\t%s\n", file)
		case !inHead:
			fmt.Fprintf(&b, "D\t%s\n", file)
		case old != content:
			fmt.Fprintf(&b, "M\t%s\n", file)
		}
	}
	return b.String()
}

// diff renders a `git diff -U0 --no-prefix -- <pathspec>...` that adds every
// HEAD line missing from base as its own hunk.
func (r fakeRepo) diff(pathspecs []string) string {
	var b strings.Builder
	for _, file := range slices.Sorted(maps.Keys(r.head)) {
		old, inBase := r.base[file]
		if (inBase && old == r.head[file]) || !matches(file, pathspecs) {
			continue
		}
		fmt.Fprintf(&b, "diff --git %s %s\n--- %s\n+++ %s\n", file, file, file, file)
		remaining := map[string]int{}
		for _, line := range strings.Split(old, "\n") {
			remaining[line]++
		}
		for i, line := range strings.Split(r.head[file], "\n") {
			if remaining[line] > 0 {
				remaining[line]--
			} else {
				fmt.Fprintf(&b, "@@ -0,0 +%d @@\n+%s\n", i+1, line)
			}
		}
	}
	return b.String()
}

// matches reports whether file matches the pathspecs that Run uses.
func matches(file string, pathspecs []string) bool {
	if slices.Contains(pathspecs, excludeTestdata) && strings.Contains("/"+file, "/testdata/") {
		return false
	}
	return slices.ContainsFunc(pathspecs, func(pathspec string) bool {
		return pathspec == ":/" || strings.HasSuffix(file, strings.TrimPrefix(pathspec, "*"))
	})
}

func containsWord(content, word string) bool {
	// ':' counts as part of a name, as in existingAtBase: foo inside foo:bar
	// is not a whole-word occurrence of foo.
	return regexp.MustCompile(`(^|[^A-Za-z0-9_:])` + regexp.QuoteMeta(word) + `($|[^A-Za-z0-9_:])`).MatchString(content)
}

// gitTest runs git commands and writes files in a throwaway repository.
type gitTest struct {
	t   *testing.T
	dir string
}

func newGitTest(t *testing.T) *gitTest {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	return &gitTest{t: t, dir: t.TempDir()}
}

func (g *gitTest) run(args ...string) string {
	g.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = g.dir
	out, err := cmd.CombinedOutput()
	require.NoError(g.t, err, string(out))
	return string(out)
}

func (g *gitTest) writeFile(file, content string) {
	g.t.Helper()
	file = filepath.Join(g.dir, file)
	require.NoError(g.t, os.MkdirAll(filepath.Dir(file), 0o755))
	require.NoError(g.t, os.WriteFile(file, []byte(content), 0o644))
}

func TestRunWithGit(t *testing.T) {
	g := newGitTest(t)
	newRecord := recordRule("foo:errors:rate1h", "sum(rate(foo_errors_total[1h]))")
	rootFixtureRecord := recordRule("foo:root_fixture:rate5m", "vector(0)")
	nestedFixtureRecord := recordRule("foo:nested_fixture:rate5m", "vector(0)")

	g.run("init", "-q")
	g.writeFile(alertsFile, ruleFile(baseRecord, existingAlert))
	g.writeFile(recordsFile, ruleFile(recordRule("foo:base:ratio", "foo_total/bar_total")))
	g.writeFile("testdata/foo-prometheusRule.yaml", ruleFile(rootFixtureRecord))
	g.writeFile("observability/testdata/foo-prometheusRule.yaml", ruleFile(nestedFixtureRecord))
	g.run("add", "-A")
	g.run("commit", "-q", "-m", "base")
	base := strings.TrimSpace(g.run("rev-parse", "HEAD"))

	for _, tc := range []struct {
		name    string
		rules   []string
		files   map[string]string // other files to add at HEAD
		wantErr bool
		want    []string
	}{{
		name:  "alert-only edit",
		rules: []string{baseRecord, alertRule("FooErrorsHigh", "foo:errors:rate5m > 5")},
		want:  []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name:  "both base metric names are found on either side of one separator",
		rules: []string{baseRecord, existingAlert, alertRule("FooRatioHigh", "foo_total / bar_total > 1")},
		files: map[string]string{goFile: "package metrics\n\nconst foo = \"foo_total\"\nconst bar = \"bar_total\"\n"},
		want:  []string{"PASS (1 alerts checked, 2 record/metric names added in PR)"},
	}, {
		name: "recording rules found only in base test fixtures are new",
		rules: []string{baseRecord, existingAlert, rootFixtureRecord, nestedFixtureRecord,
			alertRule("FooFixtureMetricHigh", "foo:root_fixture:rate5m + foo:nested_fixture:rate5m > 1")},
		wantErr: true,
		want: []string{
			`alert "FooFixtureMetricHigh"`,
			`uses "foo:root_fixture:rate5m", which is added in this same PR`,
			`uses "foo:nested_fixture:rate5m", which is added in this same PR`,
		},
	}, {
		name:    "new recording rule and an alert using it",
		rules:   []string{baseRecord, existingAlert, newRecord, alertRule("FooErrorsSpike", "foo:errors:rate1h > 10")},
		wantErr: true,
		want:    []string{`alert "FooErrorsSpike"`, `uses "foo:errors:rate1h"`, "(observability/alerts/foo-prometheusRule.yaml:13).", split},
	}, {
		name:  "new recording rule only",
		rules: []string{baseRecord, existingAlert, newRecord},
		want:  []string{"PASS (0 alerts checked, 1 record/metric names added in PR)"},
	}, {
		name:    "existing recording rule changed to use a new Go metric that an existing alert uses",
		rules:   []string{recordRule("foo:errors:rate5m", "sum(rate(foo_new_errors_total[5m]))"), existingAlert},
		files:   map[string]string{goFile: newErrorsMetric},
		wantErr: true,
		want:    []string{`alert "FooErrorsHigh"`, `uses recording rule "foo:errors:rate5m"`, `to use "foo_new_errors_total"`, "(frontend/pkg/metrics/metrics.go:4).", split},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			// Not "head": on case-insensitive filesystems (macOS APFS) a
			// branch named "head" collides with the HEAD symref and makes
			// every git command warn "refname 'HEAD' is ambiguous".
			g.run("checkout", "-q", "-B", "pr-branch", base)
			g.writeFile(alertsFile, ruleFile(tc.rules...))
			for file, content := range tc.files {
				g.writeFile(file, content)
			}
			g.run("add", "-A")
			g.run("commit", "-q", "-m", tc.name)

			git, err := ExecGit(g.dir)
			require.NoError(t, err)
			var out bytes.Buffer
			err = Run(&out, git, func(key string) string { return map[string]string{"BASE_REF": base}[key] })
			require.Equal(t, tc.wantErr, err != nil, "err: %v\noutput:\n%s", err, out.String())
			for _, want := range tc.want {
				require.Contains(t, out.String(), want)
			}
			require.Empty(t, g.run("status", "--short"), "the check must not change the working tree")
		})
	}
}

// TestRunWithDivergedBase runs the check with a BASE_REF that has advanced past
// the branch point and deleted a file the PR still changes: every stage must use
// the same baseline, the merge base, instead of failing to read the file at a
// commit where it no longer exists.
func TestRunWithDivergedBase(t *testing.T) {
	g := newGitTest(t)

	g.run("init", "-q")
	g.writeFile(alertsFile, ruleFile(baseRecord, existingAlert))
	g.writeFile(recordsFile, ruleFile(baseRecord))
	g.run("add", "-A")
	g.run("commit", "-q", "-m", "base")
	base := strings.TrimSpace(g.run("rev-parse", "HEAD"))

	// The base branch moves on and deletes the recording rule file.
	g.run("checkout", "-q", "-b", "advanced")
	g.run("rm", "-q", recordsFile)
	g.run("commit", "-q", "-m", "drop recording rules")
	advanced := strings.TrimSpace(g.run("rev-parse", "HEAD"))

	// The PR changes both files on top of the original base.
	g.run("checkout", "-q", "-B", "pr-branch", base)
	g.writeFile(alertsFile, ruleFile(baseRecord, alertRule("FooErrorsHigh", "foo:errors:rate5m > 5")))
	g.writeFile(recordsFile, ruleFile(recordRule("foo:errors:rate5m", "sum(rate(foo_errors_total[10m]))")))
	g.run("add", "-A")
	g.run("commit", "-q", "-m", "pr")

	git, err := ExecGit(g.dir)
	require.NoError(t, err)
	var out bytes.Buffer
	err = Run(&out, git, func(key string) string { return map[string]string{"BASE_REF": advanced}[key] })
	require.NoError(t, err, out.String())
	require.Contains(t, out.String(), "comparing HEAD with base "+base)
	require.Contains(t, out.String(), "PASS")
}
