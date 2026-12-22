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

package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestVerifyCoverageAcceptsANewerPinOnlyForOrdinaryWorkflows keeps a live pin
// that is a newer release of the same action from blocking a superseded source,
// while a compiler-managed workflow keeps the exact-target check.
func TestVerifyCoverageAcceptsANewerPinOnlyForOrdinaryWorkflows(t *testing.T) {
	older := strings.Repeat("a", 40)
	newer := strings.Repeat("b", 40)
	tags := func(context.Context, string, bool, bool) (json.RawMessage, error) {
		return json.RawMessage(`[{"name":"v4.36.0","commit":{"sha":"` + older + `"}},{"name":"v4.39.3","commit":{"sha":"` + newer + `"}}]`), nil
	}
	cases := []struct {
		name      string
		manifest  string
		documents map[string]string
		accepted  bool
	}{
		{
			name:      "ordinary workflow with a newer pin",
			manifest:  ".github/workflows/codeql-analysis.yml",
			documents: map[string]string{".github/workflows/codeql-analysis.yml": "steps:\n  - uses: github/codeql-action/init@" + newer + "\n"},
			accepted:  true,
		},
		{
			name:      "compiled workflow keeps the exact check",
			manifest:  ".github/workflows/check.lock.yml",
			documents: map[string]string{".github/workflows/check.lock.yml": "steps:\n  - uses: github/codeql-action/init@" + newer + "\n"},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			available := map[string]bool{}
			for filename := range test.documents {
				available[filename] = true
			}
			reader := func(filename string) (string, error) {
				value, ok := test.documents[filename]
				if !ok {
					return "", fmt.Errorf("missing %s", filename)
				}
				return value, nil
			}
			err := VerifyCoverage(context.Background(), tags, test.manifest, "github/codeql-action/init", older, reader, available)
			if (err == nil) != test.accepted {
				t.Fatalf("error = %v, accepted = %t", err, test.accepted)
			}
		})
	}
}

// TestVerifyCoverageRequiresAllSourcePinsInCompiledWorkflow allows only surplus compiled pins to lag.
func TestVerifyCoverageRequiresAllSourcePinsInCompiledWorkflow(t *testing.T) {
	const source = ".github/workflows/check.md"
	const compiled = ".github/workflows/check.lock.yml"
	const pkg = "actions/checkout"
	old, target := strings.Repeat("a", 40), strings.Repeat("b", 40)
	oldUse, targetUse := "    - uses: "+pkg+"@"+old+"\n", "    - uses: "+pkg+"@"+target+"\n"
	tags := func(context.Context, string, bool, bool) (json.RawMessage, error) {
		return json.RawMessage(fmt.Sprintf(`[{"name":"v4.0.0","commit":{"sha":%q}},{"name":"v4.1.0","commit":{"sha":%q}}]`, old, target)), nil
	}
	for _, test := range []struct {
		name, executable string
		accepted         bool
	}{
		{name: "only the surplus pin lags", executable: targetUse + targetUse + oldUse, accepted: true},
		{name: "a source pin reverted", executable: targetUse + oldUse + oldUse},
		{name: "target examples in a script do not count", executable: oldUse + oldUse + "    - run: |\n    " + targetUse + "    " + targetUse},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := func(filename string) (string, error) {
				switch filename {
				case source:
					return targetUse + targetUse, nil
				case compiled:
					return "jobs:\n  check:\n    steps:\n" + test.executable, nil
				default:
					return "", fmt.Errorf("unexpected file %s", filename)
				}
			}
			err := VerifyCoverage(t.Context(), tags, compiled, pkg, target, reader, map[string]bool{source: true, compiled: true}, RequireExecutablePins)
			if (err == nil) != test.accepted {
				t.Fatalf("error = %v, accepted = %t", err, test.accepted)
			}
		})
	}
}
