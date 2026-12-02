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

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runMainEnv makes the test binary act as the prometheus-rules CLI, so the
// integration tests below exercise flag parsing and exit codes end to end.
const runMainEnv = "PROMETHEUS_RULES_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// gateRepo is a throwaway repository laid out like ARO-HCP.
type gateRepo struct {
	t   *testing.T
	dir string
}

func gitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		switch strings.SplitN(kv, "=", 2)[0] {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"JOB_NAME", "JOB_TYPE", "PULL_BASE_SHA", runMainEnv:
			continue
		}
		env = append(env, kv)
	}
	return env
}

func (r *gateRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(r.t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func (r *gateRepo) write(files map[string]string) {
	r.t.Helper()
	for name, content := range files {
		p := filepath.Join(r.dir, filepath.FromSlash(name))
		require.NoError(r.t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(r.t, os.WriteFile(p, []byte(content), 0o644))
	}
}

func (r *gateRepo) commit(message string) string {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "--quiet", "-m", message)
	return r.git("rev-parse", "HEAD")
}

const (
	svcAlertsBase = `apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: svc
spec:
  groups:
  - name: svc
    rules:
    - alert: SvcErrors
      expr: sum by (cluster) (rate(svc_errors_total[5m])) > 1
      labels:
        severity: "3"
        component: svc
      annotations:
        summary: Service errors
`
	svcAlertsTestBase = `rule_files:
- svc-prometheusRule.yaml
tests:
- interval: 1m
  input_series:
  - series: 'svc_errors_total{cluster="c"}'
    values: "0+100x20"
  alert_rule_test: []
`
	svcRecordingRules = `apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: svc-recording
spec:
  groups:
  - name: svc-recording
    rules:
    - record: svc:errors:rate5m
      expr: sum by (cluster) (rate(svc_errors_total[5m]))
`
)

// newGateRepo commits a base tree with an alerting config, a recording rule
// config, rule files, tests, an exemptions file and some instrumentation.
func newGateRepo(t *testing.T) (*gateRepo, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	r := &gateRepo{t: t, dir: t.TempDir()}
	r.git("init", "--quiet")
	r.git("symbolic-ref", "HEAD", "refs/heads/main")
	r.write(map[string]string{
		"observability/alerts-svc.yaml": `prometheusRules:
  rulesFolders:
  - alerts/svc-prometheusRule.yaml
  testDependencies:
  - recording-rules-svc.yaml
  outputBicep: ../dev-infrastructure/rules/generatedSvcAlertingRules.bicep
`,
		"observability/recording-rules-svc.yaml": `prometheusRules:
  rulesFolders:
  - recording-rules/svc-recordingRule.yaml
  outputBicep: ../dev-infrastructure/rules/generatedSvcRecordingRules.bicep
`,
		"observability/alerts/svc-prometheusRule.yaml":              svcAlertsBase,
		"observability/alerts/svc-prometheusRule_test.yaml":         svcAlertsTestBase,
		"observability/recording-rules/svc-recordingRule.yaml":      svcRecordingRules,
		"observability/recording-rules/svc-recordingRule_test.yaml": "rule_files:\n- svc-recordingRule.yaml\ntests: []\n",
		"observability/alert-metric-exemptions.yaml":                "exemptions: []\n",
		"svc/metrics.go": "package svc\n\nconst errorsMetric = \"svc_errors_total\"\n",
		"dev-infrastructure/rules/generatedSvcAlertingRules.bicep":  "// generated\n",
		"dev-infrastructure/rules/generatedSvcRecordingRules.bicep": "// generated\n",
		"dev-infrastructure/modules/metrics/inventory.bicep":        "resource inventory 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {\n  properties: {\n    rules: [\n      {\n        record: 'svc_inventory'\n        expression: 'vector(1)'\n      }\n    ]\n  }\n}\n",
	})
	return r, r.commit("base")
}

// mergePR commits changes on a branch and merges it into main with a merge
// commit, the way Prow prepares a presubmit checkout.
func (r *gateRepo) mergePR(files map[string]string, remove ...string) {
	r.t.Helper()
	r.git("checkout", "--quiet", "-b", "pr")
	for _, name := range remove {
		r.git("rm", "--quiet", name)
	}
	r.write(files)
	r.commit("pr")
	r.git("checkout", "--quiet", "main")
	r.git("merge", "--quiet", "--no-ff", "--no-edit", "pr")
}

// runGate runs the CLI the way the Makefile does, from the tooling directory
// of the repository, with the given Prow environment.
func (r *gateRepo) runGate(configs []string, env ...string) (string, int) {
	r.t.Helper()
	if len(configs) == 0 {
		configs = []string{"observability/alerts-svc.yaml", "observability/recording-rules-svc.yaml"}
	}
	cmd := exec.Command(os.Args[0], append([]string{
		"--verify-alert-metrics",
		"--exemptions-file", "observability/alert-metric-exemptions.yaml",
	}, configs...)...)
	cmd.Dir = r.dir
	cmd.Env = append(gitEnv(), append([]string{runMainEnv + "=1", "GOCOVERDIR=" + r.t.TempDir()}, env...)...)
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		require.True(r.t, errors.As(err, &exitErr), "running the CLI: %v", err)
		code = exitErr.ExitCode()
	}
	return string(out), code
}

func svcAlertsWith(extraRules string) string {
	return svcAlertsBase + extraRules
}

func TestVerifyAlertMetricsCLI(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pr         map[string]string
		remove     []string
		configs    []string
		env        func(base string) []string
		wantCode   int
		wantOutput []string
		notOutput  []string
	}{
		{
			name: "alert on an existing recording rule passes",
			pr: map[string]string{
				"observability/alerts/svc-prometheusRule.yaml": svcAlertsWith(`    - alert: SvcErrorRateHigh
      expr: svc:errors:rate5m > 10
      labels:
        severity: "3"
        component: svc
      annotations:
        summary: Service error rate is high
`),
			},
			wantCode: 0,
			wantOutput: []string{
				"(PULL_BASE_SHA)",
				"observability/alerts/svc-prometheusRule.yaml: group svc / alert SvcErrorRateHigh: svc:errors:rate5m (known on base)",
				"alert metric gate: PASS",
			},
		},
		{
			name: "alert on a recording rule added in the same PR fails",
			pr: map[string]string{
				"observability/recording-rules/svc-recordingRule.yaml": svcRecordingRules + `    - record: svc:errors:rate1h
      expr: sum by (cluster) (rate(svc_errors_total[1h]))
`,
				"observability/alerts/svc-prometheusRule.yaml": svcAlertsWith(`    - alert: SvcErrorBudgetBurn
      expr: svc:errors:rate1h > 10
      labels:
        severity: "3"
        component: svc
      annotations:
        summary: Service error budget burn
`),
			},
			wantCode: 1,
			wantOutput: []string{
				"ERROR: alert metric gate failed (base ",
				"    group svc / alert SvcErrorBudgetBurn\n      - svc:errors:rate1h  [recorded-in-same-pr]\n        recording rule added in observability/recording-rules/svc-recordingRule.yaml",
				`See docs/alerts.md "New metrics: use a separate PR".`,
				"add it to observability/alert-metric-exemptions.yaml",
			},
		},
		{
			name: "alert on instrumentation added in the same PR fails",
			pr: map[string]string{
				"svc/metrics.go": "package svc\n\nconst errorsMetric = \"svc_errors_total\"\nconst latencyMetric = \"svc_request_duration_seconds\"\n",
				"observability/alerts/svc-prometheusRule.yaml": svcAlertsWith(`    - alert: SvcLatencyHigh
      expr: histogram_quantile(0.99, sum by (le, cluster) (rate(svc_request_duration_seconds_bucket[5m]))) > 1
      labels:
        severity: "3"
        component: svc
      annotations:
        summary: Service latency is high
`),
			},
			wantCode: 1,
			wantOutput: []string{
				"- svc_request_duration_seconds_bucket  [introduced-in-same-pr]",
				"first appears in this change in svc/metrics.go (as svc_request_duration_seconds)",
			},
		},
		{
			name: "metric that only test data mentions is unknown",
			pr: map[string]string{
				"observability/alerts/svc-prometheusRule.yaml": svcAlertsWith(`    - alert: SvcExporterDown
      expr: svc_exporter_up == 0
      labels:
        severity: "3"
        component: svc
      annotations:
        summary: Service exporter is down
`),
				"observability/alerts/svc-prometheusRule_test.yaml": svcAlertsTestBase + `- interval: 1m
  input_series:
  - series: 'svc_exporter_up{cluster="c"}'
    values: "0x10"
  alert_rule_test: []
`,
			},
			wantCode:   1,
			wantOutput: []string{"- svc_exporter_up  [unknown-metric]", "no rule on the base branch records or references it"},
			notOutput:  []string{"introduced-in-same-pr"},
		},
		{
			name: "exempted metric passes",
			pr: map[string]string{
				"observability/alerts/svc-prometheusRule.yaml": svcAlertsWith(`    - alert: SvcExporterDown
      expr: svc_exporter_up == 0
      labels:
        severity: "3"
        component: svc
      annotations:
        summary: Service exporter is down
`),
				"observability/alert-metric-exemptions.yaml": `exemptions:
- metric: svc_exporter_up
  reason: Emitted in PROD by the upstream exporter
  jira: ARO-31213
`,
			},
			wantCode:   0,
			wantOutput: []string{"svc_exporter_up (exempted)", "alert metric gate: PASS"},
		},
		{
			name: "label and annotation changes pass without gating",
			pr: map[string]string{
				"observability/alerts/svc-prometheusRule.yaml": strings.Replace(strings.Replace(svcAlertsBase, `severity: "3"`, `severity: "2"`, 1), "summary: Service errors", "summary: Service errors are elevated", 1),
			},
			wantCode:   0,
			wantOutput: []string{"alert metric gate: 0 new or changed alert(s)", "alert metric gate: PASS"},
		},
		{
			name: "renamed configs do not make every alert new",
			pr: map[string]string{
				"observability/alerts-rp-svc.yaml": `prometheusRules:
  rulesFolders:
  - alerts/svc-prometheusRule.yaml
  testDependencies:
  - recording-rules-rp-svc.yaml
  outputBicep: ../dev-infrastructure/rules/generatedSvcAlertingRules.bicep
`,
				"observability/recording-rules-rp-svc.yaml": `prometheusRules:
  rulesFolders:
  - recording-rules/svc-recordingRule.yaml
  outputBicep: ../dev-infrastructure/rules/generatedSvcRecordingRules.bicep
`,
			},
			remove:     []string{"observability/alerts-svc.yaml", "observability/recording-rules-svc.yaml"},
			configs:    []string{"observability/alerts-rp-svc.yaml", "observability/recording-rules-rp-svc.yaml"},
			wantCode:   0,
			wantOutput: []string{"alert metric gate: 0 new or changed alert(s)", "alert metric gate: PASS"},
		},
		{
			name: "alert on a recording rule declared in Bicep passes",
			pr: map[string]string{
				"observability/alerts/svc-prometheusRule.yaml": svcAlertsWith(`    - alert: SvcInventoryMissing
      expr: svc_inventory unless on (cluster) group by (cluster) (svc:errors:rate5m)
      labels:
        severity: "3"
        component: svc
      annotations:
        summary: Service missing from the inventory
`),
			},
			wantCode:   0,
			wantOutput: []string{"svc_inventory (known on base)", "alert metric gate: PASS"},
		},
		{
			name: "metric that only a new dashboard mentions is unknown",
			pr: map[string]string{
				"observability/grafana-dashboards/svc.json": `{"panels": [{"targets": [{"expr": "svc_queue_depth"}]}]}` + "\n",
				"observability/alerts/svc-prometheusRule.yaml": svcAlertsWith(`    - alert: SvcQueueDeep
      expr: svc_queue_depth > 100
      labels:
        severity: "3"
        component: svc
      annotations:
        summary: Service queue is deep
`),
			},
			wantCode:   1,
			wantOutput: []string{"- svc_queue_depth  [unknown-metric]"},
			notOutput:  []string{"introduced-in-same-pr"},
		},
		{
			name: "rehearsals are skipped",
			pr: map[string]string{
				"observability/alerts/svc-prometheusRule.yaml": svcAlertsWith("    - alert: X\n      expr: unknown_metric > 0\n      labels:\n        severity: \"3\"\n        component: svc\n"),
			},
			env: func(string) []string {
				return []string{"JOB_NAME=rehearse-1234-pull-ci-Azure-ARO-HCP-main-observability-prometheus", "JOB_TYPE=presubmit", "PULL_BASE_SHA=0123456789012345678901234567890123456789"}
			},
			wantCode:   0,
			wantOutput: []string{"alert metric gate: SKIP: rehearsal run, no ARO-HCP base SHA"},
		},
		{
			name: "presubmit without PULL_BASE_SHA is an error",
			pr:   map[string]string{"README.md": "readme\n"},
			env: func(string) []string {
				return []string{"JOB_NAME=pull-ci-Azure-ARO-HCP-main-observability-prometheus", "JOB_TYPE=presubmit"}
			},
			wantCode:   1,
			wantOutput: []string{"JOB_TYPE=presubmit but PULL_BASE_SHA is not set"},
		},
		{
			name: "presubmit with a PULL_BASE_SHA that is not in the clone is an error",
			pr:   map[string]string{"README.md": "readme\n"},
			env: func(string) []string {
				return []string{"JOB_TYPE=presubmit", "PULL_BASE_SHA=0123456789012345678901234567890123456789"}
			},
			wantCode:   1,
			wantOutput: []string{"PULL_BASE_SHA=0123456789012345678901234567890123456789 is not present in the local clone"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, base := newGateRepo(t)
			repo.mergePR(tc.pr, tc.remove...)
			env := []string{"JOB_NAME=pull-ci-Azure-ARO-HCP-main-observability-prometheus", "JOB_TYPE=presubmit", "PULL_BASE_SHA=" + base}
			if tc.env != nil {
				env = tc.env(base)
			}

			out, code := repo.runGate(tc.configs, env...)
			assert.Equal(t, tc.wantCode, code, "exit code; output:\n%s", out)
			for _, want := range tc.wantOutput {
				assert.Contains(t, out, want)
			}
			for _, unwanted := range tc.notOutput {
				assert.NotContains(t, out, unwanted)
			}
			if tc.wantCode == 0 && tc.env == nil {
				assert.Contains(t, out, "alert metric gate: base "+base+" (PULL_BASE_SHA)")
			}
			assert.Empty(t, repo.git("status", "--short"), "the gate must not modify the repository")
		})
	}
}
