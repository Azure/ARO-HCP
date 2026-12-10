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
// metric that the same PR adds, or that makes an existing recording rule use such
// a metric while an alert uses that recording rule: the alert cannot be tuned
// against PROD data before it ships. See docs/alerts.md "New metrics: use a
// separate PR".
package samepr

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/yaml"
)

const splitMessage = `Please split this PR: add the metric/recording rule first, let it be promoted to PROD, then make the alert or recording rule use it in a follow-up PR.
See docs/alerts.md "New metrics: use a separate PR".`

const excludeTestdata = ":(exclude,glob)**/testdata/**"

var (
	// recordRE finds recording rules in hand-written Bicep, which is not parsed.
	// In rule YAML it only points at the line of a rule read from the parsed file.
	recordRE   = regexp.MustCompile(`record:\s*['"]?([A-Za-z_:][A-Za-z0-9_:]*)`)
	goMetricRE = regexp.MustCompile(`"([A-Za-z_:][A-Za-z0-9_:]*)"`)
	nameRE     = regexp.MustCompile(`^[A-Za-z_:][A-Za-z0-9_:]*$`)
	hunkRE     = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)`)
	actionRE   = regexp.MustCompile(`\{\{.*?\}\}`)
)

// upstreamFiles are regenerated wholesale from a pinned upstream release (see
// observability/Makefile). A version bump that adds a recording rule and an alert
// using it cannot be split into two PRs, so neither their recording rules nor
// their alerts take part in the check.
var upstreamFiles = []string{"kubernetesControlPlane-prometheusRule*"}

// histogramSuffixes are the series names under which a Go histogram or summary
// named foo is queried: foo, foo_bucket, foo_count and foo_sum.
var histogramSuffixes = []string{"", "_bucket", "_count", "_sum"}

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
	if errors.As(err, &exitErr) {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(exitErr.Stderr)))
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

// rule is an alert or recording rule and the metric names its expr selects.
type rule struct {
	name, file string // name is the alert name or the recorded metric name
	alert      bool
	uses       []string
}

// use is a name that a rule uses and the PR adds. token is how the rule spells
// metric, e.g. foo_bucket for foo.
type use struct{ token, metric, location string }

// taint explains how the data of a recording rule changes in the PR.
type taint struct {
	via []string // recording rules from this one to the changed one, this one first
	use use      // the added name that the changed recording rule now uses
}

type violation struct {
	alert rule
	via   []string // set when the alert uses the name through changed recording rules
	use   use
}

// pr is what a PR changes, read from git objects only.
type pr struct {
	alerts      []rule            // alerts that are new, or whose expr changed
	definitions []rule            // recording rules that are new, or whose expr changed
	added       map[string]string // names the PR adds, and where (file:line)
}

// Run compares HEAD with its base commit and writes a report to w. It returns an
// error if an alert uses a name added since the base (see the package comment),
// or if the check cannot run. getenv reads BASE_REF, JOB_NAME, JOB_TYPE and
// PULL_BASE_SHA to choose the base commit.
func Run(w io.Writer, git Git, getenv func(string) string) error {
	base, skip, err := resolveBase(git, getenv)
	if err != nil {
		return err
	}
	if skip != "" {
		fmt.Fprintln(w, skip)
		return nil
	}
	fmt.Fprintf(w, "alert metric check: comparing HEAD with base %s\n", base)

	p, err := compare(git, base)
	if err != nil {
		return err
	}

	// Checking every added name against base is slow for big Go diffs, so only
	// check the ones that a selected alert or recording rule uses. Names found at
	// base are not new.
	var names []string
	for _, r := range slices.Concat(p.alerts, p.definitions) {
		for _, u := range addedUses(r, p.added) {
			names = append(names, u.token, u.metric)
			if !r.alert {
				names = append(names, r.name) // tells a changed recording rule from a new one
			}
		}
	}
	existing, err := existingAtBase(git, base, names)
	if err != nil {
		return err
	}
	isNew := func(u use) bool { return !existing[u.token] && !existing[u.metric] }

	var violations []violation
	seen := map[string]bool{}
	for _, a := range p.alerts {
		for _, u := range addedUses(a, p.added) {
			key := a.file + "\x00" + a.name + "\x00" + u.metric
			if isNew(u) && !seen[key] {
				seen[key] = true
				violations = append(violations, violation{alert: a, use: u})
			}
		}
	}

	// A recording rule that exists at base but now uses a new name changes the
	// data of every alert that uses it, even of an alert that did not change. A
	// new recording rule is fine on its own: an alert that uses it is new or
	// changed, and was checked above.
	changed := map[string]taint{}
	for _, d := range p.definitions {
		for _, u := range addedUses(d, p.added) {
			if _, done := changed[d.name]; !done && existing[d.name] && isNew(u) {
				changed[d.name] = taint{via: []string{d.name}, use: u}
			}
		}
	}
	indirect, err := alertsUsing(git, changed)
	if err != nil {
		return err
	}
	violations = append(violations, indirect...)

	if len(violations) == 0 {
		fmt.Fprintf(w, "alert metric check: PASS (%d alerts checked, %d record/metric names added in PR)\n", len(p.alerts), len(p.added))
		return nil
	}
	for _, v := range violations {
		fmt.Fprintf(w, "ERROR: alert %q (%s)\n", v.alert.name, v.alert.file)
		if len(v.via) == 0 {
			fmt.Fprintf(w, "       uses %q, which is added in this same PR\n", v.use.metric)
		} else {
			fmt.Fprintf(w, "       uses recording rule %q", v.via[0])
			for _, record := range v.via[1:] {
				fmt.Fprintf(w, ", which uses %q", record)
			}
			fmt.Fprintf(w, ",\n       whose expr this PR changes to use %q, which is added in this same PR\n", v.use.metric)
		}
		fmt.Fprintf(w, "       (%s).\n\n", v.use.location)
	}
	fmt.Fprintln(w, splitMessage)
	return fmt.Errorf("%d alert(s) use a metric or recording rule added in the same PR", len(violations))
}

// resolveBase returns the base commit, or a message explaining why the check is skipped.
func resolveBase(git Git, getenv func(string) string) (base, skip string, err error) {
	baseRef, jobType := getenv("BASE_REF"), getenv("JOB_TYPE")
	switch {
	case baseRef != "":
		if err := isCommit(git, baseRef); err != nil {
			return "", "", fmt.Errorf("BASE_REF %q is not a commit in this clone: %w", baseRef, err)
		}
		// A BASE_REF such as upstream/main can have advanced past the branch
		// point. Compare with the merge base, which the diffs use too, so
		// that every stage reads files from the same commit.
		mb, err := git("merge-base", baseRef, "HEAD")
		if err != nil {
			return "", "", fmt.Errorf("BASE_REF %q shares no history with HEAD: %w", baseRef, err)
		}
		return strings.TrimSpace(mb), "", nil
	case strings.HasPrefix(getenv("JOB_NAME"), "rehearse-"):
		return "", "alert metric check: SKIP (openshift/release rehearsal " + getenv("JOB_NAME") + ")", nil
	case jobType != "" && jobType != "presubmit":
		return "", "alert metric check: SKIP (JOB_TYPE=" + jobType + ")", nil
	case jobType == "presubmit":
		sha := getenv("PULL_BASE_SHA")
		if sha == "" {
			return "", "", errors.New("JOB_TYPE=presubmit but PULL_BASE_SHA is not set")
		}
		if err := isCommit(git, sha); err != nil {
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

func isCommit(git Git, rev string) error {
	_, err := git("cat-file", "-e", rev+"^{commit}")
	return err
}

// compare returns the alerts and recording rules that are new or changed since
// base, in PrometheusRule YAML, and the names the PR adds: recording rules
// (PrometheusRule YAML and hand-written Bicep), metric-like Go strings and
// kube-state-metrics custom resource metrics.
func compare(git Git, base string) (pr, error) {
	p := pr{added: map[string]string{}}
	add := func(name, location string) {
		if _, ok := p.added[name]; !ok {
			p.added[name] = location
		}
	}

	out, err := git("diff", "--name-status", "--no-renames", base+"...HEAD")
	if err != nil {
		return p, err
	}
	// Recording rules and kube-state-metrics metrics are compared across all
	// changed files, so moving one to another file does not add it.
	type record struct {
		rule          monitoringv1.Rule
		file, content string
	}
	var headRecords []record
	var headMetrics []use
	baseRecords, baseDefinitions, baseMetrics := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		status, file, _ := strings.Cut(line, "\t")
		if ext := path.Ext(file); (ext != ".yaml" && ext != ".yml") || skipped(file) {
			continue
		}
		var head, old string // a file that does not exist is empty
		if status != "D" {
			if head, err = git("show", "HEAD:"+file); err != nil {
				return p, err
			}
		}
		if status != "A" {
			if old, err = git("show", base+":"+file); err != nil {
				return p, err
			}
		}
		headRules, err := parseRules(head)
		if err != nil {
			return p, fmt.Errorf("%s at HEAD: %w", file, err)
		}
		baseRules, err := parseRules(old)
		if err != nil {
			return p, fmt.Errorf("%s at %s: %w", file, base, err)
		}

		// An alert is unchanged if base has an alert with the same name and the
		// same expr, ignoring whitespace. Names can repeat (e.g. one rule per severity).
		unchanged := map[string]bool{}
		for _, r := range baseRules {
			unchanged[key(r)] = true
			if r.Record != "" {
				baseRecords[r.Record] = true
				baseDefinitions[key(r)] = true
			}
		}
		for _, r := range headRules {
			switch {
			case r.Alert != "" && !unchanged[key(r)]:
				a, err := newRule(r, file)
				if err != nil {
					return p, err
				}
				p.alerts = append(p.alerts, a)
			case r.Record != "":
				headRecords = append(headRecords, record{rule: r, file: file, content: head})
			}
		}

		headKSM, err := ksmMetrics(head)
		if err != nil {
			return p, fmt.Errorf("%s at HEAD: kube-state-metrics custom resource configuration does not parse: %w", file, err)
		}
		baseKSM, err := ksmMetrics(old)
		if err != nil {
			return p, fmt.Errorf("%s at %s: kube-state-metrics custom resource configuration does not parse: %w", file, base, err)
		}
		for _, m := range baseKSM {
			baseMetrics[m.name] = true
		}
		for _, m := range headKSM {
			headMetrics = append(headMetrics, use{metric: m.name, location: location(file, m.line) + ", a kube-state-metrics custom resource metric"})
		}
	}
	for _, r := range headRecords {
		if !baseDefinitions[key(r.rule)] {
			d, err := newRule(r.rule, r.file)
			if err != nil {
				return p, err
			}
			p.definitions = append(p.definitions, d)
		}
		if !baseRecords[r.rule.Record] {
			add(r.rule.Record, location(r.file, recordLine(r.content, r.rule.Record)))
		}
	}
	for _, m := range headMetrics {
		if !baseMetrics[m.metric] {
			add(m.metric, m.location)
		}
	}

	diff, err := git("diff", "-U0", "--no-color", "--no-ext-diff", "--no-renames", "--no-prefix", base+"...HEAD", "--", "*.go", "*.bicep")
	if err != nil {
		return p, err
	}
	forAddedLines(diff, func(file string, line int, text string) {
		var matches [][]string
		switch path.Ext(file) {
		case ".go":
			// Noisy on purpose: only names that an alert also uses matter. Tests
			// do not add metrics.
			if !strings.HasSuffix(file, "_test.go") {
				matches = goMetricRE.FindAllStringSubmatch(text, -1)
			}
		case ".bicep":
			// Generated Bicep repeats the rule YAML.
			generated, _ := path.Match("generated*.bicep", path.Base(file))
			if !generated && !strings.HasPrefix(strings.TrimSpace(text), "//") {
				matches = recordRE.FindAllStringSubmatch(text, -1)
			}
		}
		for _, m := range matches {
			add(m[1], location(file, line))
		}
	})
	return p, nil
}

// skipped reports whether a file takes no part in the check: promtool test files
// and testdata fixtures are not deployed rules, and upstream rule files are
// regenerated wholesale.
func skipped(file string) bool {
	if strings.HasSuffix(file, "_test.yaml") {
		return true
	}
	for _, dir := range strings.Split(file, "/") {
		if dir == "testdata" {
			return true
		}
	}
	for _, pattern := range upstreamFiles {
		if upstream, _ := path.Match(pattern, path.Base(file)); upstream {
			return true
		}
	}
	return false
}

// parseRules returns the rules of a PrometheusRule document. Other YAML, and files
// that are not YAML at all such as Helm templates, have no rules. The kind is
// read on its own first, so that a PrometheusRule that does not parse is an error
// rather than a file without rules, which would make each of its alerts look new.
func parseRules(content string) ([]monitoringv1.Rule, error) {
	var typeMeta metav1.TypeMeta
	if yaml.Unmarshal([]byte(content), &typeMeta) != nil || typeMeta.Kind != "PrometheusRule" {
		return nil, nil
	}
	var pr monitoringv1.PrometheusRule
	if err := yaml.Unmarshal([]byte(content), &pr); err != nil {
		return nil, fmt.Errorf("PrometheusRule does not parse: %w", err)
	}
	var out []monitoringv1.Rule
	for _, g := range pr.Spec.Groups {
		out = append(out, g.Rules...)
	}
	return out, nil
}

// key identifies a rule by kind, name and expr, ignoring whitespace in the expr.
func key(r monitoringv1.Rule) string {
	return r.Alert + "\x00" + r.Record + "\x00" + strings.Join(strings.Fields(r.Expr.String()), " ")
}

// newRule returns r and the metric names its expr selects.
func newRule(r monitoringv1.Rule, file string) (rule, error) {
	out, kind := rule{name: r.Record, file: file}, "recording rule"
	if r.Alert != "" {
		out.name, out.alert, kind = r.Alert, true, "alert"
	}
	uses, err := metricNames(r.Expr.String())
	if err != nil {
		return rule{}, fmt.Errorf("%s %q (%s): expr is not valid PromQL: %w", kind, out.name, file, err)
	}
	out.uses = uses
	return out, nil
}

// metricNames returns the metric names that a PromQL expression selects: the
// names of its vector selectors, including {__name__="..."}. Label names and
// values, such as by (...) labels or a new label value in a matcher, are not
// metric names.
func metricNames(expr string) ([]string, error) {
	parsed, err := parser.NewParser(parser.Options{}).ParseExpr(expr)
	if err != nil {
		return nil, err
	}
	var names []string
	parser.Inspect(parsed, func(node parser.Node, _ []parser.Node) error {
		selector, ok := node.(*parser.VectorSelector)
		if !ok {
			return nil
		}
		if selector.Name != "" {
			names = append(names, selector.Name)
		}
		for _, m := range selector.LabelMatchers {
			if m.Name != model.MetricNameLabel {
				continue
			}
			switch m.Type {
			case labels.MatchEqual:
				names = append(names, m.Value)
			case labels.MatchRegexp:
				// {__name__=~"foo|bar"} selects foo and bar. A name split out
				// of the alternation must match the whole matcher: nothing
				// split out of {__name__=~"other_(foo|new_metric|bar)"} is a
				// metric name, because the matcher selects other_foo,
				// other_new_metric and other_bar.
				re, err := regexp.Compile("^(?:" + m.Value + ")$")
				if err != nil {
					return err
				}
				for _, alternative := range strings.Split(m.Value, "|") {
					if nameRE.MatchString(alternative) && re.MatchString(alternative) {
						names = append(names, alternative)
					}
				}
			}
		}
		return nil
	})
	slices.Sort(names)
	return slices.Compact(names), nil
}

// addedUses returns the names that r uses and the PR adds, matching a token such
// as foo_bucket to an added histogram foo.
func addedUses(r rule, added map[string]string) []use {
	var out []use
	for _, token := range r.uses {
		for _, suffix := range histogramSuffixes {
			metric, ok := strings.CutSuffix(token, suffix)
			if location, isAdded := added[metric]; ok && isAdded {
				out = append(out, use{token: token, metric: metric, location: location})
			}
		}
	}
	return out
}

// alertsUsing returns a violation for each alert at HEAD that uses a changed
// recording rule, directly or through other recording rules, which changed then
// also taints.
func alertsUsing(git Git, changed map[string]taint) ([]violation, error) {
	var out []violation
	read := map[string][]rule{} // HEAD rule files read so far
	frontier := slices.Sorted(maps.Keys(changed))
	for len(frontier) > 0 {
		files, err := grep(git, "-l", "-w", "-E", strings.Join(frontier, "|"), "HEAD", "--", "*.yaml", "*.yml")
		if err != nil {
			return nil, err
		}
		var next []string
		for _, line := range strings.Split(strings.TrimSpace(files), "\n") {
			file := strings.TrimPrefix(line, "HEAD:")
			if file == "" || skipped(file) {
				continue
			}
			rules, ok := read[file]
			if !ok {
				if rules, err = readRules(git, "HEAD", file); err != nil {
					return nil, err
				}
				read[file] = rules
			}
			for _, r := range rules {
				for _, name := range r.uses {
					t, tainted := changed[name]
					if !tainted || !slices.Contains(frontier, name) {
						continue
					}
					if r.alert {
						out = append(out, violation{alert: r, via: t.via, use: t.use})
					} else if _, done := changed[r.name]; !done {
						changed[r.name] = taint{via: append([]string{r.name}, t.via...), use: t.use}
						next = append(next, r.name)
					}
				}
			}
		}
		frontier = next
	}
	return out, nil
}

// readRules returns the alerts and recording rules in a file at rev.
func readRules(git Git, rev, file string) ([]rule, error) {
	content, err := git("show", rev+":"+file)
	if err != nil {
		return nil, err
	}
	rules, err := parseRules(content)
	if err != nil {
		return nil, fmt.Errorf("%s at %s: %w", file, rev, err)
	}
	var out []rule
	for _, r := range rules {
		if r.Alert == "" && r.Record == "" {
			continue
		}
		converted, err := newRule(r, file)
		if err != nil {
			return nil, err
		}
		out = append(out, converted)
	}
	return out, nil
}

// existingAtBase reports which names occur as complete metric names in the base tree outside testdata.
func existingAtBase(git Git, base string, names []string) (map[string]bool, error) {
	found := map[string]bool{}
	if len(names) == 0 {
		return found, nil
	}
	// One alternation is far faster than one -e per name (git tries every -e
	// pattern on every line). Names only contain [A-Za-z0-9_:]: nothing to escape.
	slices.Sort(names)
	pattern := strings.Join(slices.Compact(names), "|")
	out, err := grep(git, "-I", "-h", "-E", pattern, base, "--", ":/", excludeTestdata)
	if err != nil {
		return nil, err
	}
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[name] = true
	}
	// Keep ':' inside a metric name and split at each delimiter so both names
	// in an expression such as foo_total/bar_total can be found.
	for token := range strings.FieldsFuncSeq(out, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == ':')
	}) {
		if wanted[token] {
			found[token] = true
		}
	}
	return found, nil
}

// grep runs git grep. It exits 1 when nothing matches: no output, not an error.
func grep(git Git, args ...string) (string, error) {
	out, err := git(append([]string{"grep"}, args...)...)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return "", nil
	}
	return out, err
}

// forAddedLines calls fn with the file, line number and text of each line that a
// `git diff -U0 --no-prefix` adds.
func forAddedLines(diff string, fn func(file string, line int, text string)) {
	file, line, inHunk := "", 0, false
	for _, text := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(text, "diff --git "):
			inHunk = false
		case !inHunk && strings.HasPrefix(text, "+++ "):
			file = strings.TrimPrefix(text, "+++ ")
		case strings.HasPrefix(text, "@@"):
			inHunk = true
			if m := hunkRE.FindStringSubmatch(text); m != nil {
				line, _ = strconv.Atoi(m[1])
			}
		case inHunk && strings.HasPrefix(text, "+"):
			fn(file, line, text[1:])
			line++
		}
	}
}

// recordLine returns the line of content that defines the recording rule name, or 0.
func recordLine(content, name string) int {
	for i, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, m := range recordRE.FindAllStringSubmatch(line, -1) {
			if m[1] == name {
				return i + 1
			}
		}
	}
	return 0
}

func location(file string, line int) string {
	if line == 0 {
		return file
	}
	return fmt.Sprintf("%s:%d", file, line)
}

// ksmMetric is a kube-state-metrics custom resource metric and the line that
// defines it, or 0.
type ksmMetric struct {
	name string
	line int
}

// ksmMetrics returns the custom resource metrics that kube-state-metrics
// generates from the custom resource state configuration in a YAML file:
// resources with a groupVersionKind and metrics, nested anywhere as in the Helm
// values of observability/prometheus/values-mgmt.yaml, or held in a string as in
// a ConfigMap. A metric is named <metricNamePrefix>_<name>,
// kube_customresource_<name> when the resource sets no prefix, and <name> when
// the prefix is "".
func ksmMetrics(content string) ([]ksmMetric, error) {
	if !strings.Contains(content, "groupVersionKind") {
		return nil, nil
	}
	var doc any
	if err := yaml.Unmarshal([]byte(withoutTemplateActions(content)), &doc); err != nil {
		return nil, err
	}
	lines := strings.Split(content, "\n")
	var out []ksmMetric
	seen := map[string]bool{}
	walkKSM(doc, func(prefix *string, name string) {
		metric, from := "kube_customresource_"+name, 0
		if prefix != nil {
			metric = name
			if *prefix != "" {
				metric = *prefix + "_" + name
			}
			from = firstLine(lines, 0, `metricNamePrefix:\s*['"]?`+regexp.QuoteMeta(*prefix)+`['"]?\s*$`)
		}
		if !seen[metric] {
			seen[metric] = true
			out = append(out, ksmMetric{name: metric, line: firstLine(lines, from, `name:\s*['"]?`+regexp.QuoteMeta(name)+`['"]?\s*$`)})
		}
	})
	slices.SortFunc(out, func(a, b ksmMetric) int { return strings.Compare(a.name, b.name) })
	return out, nil
}

// walkKSM calls fn with the metricNamePrefix (nil when not set) and the name of
// each metric of each kube-state-metrics custom resource in v.
func walkKSM(v any, fn func(prefix *string, name string)) {
	switch v := v.(type) {
	case map[string]any:
		if _, ok := v["groupVersionKind"]; ok {
			var prefix *string
			if p, ok := v["metricNamePrefix"].(string); ok {
				prefix = &p
			}
			metrics, _ := v["metrics"].([]any)
			for _, m := range metrics {
				if metric, ok := m.(map[string]any); ok {
					if name, ok := metric["name"].(string); ok && name != "" {
						fn(prefix, name)
					}
				}
			}
		}
		for _, child := range v {
			walkKSM(child, fn)
		}
	case []any:
		for _, child := range v {
			walkKSM(child, fn)
		}
	case string:
		// A ConfigMap holds the configuration as a string. A scalar that
		// mentions groupVersionKind decodes to itself and would recurse
		// forever, so only mappings and sequences are walked.
		if strings.Contains(v, "groupVersionKind") {
			var doc any
			if yaml.Unmarshal([]byte(v), &doc) == nil {
				switch doc.(type) {
				case map[string]any, []any:
					walkKSM(doc, fn)
				}
			}
		}
	}
}

// withoutTemplateActions makes a Go-templated YAML file, such as the Helm values
// that templatize renders, parseable without rendering it: a line that only holds
// template actions is emptied and any other action becomes a placeholder. Line
// numbers do not change.
func withoutTemplateActions(content string) string {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if !strings.Contains(line, "{{") {
			continue
		}
		line = actionRE.ReplaceAllString(line, "TEMPLATE")
		if strings.TrimSpace(strings.ReplaceAll(line, "TEMPLATE", "")) == "" {
			line = ""
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

// firstLine returns the number of the first line from lines[from] on that matches
// pattern, or 0.
func firstLine(lines []string, from int, pattern string) int {
	re := regexp.MustCompile(pattern)
	for i := from; i < len(lines); i++ {
		if re.MatchString(lines[i]) {
			return i + 1
		}
	}
	return 0
}
