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
	"io/fs"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// mapReader is an in-memory FileReader keyed by repository-relative path.
type mapReader map[string]string

func (m mapReader) ReadFile(p string) ([]byte, error) {
	content, ok := m[p]
	if !ok {
		return nil, fmt.Errorf("%s: %w", p, fs.ErrNotExist)
	}
	return []byte(content), nil
}

func (m mapReader) ListFiles(p string) ([]string, error) {
	var files []string
	for name := range m {
		if name == p || strings.HasPrefix(name, p+"/") {
			files = append(files, name)
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s: %w", p, fs.ErrNotExist)
	}
	sort.Strings(files)
	return files, nil
}

// testRule describes a rule for promRuleYAML. Exactly one of alert and
// record is set.
type testRule struct {
	alert, record, expr, forDuration, severity, summary string
}

type testGroup struct {
	name  string
	rules []testRule
}

// promRuleYAML renders a PrometheusRule file.
func promRuleYAML(groups ...testGroup) string {
	var b strings.Builder
	b.WriteString("apiVersion: monitoring.coreos.com/v1\nkind: PrometheusRule\nmetadata:\n  name: test\nspec:\n  groups:\n")
	for _, g := range groups {
		fmt.Fprintf(&b, "  - name: %s\n    rules:\n", g.name)
		for _, r := range g.rules {
			if r.alert != "" {
				fmt.Fprintf(&b, "    - alert: %s\n", r.alert)
			} else {
				fmt.Fprintf(&b, "    - record: %s\n", r.record)
			}
			b.WriteString("      expr: |\n")
			for _, line := range strings.Split(r.expr, "\n") {
				fmt.Fprintf(&b, "        %s\n", line)
			}
			if r.forDuration != "" {
				fmt.Fprintf(&b, "      for: %s\n", r.forDuration)
			}
			if r.alert != "" {
				severity := r.severity
				if severity == "" {
					severity = "3"
				}
				summary := r.summary
				if summary == "" {
					summary = "Test alert"
				}
				fmt.Fprintf(&b, "      labels:\n        severity: %q\n        component: test\n", severity)
				fmt.Fprintf(&b, "      annotations:\n        summary: %q\n", summary)
			}
		}
	}
	return b.String()
}

// configYAML renders a rule config.
func configYAML(rulesFolders []string, testDependencies ...string) string {
	var b strings.Builder
	b.WriteString("prometheusRules:\n  rulesFolders:\n")
	for _, f := range rulesFolders {
		fmt.Fprintf(&b, "  - %s\n", f)
	}
	if len(testDependencies) > 0 {
		b.WriteString("  testDependencies:\n")
		for _, d := range testDependencies {
			fmt.Fprintf(&b, "  - %s\n", d)
		}
	}
	b.WriteString("  outputBicep: ../generated/zzz_AlertingRules.bicep\n")
	return b.String()
}

func mustLoad(t *testing.T, files mapReader, configs ...string) *RuleSet {
	t.Helper()
	set, err := LoadRuleSet(files, configs, false)
	require.NoError(t, err)
	return set
}

func alertRule(file, group, name, expr string) Rule {
	return newRule(file, group, KindAlert, name, expr)
}

func recordRule(file, group, name, expr string) Rule {
	return newRule(file, group, KindRecord, name, expr)
}

func rules(rs ...Rule) *RuleSet {
	return &RuleSet{Rules: rs}
}

// fakeLookups answers Lookups from fixed data. added simulates the tokens
// on lines added by the change, after path exclusions.
type fakeLookups struct {
	added      map[string]string
	baseTree   map[string]bool
	addedCalls int
	grepped    []string
}

func (f *fakeLookups) AddedTokens(keep func(string) bool) (map[string]string, error) {
	f.addedCalls++
	out := map[string]string{}
	for token, file := range f.added {
		if keep(token) {
			out[token] = file
		}
	}
	return out, nil
}

func (f *fakeLookups) BaseTreeContains(tokens []string) (map[string]bool, error) {
	f.grepped = append(f.grepped, tokens...)
	out := map[string]bool{}
	for _, token := range tokens {
		if f.baseTree[token] {
			out[token] = true
		}
	}
	return out, nil
}

func mustExemptions(t *testing.T, content string) *Exemptions {
	t.Helper()
	exemptions, err := ParseExemptions([]byte(content), "observability/alert-metric-exemptions.yaml")
	require.NoError(t, err)
	return exemptions
}
