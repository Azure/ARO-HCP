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

package visualize

import (
	"bytes"
	"fmt"
	"html/template"
	"math"
	"slices"
	"time"

	"github.com/go-logr/logr"

	"github.com/Azure/ARO-HCP/test/util/timing"
)

// Parses operation kinds, outcomes and interrupted spans while rejecting malformed timestamps.
func parseSteps(raw []timing.StepTimingMetadata, logger logr.Logger) []StepTimingMetadata {
	steps := make([]StepTimingMetadata, 0, len(raw))
	for _, step := range raw {
		start, err := time.Parse(time.RFC3339Nano, step.StartedAt)
		if err != nil {
			logger.Error(err, "failed to parse start date", "identifier", step.Name)
			continue
		}
		finish, err := time.Parse(time.RFC3339Nano, step.FinishedAt)
		if err != nil || finish.Before(start) {
			logger.Error(err, "invalid step finish date", "identifier", step.Name)
			continue
		}
		steps = append(steps, StepTimingMetadata{ID: step.ID, Name: step.Name, Kind: step.Kind, Outcome: step.Outcome, Incomplete: step.Incomplete, StartedAt: start, FinishedAt: finish})
	}
	return steps
}

// HasFullLifecycle identifies metadata whose cleanup boundary lies inside its recorded root interval.
func hasFullLifecycle(item TestInfo) bool {
	return !item.CleanupStartedAt.IsZero() && !item.CleanupStartedAt.Before(item.StartedAt) && !item.CleanupStartedAt.After(item.FinishedAt)
}

// Reports whole-second elapsed time and distinguishes legacy cleanup coverage.
func lifecycleSubtitle(times []TestInfo, elapsed time.Duration) string {
	full := 0
	for _, item := range times {
		if hasFullLifecycle(item) {
			full++
		}
	}
	if full == len(times) {
		return fmt.Sprintf("Test elapsed: %s (including cleanup)", formatTimingDuration(elapsed))
	}
	return fmt.Sprintf("Recorded: %s (%d/%d with full cleanup)", formatTimingDuration(elapsed), full, len(times))
}

// ClipSpan intersects a recorded interval with its enclosing test or phase interval.
func clipSpan(span StepTimingMetadata, start, finish time.Time) (StepTimingMetadata, bool) {
	if span.StartedAt.Before(start) {
		span.StartedAt = start
	}
	if span.FinishedAt.After(finish) {
		span.FinishedAt = finish
	}
	return span, !span.FinishedAt.Before(span.StartedAt)
}

// UnionSpans merges overlapping operation intervals without counting nested work twice.
func unionSpans(spans []StepTimingMetadata) []StepTimingMetadata {
	slices.SortFunc(spans, func(a, b StepTimingMetadata) int {
		if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
			return c
		}
		return b.FinishedAt.Compare(a.FinishedAt)
	})
	merged := spans[:0]
	for _, span := range spans {
		if !span.FinishedAt.After(span.StartedAt) {
			continue
		}
		if len(merged) == 0 || span.StartedAt.After(merged[len(merged)-1].FinishedAt) {
			merged = append(merged, span)
		} else if span.FinishedAt.After(merged[len(merged)-1].FinishedAt) {
			merged[len(merged)-1].FinishedAt = span.FinishedAt
		}
	}
	return merged
}

// Separates phase context from operation coverage and labels each uncovered interval once.
func lifecycleRows(item TestInfo) []StepTimingMetadata {
	var rows, operations, phases []StepTimingMetadata
	boundaries := []time.Time{item.StartedAt, item.FinishedAt}
	if hasFullLifecycle(item) {
		boundaries = append(boundaries, item.CleanupStartedAt)
	}
	for _, phase := range item.Phases {
		if clipped, ok := clipSpan(phase, item.StartedAt, item.FinishedAt); ok {
			switch clipped.Name {
			case "Test work (including setup)":
				clipped.Name = "Setup and test execution"
			case "Resource cleanup (including identity release)":
				clipped.Name = "Resource cleanup and identity release"
			}
			phases = append(phases, clipped)
			boundaries = append(boundaries, clipped.StartedAt, clipped.FinishedAt)
			clipped.Kind = "phase"
			clipped.Name = "Phase: " + clipped.Name
			if clipped.Incomplete {
				clipped.Name += " (incomplete)"
			}
			rows = append(rows, clipped)
		}
	}
	for _, step := range item.Steps {
		if clipped, ok := clipSpan(step, item.StartedAt, item.FinishedAt); ok {
			operations = append(operations, clipped)
			if clipped.Incomplete {
				clipped.Name += " (incomplete)"
			}
			if clipped.Outcome != "" {
				clipped.Name += " (" + clipped.Outcome + ")"
			} else if clipped.Kind != "" && clipped.Kind != timing.KindTestStep {
				// Ginkgo steps carry no per-step result, so they stay unlabelled.
				clipped.Name += " (outcome unknown)"
			}
			if clipped.Kind == "phase" || clipped.Kind == "gap" || timingColor(clipped.Kind) == "" {
				clipped.Kind = "operation"
			}
			rows = append(rows, clipped)
		}
	}
	covered := unionSpans(operations)
	slices.SortFunc(boundaries, func(a, b time.Time) int { return a.Compare(b) })
	boundaries = slices.CompactFunc(boundaries, func(a, b time.Time) bool { return a.Equal(b) })
	coverageIndex := 0
	for i := 1; i < len(boundaries); i++ {
		start, finish := boundaries[i-1], boundaries[i]
		label := "No recorded operation (legacy; cleanup coverage unknown)"
		if hasFullLifecycle(item) {
			label = "No recorded operation during test work"
			if !start.Before(item.CleanupStartedAt) {
				label = "No recorded operation during cleanup"
			}
		}
		for _, phase := range phases {
			if !start.Before(phase.StartedAt) && !finish.After(phase.FinishedAt) {
				label += ": " + phase.Name
				break
			}
		}
		cursor := start
		for coverageIndex < len(covered) && !covered[coverageIndex].FinishedAt.After(start) {
			coverageIndex++
		}
		for j := coverageIndex; j < len(covered) && covered[j].StartedAt.Before(finish); j++ {
			span, _ := clipSpan(covered[j], start, finish)
			if span.StartedAt.After(cursor) {
				rows = append(rows, StepTimingMetadata{Name: label, Kind: "gap", StartedAt: cursor, FinishedAt: span.StartedAt})
			}
			if span.FinishedAt.After(cursor) {
				cursor = span.FinishedAt
			}
		}
		if cursor.Before(finish) {
			rows = append(rows, StepTimingMetadata{Name: label, Kind: "gap", StartedAt: cursor, FinishedAt: finish})
		}
	}
	return rows
}

// Selects consistent row colors with contrast against both light and dark backgrounds.
func timingColor(kind string) string {
	switch kind {
	case timing.KindCreateCluster, timing.KindCreateClusterRequest:
		return "#2563eb"
	case timing.KindCreateNodePool:
		return "#0d9488"
	case timing.KindDeleteCluster:
		return "#d97706"
	case timing.KindResourceGroupCleanup:
		return "#db2777"
	case timing.KindUpdateCluster:
		return "#7c3aed"
	case timing.KindUpdateNodePool:
		return "#6366f1"
	case timing.KindDeleteResourceGroup:
		return "#be123c"
	case timing.KindConvergence:
		return "#0891b2"
	case timing.KindDataPlaneKey:
		return "#4d7c0f"
	case timing.KindCapacityBackoff:
		return "#a16207"
	case timing.KindTestStep:
		return "#94a3b8"
	case "phase":
		return "#9333ea"
	case "gap":
		return "#64748b"
	default:
		return ""
	}
}

type durationSummary struct {
	Name       string
	Color      string
	Count      int
	Total      time.Duration
	Min        time.Duration
	Max        time.Duration
	Incomplete int
	samples    []time.Duration
}

// Records one successful sample without merging overlapping resource operations.
func (s *durationSummary) add(duration time.Duration) {
	if s.Count == 0 {
		s.Min, s.Max = duration, duration
	} else {
		s.Min = min(s.Min, duration)
		s.Max = max(s.Max, duration)
	}
	s.Count++
	s.Total += duration
	s.samples = append(s.samples, duration)
}

// Minimum formats the shortest successful sample, including a valid zero duration.
func (s durationSummary) Minimum() string {
	if s.Count == 0 {
		return "N/A"
	}
	return formatTimingDuration(s.Min)
}

// Maximum formats the longest successful sample when one exists.
func (s durationSummary) Maximum() string {
	if s.Count == 0 {
		return "N/A"
	}
	return formatTimingDuration(s.Max)
}

// Formats durations as whole seconds without rounding up.
func formatTimingDuration(duration time.Duration) string {
	return duration.Truncate(time.Second).String()
}

// Percentile returns the nearest-rank p-th percentile of successful samples, or N/A when there are none.
func (s durationSummary) Percentile(p float64) string {
	if s.Count == 0 {
		return "N/A"
	}
	sorted := slices.Clone(s.samples)
	slices.Sort(sorted)
	rank := max(1, int(math.Ceil(p/100*float64(len(sorted)))))
	return formatTimingDuration(sorted[rank-1])
}

// P50 formats the median successful sample.
func (s durationSummary) P50() string { return s.Percentile(50) }

// P95 formats the 95th percentile successful sample.
func (s durationSummary) P95() string { return s.Percentile(95) }

// P99 formats the 99th percentile successful sample.
func (s durationSummary) P99() string { return s.Percentile(99) }

type lifecycleSummary struct {
	Rows                              []durationSummary
	Passed, Failed, TimedOut, Unknown int
	Other, Full, Legacy               int
}

// Summarizes successful operation duration ranges independently of enclosing cleanup.
func summarizeLifecycle(times []TestInfo) lifecycleSummary {
	summary := lifecycleSummary{Rows: []durationSummary{
		{Name: timing.KindCreateCluster, Color: timingColor(timing.KindCreateCluster)},
		{Name: timing.KindCreateNodePool, Color: timingColor(timing.KindCreateNodePool)},
		{Name: timing.KindDeleteCluster, Color: timingColor(timing.KindDeleteCluster)},
		{Name: timing.KindResourceGroupCleanup, Color: timingColor(timing.KindResourceGroupCleanup)},
		{Name: timing.KindUpdateCluster, Color: timingColor(timing.KindUpdateCluster)},
		{Name: timing.KindUpdateNodePool, Color: timingColor(timing.KindUpdateNodePool)},
		{Name: timing.KindDeleteResourceGroup, Color: timingColor(timing.KindDeleteResourceGroup)},
		{Name: timing.KindConvergence, Color: timingColor(timing.KindConvergence)},
		{Name: timing.KindDataPlaneKey, Color: timingColor(timing.KindDataPlaneKey)},
		{Name: timing.KindCapacityBackoff, Color: timingColor(timing.KindCapacityBackoff)},
		{Name: "Full cleanup", Color: timingColor("phase")},
	}}
	for _, item := range times {
		if hasFullLifecycle(item) {
			summary.Full++
		} else {
			summary.Legacy++
		}
		switch item.Outcome {
		case "passed":
			summary.Passed++
		case "failed", "panicked":
			summary.Failed++
			continue
		case "timedout":
			summary.TimedOut++
			continue
		case "":
			summary.Unknown++
			continue
		default:
			summary.Other++
			continue
		}
		for i := range summary.Rows[:len(summary.Rows)-1] {
			for _, step := range item.Steps {
				if step.Kind != summary.Rows[i].Name {
					continue
				}
				if step.Incomplete {
					summary.Rows[i].Incomplete++
					continue
				}
				if step.Outcome != timing.OutcomeSucceeded {
					continue
				}
				if clipped, ok := clipSpan(step, item.StartedAt, item.FinishedAt); ok {
					// Each typed span records one resource operation, even when operations overlap.
					summary.Rows[i].add(clipped.FinishedAt.Sub(clipped.StartedAt))
				}
			}
		}
		if hasFullLifecycle(item) {
			incomplete := false
			for _, phase := range item.Phases {
				if phase.Incomplete && !phase.FinishedAt.Before(item.CleanupStartedAt) {
					incomplete = true
				}
			}
			for _, step := range item.Steps {
				if step.Incomplete && step.FinishedAt.After(item.CleanupStartedAt) {
					incomplete = true
				}
			}
			if incomplete {
				summary.Rows[len(summary.Rows)-1].Incomplete++
			} else {
				summary.Rows[len(summary.Rows)-1].add(item.FinishedAt.Sub(item.CleanupStartedAt))
			}
		}
	}
	return summary
}

var summaryTemplate = template.Must(template.New("lifecycle-summary").Parse(`<style>
:root { color-scheme: light dark; }
body { margin: 0; color: CanvasText; background: Canvas; }
.timing-summary { font: 14px/1.5 sans-serif; padding: 16px; max-width: 1000px; margin: auto; }
.timing-summary h2 { font-size: 18px; margin: 0 0 8px; }
.timing-summary p { margin: 8px 0; }
.timing-summary table { width: 100%; border-collapse: collapse; text-align: left; }
.timing-summary th, .timing-summary td { padding: 6px 8px; border-bottom: 1px solid GrayText; }
.timing-controls { display: flex; flex-wrap: wrap; gap: 12px; align-items: center; margin: 12px 0; }
.timing-controls label { display: flex; gap: 8px; align-items: center; }
.timing-controls select { color: CanvasText; background: Canvas; border: 1px solid GrayText; border-radius: 4px; padding: 6px; }
.timing-outcomes { display: flex; flex-wrap: wrap; gap: 12px; }
#timing-show-skipped { accent-color: #64748b; }
#timing-show-passed { accent-color: #16a34a; }
#timing-show-failed { accent-color: #dc2626; }
@media (max-width: 640px) { .timing-controls { align-items: flex-start; flex-direction: column; } }
</style><section class="timing-summary">
<h2>Operation durations</h2>
<p>Full-run summary (unchanged by chart filters): {{.Passed}} passed · {{.Failed}} failed · {{.TimedOut}} timed out{{if .Unknown}} · {{.Unknown}} unknown{{end}}{{if .Other}} · {{.Other}} other{{end}}. Successful operations only.</p>
<table><thead><tr><th>Operation</th><th>Min</th><th>P50</th><th>P95</th><th>P99</th><th>Max</th><th>Samples</th><th>Incomplete</th></tr></thead><tbody>{{range .Rows}}<tr style="border-left:4px solid {{.Color}}"><td>{{.Name}}</td><td>{{.Minimum}}</td><td>{{.P50}}</td><td>{{.P95}}</td><td>{{.P99}}</td><td>{{.Maximum}}</td><td>{{.Count}}</td><td>{{.Incomplete}}</td></tr>{{end}}</tbody></table>
<p>Bar colors match the table · Purple: enclosing phase context, not operation coverage · Slate: No recorded operation, not necessarily idle time. Each bar is one test; concurrent operations share the bar height. Vertical zoom expands selected tests for detail.</p>
<div class="timing-controls">
<label for="timing-sort">Sort tests by
<select id="timing-sort"><option value="start">Start time (earliest first)</option><option value="duration">Total duration (longest first)</option><option value="name">Test name (A–Z)</option></select></label>
<div class="timing-outcomes" role="group" aria-label="Show chart outcomes">
<label><input id="timing-show-skipped" type="checkbox" checked>Skipped</label>
<label><input id="timing-show-passed" type="checkbox" checked>Passed</label>
<label><input id="timing-show-failed" type="checkbox" checked>Failed</label>
</div>
<span id="timing-visible-count" role="status" aria-live="polite"></span>
</div>
<p>Outcome filters affect only the chart. Unknown outcomes always remain visible.</p>
</section>`))

// Renders the duration summary and chart controls above the timing graph.
func lifecycleSummaryHTML(times []TestInfo) ([]byte, error) {
	var output bytes.Buffer
	if err := summaryTemplate.Execute(&output, summarizeLifecycle(times)); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}
