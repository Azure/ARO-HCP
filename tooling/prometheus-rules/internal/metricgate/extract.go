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
	"fmt"
	"sort"
	"strings"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
)

// parseExpr parses a PromQL expression with the same parser options the
// generator uses, so an expression the generator accepts is accepted here.
// The String form of the result is canonical: whitespace and formatting-only
// edits produce the same string.
func parseExpr(expr string) (parser.Expr, error) {
	return parser.NewParser(parser.Options{}).ParseExpr(expr)
}

// MetricNames returns the sorted, de-duplicated metric names selected by a
// PromQL expression. A selector whose metric name cannot be resolved
// statically (a regex or negative __name__ matcher) yields a warning instead
// of a name. Functions without a selector argument, such as vector(1) or
// time(), contribute nothing.
func MetricNames(expr string) (names []string, warnings []string, err error) {
	parsed, err := parseExpr(expr)
	if err != nil {
		return nil, nil, err
	}
	names, warnings = metricNamesFromAST(parsed)
	return names, warnings, nil
}

func metricNamesFromAST(node parser.Node) ([]string, []string) {
	seen := map[string]bool{}
	var warnings []string
	parser.Inspect(node, func(node parser.Node, _ []parser.Node) error {
		vs, ok := node.(*parser.VectorSelector)
		if !ok {
			return nil
		}
		if vs.Name != "" {
			seen[vs.Name] = true
			return nil
		}
		resolved := false
		for _, m := range vs.LabelMatchers {
			if m.Name != model.MetricNameLabel {
				continue
			}
			if m.Type == labels.MatchEqual {
				seen[m.Value] = true
				resolved = true
				continue
			}
			warnings = append(warnings, fmt.Sprintf("cannot resolve the metric name of selector %s statically; it is not checked", vs.String()))
			resolved = true
		}
		if !resolved {
			// The parser rejects selectors without a metric name or a
			// non-empty matcher, so this only guards against future changes.
			warnings = append(warnings, fmt.Sprintf("selector %s has no metric name; it is not checked", vs.String()))
		}
		return nil
	})
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, warnings
}

// metricSuffixes are the series suffixes that client libraries append to a
// metric family name for histograms, summaries and counters.
var metricSuffixes = []string{"_bucket", "_count", "_sum", "_total", "_created"}

// metricStem returns the metric family name: name with one well-known series
// suffix removed. Metrics that share a stem are siblings, so foo_bucket,
// foo_count, foo_sum and foo are all considered the same family.
func metricStem(name string) string {
	for _, suffix := range metricSuffixes {
		if strings.HasSuffix(name, suffix) && len(name) > len(suffix) {
			return strings.TrimSuffix(name, suffix)
		}
	}
	return name
}
