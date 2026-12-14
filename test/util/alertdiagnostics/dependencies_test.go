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
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/Azure/ARO-HCP/tooling/prometheus-rules/pkg/prometheusrules"
	"github.com/Azure/ARO-HCP/tooling/prometheus-rules/pkg/ruleinventory"
)

// These configs have known Azure Monitor workspaces in dev-infrastructure/templates/monitoring.bicep.
// Enumerate them explicitly so a new, unclassified target never establishes a dependency.
func compareRuleDependencies(t *testing.T, root string) {
	t.Helper()
	inventory := ruleinventory.Inventory{Version: 1}
	for _, target := range []struct {
		name    string
		configs []string
	}{
		{"services", []string{"recording-rules-services", "alerts-dev-services", "alerts-kusto-services", "alerts-msft-services", "alerts-rp-services", "alerts-sl-services", "alerts-sre-services"}},
		{"hcps", []string{"recording-rules-hcps", "alerts-dev-hcps", "alerts-kusto-hcps", "alerts-rp-hcps", "alerts-sl-hcps", "alerts-sre-hcps"}},
	} {
		for _, config := range target.configs {
			rules, err := prometheusrules.ConfiguredRules(filepath.Join(root, "observability", config+".yaml"))
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rules {
				// Upstream rule bundles are promoted as a single unit.
				if strings.HasPrefix(filepath.Base(r.Source), "kubernetesControlPlane-prometheusRule") {
					continue
				}
				source, err := filepath.Rel(root, r.Source)
				if err != nil {
					t.Fatal(err)
				}
				uses, open := exactSelectors(r.Expression)
				entry := ruleinventory.Rule{Target: target.name, Source: filepath.ToSlash(source), Group: r.Group, Alert: r.Alert, Record: r.Record, Uses: uses, Open: open}
				inventory.Rules = append(inventory.Rules, entry)
			}
		}
	}
	compareFixture(t, filepath.Base(ruleinventory.Path), inventory)
}

// Extract selectors from the entire expression, including both operands of unless.
func exactSelectors(expression string) ([]string, bool) {
	expr, err := parser.NewParser(parser.Options{}).ParseExpr(expression)
	if err != nil {
		return nil, true
	}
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
		{"invalid(", nil, true},
	} {
		names, open := exactSelectors(tc.expr)
		if !slices.Equal(names, tc.names) || open != tc.open {
			t.Errorf("%s: got %v, open=%t", tc.expr, names, open)
		}
	}
}
