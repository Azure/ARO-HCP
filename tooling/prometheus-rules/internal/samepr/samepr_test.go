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
	recordsFile = "observability/recording-rules/foo-recordingRule.yaml"
	goFile      = "frontend/pkg/metrics/metrics.go"
	split       = "Please split this PR: add the metric/recording rule first, let it be promoted to PROD, then add the alert in a follow-up PR."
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

var (
	existingAlert = alertRule("FooErrorsHigh", "foo:errors:rate5m > 1")
	slowAlert     = alertRule("FooSlow", "histogram_quantile(0.99, sum by (le) (rate(foo_latency_seconds_bucket[5m]))) > 1")
	baseTree      = map[string]string{
		alertsFile:  ruleFile(existingAlert),
		recordsFile: ruleFile(recordRule("foo:errors:rate5m", "sum(rate(foo_errors_total[5m]))")),
		goFile:      "package metrics\n\nconst requests = \"frontend_requests_total\"\n",
	}
	// newRecords adds foo:errors:rate1h on line 11; newGoMetric adds foo_latency_seconds on line 4.
	newRecords  = ruleFile(recordRule("foo:errors:rate5m", "sum(rate(foo_errors_total[5m]))"), recordRule("foo:errors:rate1h", "sum(rate(foo_errors_total[1h]))"))
	newGoMetric = baseTree[goFile] + "const latency = \"foo_latency_seconds\"\n"
	violating   = map[string]string{recordsFile: newRecords, alertsFile: ruleFile(existingAlert, alertRule("FooErrorsSpike", "foo:errors:rate1h > 10"))}
)

func TestRun(t *testing.T) {
	for _, tc := range []struct {
		name         string
		head         map[string]string // files changed on top of baseTree; "" deletes the file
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
		name:    "new alert uses the histogram buckets of a new Go metric",
		head:    map[string]string{goFile: newGoMetric, alertsFile: ruleFile(existingAlert, slowAlert)},
		wantErr: "1 alert(s)",
		want:    []string{`alert "FooSlow"`, `uses "foo_latency_seconds"`, "(frontend/pkg/metrics/metrics.go:4).", split},
	}, {
		name: "recording rule moved to another file already exists on base",
		head: map[string]string{
			recordsFile: "",
			"observability/recording-rules/bar-recordingRule.yaml": ruleFile(recordRule("foo:errors:rate5m", "sum(rate(foo_errors_total[5m]))")),
			alertsFile: ruleFile(existingAlert, alertRule("FooErrorsCritical", "foo:errors:rate5m > 10")),
		},
		want: []string{"PASS (1 alerts checked, 1 record/metric names added in PR)"},
	}, {
		name: "recording rule added only in a promtool test file is ignored",
		head: map[string]string{
			"observability/alerts/foo-prometheusRule_test.yaml": "# record: foo:test_only:rate5m\n",
			alertsFile: ruleFile(existingAlert, alertRule("FooTestOnly", "foo:test_only:rate5m > 1")),
		},
		want: []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name:    "recording rule added in hand-written Bicep",
		head:    map[string]string{"dev-infrastructure/modules/metrics/foo-rules.bicep": "rules: [\n  {\n    record: 'foo:bicep:rate5m'\n  }\n]\n", alertsFile: ruleFile(existingAlert, alertRule("FooBicep", "foo:bicep:rate5m > 1"))},
		wantErr: "1 alert(s)",
		want:    []string{`uses "foo:bicep:rate5m"`, "(dev-infrastructure/modules/metrics/foo-rules.bicep:3).", split},
	}, {
		name: "recording rule in generated Bicep is ignored",
		head: map[string]string{"dev-infrastructure/modules/metrics/rules/generatedRecordingRules.bicep": "record: 'foo:generated:rate5m'\n", alertsFile: ruleFile(existingAlert, alertRule("FooGenerated", "foo:generated:rate5m > 1"))},
		want: []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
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
			head := maps.Clone(baseTree)
			for file, content := range tc.head {
				if content == "" {
					delete(head, file)
				} else {
					head[file] = content
				}
			}
			repo := fakeRepo{base: baseTree, head: head, noOriginMain: tc.noOriginMain}

			var out bytes.Buffer
			err := Run(&out, repo.git, func(key string) string { return env[key] }, env["BASE_REF"])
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

// fakeRepo answers the git commands that Run uses from two in-memory trees,
// the commit "base" and HEAD.
type fakeRepo struct {
	base, head   map[string]string
	noOriginMain bool
}

func (r fakeRepo) git(args ...string) (string, error) {
	switch args[0] {
	case "cat-file": // cat-file -e <rev>^{commit}
		if args[2] == "base^{commit}" {
			return "", nil
		}
	case "merge-base": // merge-base HEAD origin/main
		if args[2] == "origin/main" && !r.noOriginMain {
			return "base\n", nil
		}
	case "show": // show <rev>:<path>
		rev, file, _ := strings.Cut(args[1], ":")
		if content, ok := map[string]map[string]string{"base": r.base, "HEAD": r.head}[rev][file]; ok {
			return content, nil
		}
	case "diff":
		return r.diff(slices.Contains(args, "--name-only")), nil
	case "grep": // grep <flags> -E <name>|<name>... base -- :/
		var found []string
		for _, name := range strings.Split(args[slices.Index(args, "-E")+1], "|") {
			if inTree(r.base, name) {
				found = append(found, name)
			}
		}
		return strings.Join(found, "\n"), nil
	}
	return "", fmt.Errorf("fake git cannot run: git %s", strings.Join(args, " "))
}

// diff renders `git diff --name-only`, or a `git diff -U0 --no-prefix` that
// adds every HEAD line missing from base as its own hunk.
func (r fakeRepo) diff(nameOnly bool) string {
	var b strings.Builder
	for _, file := range slices.Sorted(maps.Keys(r.head)) {
		old, inBase := r.base[file]
		switch {
		case inBase && old == r.head[file]:
		case nameOnly:
			fmt.Fprintln(&b, file)
		default:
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
	}
	return b.String()
}

func inTree(tree map[string]string, word string) bool {
	re := regexp.MustCompile(`(^|[^A-Za-z0-9_])` + regexp.QuoteMeta(word) + `($|[^A-Za-z0-9_])`)
	for _, content := range tree {
		if re.MatchString(content) {
			return true
		}
	}
	return false
}

func TestRunWithGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	writeRules := func(rules ...string) {
		t.Helper()
		file := filepath.Join(dir, alertsFile)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte(ruleFile(rules...)), 0o644))
	}
	record := recordRule("foo:errors:rate5m", "sum(rate(foo_errors_total[5m]))")
	newRecord := recordRule("foo:errors:rate1h", "sum(rate(foo_errors_total[1h]))")

	run("init", "-q")
	writeRules(record, existingAlert)
	run("add", "-A")
	run("commit", "-q", "-m", "base")
	base := strings.TrimSpace(run("rev-parse", "HEAD"))

	for _, tc := range []struct {
		name    string
		rules   []string
		wantErr bool
		want    []string
	}{{
		name:  "alert-only edit",
		rules: []string{record, alertRule("FooErrorsHigh", "foo:errors:rate5m > 5")},
		want:  []string{"PASS (1 alerts checked, 0 record/metric names added in PR)"},
	}, {
		name:    "new recording rule and an alert using it",
		rules:   []string{record, existingAlert, newRecord, alertRule("FooErrorsSpike", "foo:errors:rate1h > 10")},
		wantErr: true,
		want:    []string{`alert "FooErrorsSpike"`, `uses "foo:errors:rate1h"`, "(observability/alerts/foo-prometheusRule.yaml:13).", split},
	}, {
		name:  "new recording rule only",
		rules: []string{record, existingAlert, newRecord},
		want:  []string{"PASS (0 alerts checked, 1 record/metric names added in PR)"},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			// Not "head": on case-insensitive filesystems (macOS APFS) a
			// branch named "head" collides with the HEAD symref and makes
			// every git command warn "refname 'HEAD' is ambiguous".
			run("checkout", "-q", "-B", "pr-branch", base)
			writeRules(tc.rules...)
			run("commit", "-q", "-am", tc.name)

			git, err := ExecGit(dir)
			require.NoError(t, err)
			var out bytes.Buffer
			err = Run(&out, git, func(string) string { return "" }, base)
			require.Equal(t, tc.wantErr, err != nil, "err: %v\noutput:\n%s", err, out.String())
			for _, want := range tc.want {
				require.Contains(t, out.String(), want)
			}
			require.Empty(t, run("status", "--short"), "the check must not change the working tree")
		})
	}
}
