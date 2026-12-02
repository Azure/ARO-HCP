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

// Package metricgate implements the alert metric gate: an alerting rule that
// is new, or whose expression changed, must only use metrics that already
// exist on the base branch. New metrics land in a separate change and reach
// production before an alert depends on them (see docs/alerts.md, "New
// metrics: use a separate PR").
package metricgate

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// Classification explains why a metric used by a new or changed alert fails
// the gate.
type Classification string

const (
	// RecordedInSamePR: the metric is a recording rule added by the change.
	RecordedInSamePR Classification = "recorded-in-same-pr"
	// IntroducedInSamePR: the metric name first appears in the change outside
	// rule files, for example in new instrumentation or exporter config.
	IntroducedInSamePR Classification = "introduced-in-same-pr"
	// UnknownMetric: no rule on the base branch records or references the
	// metric, and the change does not obviously introduce it.
	UnknownMetric Classification = "unknown-metric"
)

const (
	verdictKnown    = "known on base"
	verdictExempted = "exempted"
)

// Lookups answers the repository questions Evaluate needs beyond the two rule
// sets. Evaluate only calls it when a metric is neither exempted, recorded by
// the change nor known on the base branch.
type Lookups interface {
	// AddedTokens returns the metric-name-shaped tokens accepted by keep that
	// appear on lines added by the change (excluding rule files, tests,
	// generated files and docs), mapped to a file that adds them.
	AddedTokens(keep func(token string) bool) (map[string]string, error)
	// BaseTreeContains reports which tokens appear as a whole word anywhere
	// in the base tree.
	BaseTreeContains(tokens []string) (map[string]bool, error)
}

// Violation is a metric used by a new or changed alert that does not exist on
// the base branch.
type Violation struct {
	File           string
	Group          string
	Alert          string
	Metric         string
	Classification Classification
	Detail         string
}

// MetricCheck is the verdict for one metric of a gated alert.
type MetricCheck struct {
	Metric string
	// Verdict is "known on base", "exempted", or a Classification.
	Verdict string
}

// GatedAlert is an alert that is new or whose expression changed.
type GatedAlert struct {
	File    string
	Group   string
	Alert   string
	Metrics []MetricCheck
}

// Report is the result of the gate.
type Report struct {
	// BaseCommit and BaseSource describe the base commit.
	BaseCommit string
	BaseSource string
	// ExemptionsFile is the repository-relative exemptions file path.
	ExemptionsFile string

	Gated      []GatedAlert
	Violations []Violation
	Warnings   []string
}

// Passed reports whether the gate found no violation.
func (r *Report) Passed() bool {
	return len(r.Violations) == 0
}

type pendingCheck struct {
	alert  int
	metric int
}

// Evaluate compares the head rules with the base rules. It gates every alert
// at head whose (file, group, name) is absent at base, or whose normalized
// expression differs; label, annotation, for and severity changes are not
// gated, and deleted alerts are ignored. Each metric of a gated alert passes
// when it is exempted or known on the base branch (recorded by a base rule or
// an external base record, or referenced by a base rule, including
// histogram/summary/counter siblings), and otherwise
// fails as recorded-in-same-pr, introduced-in-same-pr or unknown-metric.
// Evaluate does no I/O apart from calling lookups.
func Evaluate(base, head *RuleSet, exemptions *Exemptions, lookups Lookups) (*Report, error) {
	var parseErrs []error
	for i := range head.Rules {
		r := &head.Rules[i]
		if r.parseErr != nil {
			parseErrs = append(parseErrs, fmt.Errorf("%s: group %s / %s %s: invalid PromQL: %w", r.File, r.Group, r.Kind, r.Name, r.parseErr))
		}
	}
	if len(parseErrs) > 0 {
		return nil, errors.Join(parseErrs...)
	}

	report := &Report{}

	// Index the base: expressions per rule key, record names, and the metric
	// universe (every record name and every metric a base rule references).
	baseExprs := map[ruleKey]map[string]int{}
	baseRecords := map[string]bool{}
	known := map[string]bool{}
	for _, name := range base.ExternalRecords {
		baseRecords[name] = true
		known[name] = true
	}
	for i := range base.Rules {
		r := &base.Rules[i]
		if r.Kind == KindRecord {
			baseRecords[r.Name] = true
			known[r.Name] = true
		}
		if r.parseErr != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("base revision: %s: group %s / %s %s: cannot parse the expression, so its metrics do not count as known: %v", r.File, r.Group, r.Kind, r.Name, r.parseErr))
			continue
		}
		key := r.key()
		if baseExprs[key] == nil {
			baseExprs[key] = map[string]int{}
		}
		baseExprs[key][r.normalized]++
		for _, metric := range r.metrics {
			known[metric] = true
		}
	}
	knownStems := map[string]bool{}
	for metric := range known {
		knownStems[metricStem(metric)] = true
	}
	isKnown := func(metric string) bool {
		return knownStems[metricStem(metric)]
	}

	// Recording rules added by the change, with the file that adds them.
	newRecords := map[string]string{}
	for i := range head.Rules {
		r := &head.Rules[i]
		if r.Kind != KindRecord || baseRecords[r.Name] {
			continue
		}
		if _, ok := newRecords[r.Name]; !ok {
			newRecords[r.Name] = r.File
		}
	}

	gatedIndex := map[ruleKey]int{}
	var pending []pendingCheck
	headMetrics := map[string]bool{}
	for i := range head.Rules {
		r := &head.Rules[i]
		for _, metric := range r.metrics {
			headMetrics[metric] = true
		}
		if r.Kind != KindAlert {
			continue
		}
		key := r.key()
		if baseExprs[key][r.normalized] > 0 {
			baseExprs[key][r.normalized]--
			continue
		}
		for _, warning := range r.warnings {
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s: group %s / alert %s: %s", r.File, r.Group, r.Name, warning))
		}
		index, seen := gatedIndex[key]
		if !seen {
			index = len(report.Gated)
			gatedIndex[key] = index
			report.Gated = append(report.Gated, GatedAlert{File: r.File, Group: r.Group, Alert: r.Name})
		}
		gated := &report.Gated[index]
		for _, metric := range r.metrics {
			if gated.hasMetric(metric) {
				// Another rule with the same alert name already checked it.
				continue
			}
			check := MetricCheck{Metric: metric}
			switch {
			case exemptions.Match(metric) != nil:
				check.Verdict = verdictExempted
			case newRecords[metric] != "" && !known[metric]:
				check.Verdict = string(RecordedInSamePR)
				report.Violations = append(report.Violations, Violation{
					File: r.File, Group: r.Group, Alert: r.Name, Metric: metric,
					Classification: RecordedInSamePR,
					Detail:         "recording rule added in " + newRecords[metric],
				})
			case isKnown(metric):
				check.Verdict = verdictKnown
			default:
				pending = append(pending, pendingCheck{alert: index, metric: len(gated.Metrics)})
			}
			gated.Metrics = append(gated.Metrics, check)
		}
	}

	if len(pending) > 0 {
		if err := classifyUnknown(report, pending, lookups); err != nil {
			return nil, err
		}
	}

	report.Warnings = append(report.Warnings, exemptions.unneeded(headMetrics, isKnown)...)
	report.Warnings = dedupe(report.Warnings)
	sort.Slice(report.Gated, func(i, j int) bool {
		a, b := report.Gated[i], report.Gated[j]
		return a.File+"\x00"+a.Group+"\x00"+a.Alert < b.File+"\x00"+b.Group+"\x00"+b.Alert
	})
	sort.Slice(report.Violations, func(i, j int) bool {
		a, b := report.Violations[i], report.Violations[j]
		return a.File+"\x00"+a.Group+"\x00"+a.Alert+"\x00"+a.Metric < b.File+"\x00"+b.Group+"\x00"+b.Alert+"\x00"+b.Metric
	})
	return report, nil
}

// classifyUnknown resolves metrics that are neither exempted, recorded by the
// change nor known on the base branch: a metric whose name (or a sibling's)
// first appears on a line added by the change is introduced-in-same-pr, any
// other is unknown-metric.
func classifyUnknown(report *Report, pending []pendingCheck, lookups Lookups) error {
	stems := map[string]bool{}
	for _, p := range pending {
		stems[metricStem(report.Gated[p.alert].Metrics[p.metric].Metric)] = true
	}
	added, err := lookups.AddedTokens(func(token string) bool {
		return stems[metricStem(token)]
	})
	if err != nil {
		return fmt.Errorf("listing names added by the change: %w", err)
	}
	candidates := make([]string, 0, len(added))
	for token := range added {
		candidates = append(candidates, token)
	}
	sort.Strings(candidates)
	inBase := map[string]bool{}
	if len(candidates) > 0 {
		if inBase, err = lookups.BaseTreeContains(candidates); err != nil {
			return fmt.Errorf("searching the base tree: %w", err)
		}
	}
	// Names that the change adds and that appear nowhere in the base tree,
	// by metric family. Candidates are sorted, so the choice is stable.
	type introduction struct{ token, file string }
	introduced := map[string]introduction{}
	for _, token := range candidates {
		if inBase[token] {
			continue
		}
		if _, ok := introduced[metricStem(token)]; !ok {
			introduced[metricStem(token)] = introduction{token: token, file: added[token]}
		}
	}

	for _, p := range pending {
		gated := &report.Gated[p.alert]
		check := &gated.Metrics[p.metric]
		violation := Violation{File: gated.File, Group: gated.Group, Alert: gated.Alert, Metric: check.Metric}
		if intro, ok := introduced[metricStem(check.Metric)]; ok {
			violation.Classification = IntroducedInSamePR
			violation.Detail = "first appears in this change in " + intro.file
			if intro.token != check.Metric {
				violation.Detail += " (as " + intro.token + ")"
			}
		} else {
			violation.Classification = UnknownMetric
			violation.Detail = "no rule on the base branch records or references it"
		}
		check.Verdict = string(violation.Classification)
		report.Violations = append(report.Violations, violation)
	}
	return nil
}

func (g *GatedAlert) hasMetric(metric string) bool {
	for _, check := range g.Metrics {
		if check.Metric == metric {
			return true
		}
	}
	return false
}

func dedupe(values []string) []string {
	seen := map[string]bool{}
	out := values[:0]
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// Write prints the report.
func (r *Report) Write(w io.Writer) {
	fmt.Fprintf(w, "alert metric gate: base %s (%s)\n", r.BaseCommit, r.BaseSource)
	fmt.Fprintf(w, "alert metric gate: %d new or changed alert(s)\n", len(r.Gated))
	for _, gated := range r.Gated {
		verdicts := make([]string, 0, len(gated.Metrics))
		for _, check := range gated.Metrics {
			verdicts = append(verdicts, fmt.Sprintf("%s (%s)", check.Metric, check.Verdict))
		}
		if len(verdicts) == 0 {
			verdicts = append(verdicts, "no metrics")
		}
		fmt.Fprintf(w, "  %s: group %s / alert %s: %s\n", gated.File, gated.Group, gated.Alert, strings.Join(verdicts, ", "))
	}
	for _, warning := range r.Warnings {
		fmt.Fprintf(w, "WARNING: %s\n", warning)
	}
	if r.Passed() {
		fmt.Fprintln(w, "alert metric gate: PASS")
		return
	}

	fmt.Fprintf(w, "ERROR: alert metric gate failed (base %s)\n", shortSHA(r.BaseCommit))
	lastFile, lastAlert := "", ""
	for _, v := range r.Violations {
		if v.File != lastFile {
			fmt.Fprintf(w, "  %s\n", v.File)
			lastFile, lastAlert = v.File, ""
		}
		if alert := v.Group + "\x00" + v.Alert; alert != lastAlert {
			fmt.Fprintf(w, "    group %s / alert %s\n", v.Group, v.Alert)
			lastAlert = alert
		}
		fmt.Fprintf(w, "      - %s  [%s]\n", v.Metric, v.Classification)
		fmt.Fprintf(w, "        %s\n", v.Detail)
	}
	exemptionsFile := r.ExemptionsFile
	if exemptionsFile == "" {
		exemptionsFile = "observability/alert-metric-exemptions.yaml"
	}
	fmt.Fprintln(w, "  New metrics must land in a separate PR and reach PROD before an alert uses them.")
	fmt.Fprintln(w, `  See docs/alerts.md "New metrics: use a separate PR".`)
	fmt.Fprintf(w, "  If the metric already exists in PROD, add it to %s.\n", exemptionsFile)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
