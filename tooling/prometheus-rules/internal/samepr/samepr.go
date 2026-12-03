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

// Package samepr fails a PR whose new or changed alert uses a recording rule or
// metric that the same PR adds: such an alert cannot be tuned against PROD data
// before it ships. See docs/alerts.md "New metrics: use a separate PR".
package samepr

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	"sigs.k8s.io/yaml"
)

const splitMessage = `Please split this PR: add the metric/recording rule first, let it be promoted to PROD, then add the alert in a follow-up PR.
See docs/alerts.md "New metrics: use a separate PR".`

var (
	recordRE   = regexp.MustCompile(`record:\s*['"]?([A-Za-z_:][A-Za-z0-9_:]*)`)
	goMetricRE = regexp.MustCompile(`"([A-Za-z_:][A-Za-z0-9_:]*)"`)
	tokenRE    = regexp.MustCompile(`[A-Za-z_:][A-Za-z0-9_:]*`)
	hunkRE     = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)`)
)

// Git runs git with the given arguments and returns its standard output.
type Git func(args ...string) (string, error)

// ExecGit returns a Git that runs at the top level of the repository containing dir.
func ExecGit(dir string) (Git, error) {
	top, err := runGit(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	top = strings.TrimSpace(top)
	return func(args ...string) (string, error) { return runGit(top, args...) }, nil
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && args[0] == "grep" && exitErr.ExitCode() == 1 {
		return "", nil // git grep exits 1 when nothing matches
	}
	if errors.As(err, &exitErr) {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(exitErr.Stderr)))
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

type alert struct{ name, file, expr string }

type violation struct {
	alert          alert
	token, metric  string // token is how the alert spells metric, e.g. foo_bucket for foo
	metricLocation string
}

// Run compares HEAD with its base commit and writes a report to w. It returns an
// error if a new or changed alert uses a name added since the base, or if the
// check cannot run. A non-empty baseRef overrides how the base is chosen.
func Run(w io.Writer, git Git, getenv func(string) string, baseRef string) error {
	base, skip, err := resolveBase(git, getenv, baseRef)
	if err != nil {
		return err
	}
	if skip != "" {
		fmt.Fprintln(w, skip)
		return nil
	}
	fmt.Fprintf(w, "alert metric check: comparing HEAD with base %s\n", base)

	diff, err := git("diff", "-U0", "--no-color", "--no-ext-diff", "--no-renames", "--no-prefix", base+"...HEAD")
	if err != nil {
		return err
	}
	added := addedNames(diff)
	alerts, err := changedAlerts(git, base)
	if err != nil {
		return err
	}

	// Checking every added name against base is slow for big Go diffs, so only
	// check the ones a selected alert uses. Names found at base are not new.
	candidates := findCandidates(alerts, added)
	var names []string
	for _, c := range candidates {
		names = append(names, c.token, c.metric)
	}
	existing, err := existingAtBase(git, base, names)
	if err != nil {
		return err
	}
	var violations []violation
	for _, c := range candidates {
		if !existing[c.token] && !existing[c.metric] {
			violations = append(violations, c)
		}
	}

	if len(violations) == 0 {
		fmt.Fprintf(w, "alert metric check: PASS (%d alerts checked, %d record/metric names added in PR)\n", len(alerts), len(added))
		return nil
	}
	for _, v := range violations {
		fmt.Fprintf(w, "ERROR: alert %q (%s)\n       uses %q, which is added in this same PR\n       (%s).\n\n",
			v.alert.name, v.alert.file, v.metric, v.metricLocation)
	}
	fmt.Fprintln(w, splitMessage)
	return fmt.Errorf("%d alert(s) use a metric or recording rule added in the same PR", len(violations))
}

// resolveBase returns the base commit, or a message explaining why the check is skipped.
func resolveBase(git Git, getenv func(string) string, baseRef string) (base, skip string, err error) {
	jobType := getenv("JOB_TYPE")
	switch {
	case baseRef != "":
		return baseRef, "", nil
	case strings.HasPrefix(getenv("JOB_NAME"), "rehearse-"):
		return "", "alert metric check: SKIP (openshift/release rehearsal " + getenv("JOB_NAME") + ")", nil
	case jobType != "" && jobType != "presubmit":
		return "", "alert metric check: SKIP (JOB_TYPE=" + jobType + ")", nil
	case jobType == "presubmit":
		sha := getenv("PULL_BASE_SHA")
		if sha == "" {
			return "", "", errors.New("JOB_TYPE=presubmit but PULL_BASE_SHA is not set")
		}
		if _, err := git("cat-file", "-e", sha+"^{commit}"); err != nil {
			return "", "", fmt.Errorf("PULL_BASE_SHA %q is not a commit in this clone: %w", sha, err)
		}
		return sha, "", nil
	}
	out, err := git("merge-base", "HEAD", "origin/main")
	if err != nil {
		return "", fmt.Sprintf("WARNING: alert metric check skipped: no base commit (%v); set BASE_REF to run it", err), nil
	}
	return strings.TrimSpace(out), "", nil
}

// addedNames maps each recording rule name and metric-like Go string on an added
// line of a `git diff -U0 --no-prefix` to where it was first added (file:line).
func addedNames(diff string) map[string]string {
	names := map[string]string{}
	file, line, inHunk, records, goFile := "", 0, false, false, false
	for _, text := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(text, "diff --git "):
			inHunk = false
		case !inHunk && strings.HasPrefix(text, "+++ "):
			file = strings.TrimPrefix(text, "+++ ")
			// Generated Bicep repeats the YAML rules; promtool test files are not rules.
			generated, _ := path.Match("generated*.bicep", path.Base(file))
			records = !generated && !strings.HasSuffix(file, "_test.yaml")
			goFile = strings.HasSuffix(file, ".go")
		case strings.HasPrefix(text, "@@"):
			inHunk = true
			if m := hunkRE.FindStringSubmatch(text); m != nil {
				line, _ = strconv.Atoi(m[1])
			}
		case inHunk && strings.HasPrefix(text, "+"):
			var matches [][]string
			if records {
				matches = recordRE.FindAllStringSubmatch(text[1:], -1)
			}
			if goFile {
				// Noisy on purpose: only names that an alert also uses matter.
				matches = append(matches, goMetricRE.FindAllStringSubmatch(text[1:], -1)...)
			}
			for _, m := range matches {
				if _, ok := names[m[1]]; !ok {
					names[m[1]] = fmt.Sprintf("%s:%d", file, line)
				}
			}
			line++
		}
	}
	return names
}

// changedAlerts returns the alerts that are new, or whose expr changed, in the
// PrometheusRule files added or modified since base.
func changedAlerts(git Git, base string) ([]alert, error) {
	out, err := git("diff", "--name-only", "--diff-filter=AM", "--no-renames", base+"...HEAD")
	if err != nil {
		return nil, err
	}
	// An alert is unchanged if base has an alert with the same name and the same
	// expr, ignoring whitespace. Names can repeat (e.g. one rule per severity).
	key := func(r monitoringv1.Rule) string {
		return r.Alert + "\x00" + strings.Join(strings.Fields(r.Expr.String()), " ")
	}
	var alerts []alert
	for _, file := range strings.Split(strings.TrimSpace(out), "\n") {
		if ext := path.Ext(file); (ext != ".yaml" && ext != ".yml") || strings.HasSuffix(file, "_test.yaml") {
			continue
		}
		head, err := git("show", "HEAD:"+file)
		if err != nil {
			return nil, err
		}
		old, _ := git("show", base+":"+file) // a file missing at base has no base alerts
		unchanged := map[string]bool{}
		for _, r := range rules(old) {
			unchanged[key(r)] = true
		}
		for _, r := range rules(head) {
			if r.Alert != "" && !unchanged[key(r)] {
				alerts = append(alerts, alert{name: r.Alert, file: file, expr: r.Expr.String()})
			}
		}
	}
	return alerts, nil
}

// rules returns the rules of a PrometheusRule document. Anything else, including
// YAML that does not parse, has no rules to check.
func rules(content string) []monitoringv1.Rule {
	var pr monitoringv1.PrometheusRule
	if err := yaml.Unmarshal([]byte(content), &pr); err != nil || pr.Kind != "PrometheusRule" {
		return nil
	}
	var out []monitoringv1.Rule
	for _, g := range pr.Spec.Groups {
		out = append(out, g.Rules...)
	}
	return out
}

// findCandidates returns each alert/name pair where an expr token, or the token
// without a histogram suffix, is a name added in the PR.
func findCandidates(alerts []alert, added map[string]string) []violation {
	var out []violation
	seen := map[string]bool{}
	for _, a := range alerts {
		for _, token := range tokenRE.FindAllString(a.expr, -1) {
			for _, suffix := range []string{"", "_bucket", "_count", "_sum"} {
				metric, ok := strings.CutSuffix(token, suffix)
				location, isAdded := added[metric]
				key := a.file + "\x00" + a.name + "\x00" + metric
				if ok && isAdded && !seen[key] {
					seen[key] = true
					out = append(out, violation{alert: a, token: token, metric: metric, metricLocation: location})
				}
			}
		}
	}
	return out
}

// existingAtBase reports which names occur as a whole word anywhere in the base tree.
func existingAtBase(git Git, base string, names []string) (map[string]bool, error) {
	found := map[string]bool{}
	if len(names) == 0 {
		return found, nil
	}
	// One alternation is far faster than one -e per name (git tries every -e
	// pattern on every line). Names only contain [A-Za-z0-9_:]: nothing to escape.
	slices.Sort(names)
	pattern := strings.Join(slices.Compact(names), "|")
	out, err := git("grep", "-I", "-h", "-o", "-w", "-E", pattern, base, "--", ":/")
	if err != nil {
		return nil, err
	}
	for _, name := range strings.Fields(out) {
		found[name] = true
	}
	return found, nil
}
