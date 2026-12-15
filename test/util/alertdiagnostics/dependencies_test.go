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

package alertdiagnostics

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
)

// Parse the full rule once. Only alerts have a diagnostic plan.
func (entry *corpusEntry) analyze() error {
	expr, err := parser.NewParser(parser.Options{}).ParseExpr(entry.Input)
	if err != nil {
		return fmt.Errorf("%s: group %q, rule %q: %w", entry.Source, entry.Group, entry.name(), err)
	}
	entry.Uses, entry.Open = exactSelectors(expr)
	if entry.Alert != "" {
		plan, err := diagnosticPlan(expr)
		if err != nil {
			entry.Error = err.Error()
		} else {
			entry.Plan = &plan
		}
	}
	return nil
}

// Include both operands of unless when collecting dependencies.
func exactSelectors(expr parser.Expr) ([]string, bool) {
	var uses []string
	open := false
	for _, matchers := range parser.ExtractSelectors(expr) {
		name := ""
		for _, m := range matchers {
			if m.Name == "__name__" && m.Type == labels.MatchEqual {
				name = m.Value
				break
			}
		}
		if name == "" {
			open = true
			continue
		}
		valid := true
		for _, m := range matchers {
			if m.Name == "__name__" && !m.Matches(name) {
				valid = false
				break
			}
		}
		if valid {
			uses = append(uses, name)
		}
	}
	slices.Sort(uses)
	return slices.Compact(uses), open
}

func TestExactSelectors(t *testing.T) {
	for _, tc := range []struct {
		expr  string
		names []string
		open  bool
	}{
		{`rate(foo_bucket[5m]) unless on(job) {__name__="bar:baz"}`, []string{"bar:baz", "foo_bucket"}, false},
		{`sum by (looks_like_a_metric) (foo{job="bar"})`, []string{"foo"}, false},
		{`foo or {__name__=~"bar|baz"}`, []string{"foo"}, true},
		{`{__name__="foo",__name__!="foo"}`, nil, false},
	} {
		entry := corpusEntry{Input: tc.expr}
		if err := entry.analyze(); err != nil {
			t.Fatal(err)
		}
		names, open := entry.Uses, entry.Open
		if !slices.Equal(names, tc.names) || open != tc.open {
			t.Errorf("%s: got %v, open=%t", tc.expr, names, open)
		}
	}
}

func TestInvalidCorpusExpression(t *testing.T) {
	entry := corpusEntry{Source: "rules.bicep", Group: "example", Record: "broken", Input: "invalid("}
	if err := entry.analyze(); err == nil || !strings.Contains(err.Error(), `rules.bicep: group "example", rule "broken"`) {
		t.Fatalf("expected parse error with rule location, got %v", err)
	}
}
