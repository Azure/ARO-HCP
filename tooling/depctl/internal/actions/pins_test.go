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
	"errors"
	"strings"
	"testing"
)

const (
	// guardOldSHA is the superseded official commit the guard table proves.
	guardOldSHA = "1111111111111111111111111111111111111111"
	// guardNewSHA is the official commit the guard table proves.
	guardNewSHA = "2222222222222222222222222222222222222222"
)

func TestNativeActionSummaryRequiresMemberPins(t *testing.T) {
	read := func(_ context.Context, endpoint string, pages, ci bool) (json.RawMessage, error) {
		if pages || ci || endpoint != "repos/actions/checkout/tags?per_page=100&page=1" {
			return nil, errors.New("unexpected official read")
		}
		return json.RawMessage(`[{"name":"v1.0.0","commit":{"sha":"` + guardOldSHA + `"}},{"name":"v1.1.0","commit":{"sha":"` + guardNewSHA + `"}}]`), nil
	}
	summary := func(lock, sha, version string) string {
		return lock + "# Custom actions used:\n#   - actions/checkout@" + sha + " # " + version + "\n"
	}
	before := summary(fixtureActionLock(actionsOldCheckout, "v1.0.0"), actionsOldCheckout, "v1.0.0")
	after := summary(fixtureActionLock(actionsNewCheckout, "v1.1.0"), actionsNewCheckout, "v1.1.0")
	if _, err := Changes(context.Background(), read, ".github/workflows/agent.lock.yml", before, after, false); err != nil {
		t.Fatalf("derived summary change rejected: %v", err)
	}
	unpinned := summary(fixtureActionLock(actionsNewCheckout, "v1.1.0"), guardOldSHA, "v1.0.0")
	if _, err := Changes(context.Background(), read, ".github/workflows/agent.lock.yml", before, unpinned, false); err == nil || !strings.Contains(err.Error(), "unpinned action") {
		t.Fatalf("summary entry without a pin accepted: %v", err)
	}
}

func TestNativeActionSummaryMasksOnlyCompiledConsumers(t *testing.T) {
	markdown := func(instructions, version string) string {
		return "# agent\n\n# Custom actions used:\n#   - actions/checkout@" + guardNewSHA + " # " + version + "\n" + instructions + "\n"
	}
	if _, err := Changes(context.Background(), nil, ".github/workflows/agent.lock.yml", markdown("a", "v1.1.0"), markdown("a", "v1.1.0"), false); err == nil {
		t.Fatalf("compiled consumer without official tags accepted")
	}
	changed := markdown("b", "v1.1.0")
	if _, err := Changes(context.Background(), nil, ".github/workflows/agent.md", markdown("a", "v1.1.0"), changed, true); err == nil || !strings.Contains(err.Error(), "non-pin Actions source change") {
		t.Fatalf("Markdown instructions changed underneath a summary heading: %v", err)
	}
	stray := func(trailing string) string {
		return "name: agent\non: push\njobs:\n  run:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@" + guardNewSHA + "\n#   - actions/checkout@" + guardNewSHA + " # " + trailing + "\n"
	}
	if _, err := Changes(context.Background(), nil, ".github/workflows/agent.lock.yml", stray("v1.1.0"), stray("v1.1.1"), false); err == nil || !strings.Contains(err.Error(), "non-pin Actions source change") {
		t.Fatalf("summary entry outside the summary block was masked: %v", err)
	}
}

func TestActionPinChangeRequiresImmutableConsumersAndExactComments(t *testing.T) {
	read := func(_ context.Context, endpoint string, pages, ci bool) (json.RawMessage, error) {
		if pages || ci || endpoint != "repos/actions/checkout/tags?per_page=100&page=1" {
			return nil, errors.New("unexpected official read")
		}
		return json.RawMessage(`[{"name":"v1.0.0","commit":{"sha":"` + guardOldSHA + `"}},{"name":"v1.1.0","commit":{"sha":"` + guardNewSHA + `"}}]`), nil
	}
	for _, test := range []struct {
		name, filename, line, want string
		allowAgenticTags           bool
	}{
		{name: "immutable pin", filename: ".github/workflows/ci.yml", line: "- uses: actions/checkout@" + guardNewSHA},
		{name: "exact comment", filename: ".github/workflows/ci.yml", line: "- uses: actions/checkout@" + guardNewSHA + "  # v1.1.0"},
		{name: "stale comment", filename: ".github/workflows/ci.yml", line: "- uses: actions/checkout@" + guardNewSHA + "  # v1.0.0", want: "official release tag does not match intended pin"},
		{name: "movable agentic tag", filename: ".github/workflows/agent.md", line: "- uses: actions/checkout@v1", want: "Actions targets must be full immutable SHAs", allowAgenticTags: true},
		{name: "immutable agentic tag", filename: ".github/workflows/agent.md", line: "- uses: actions/checkout@v1.1.0", allowAgenticTags: true},
		{name: "exact agentic comment", filename: ".github/workflows/agent.md", line: "- uses: actions/checkout@v1.1.0  # v1.1.0", allowAgenticTags: true},
		{name: "stale agentic comment", filename: ".github/workflows/agent.md", line: "- uses: actions/checkout@v1.1.0  # v1.0.0", want: "does not describe the pinned tag", allowAgenticTags: true},
		{name: "agentic tag needs a proving caller", filename: ".github/workflows/agent.md", line: "- uses: actions/checkout@v1.1.0", want: "Actions targets must be full immutable SHAs"},
	} {
		t.Run(test.name, func(t *testing.T) {
			match := usesLine.FindStringSubmatch(test.line)
			if match == nil {
				t.Fatalf("fixture line does not parse: %s", test.line)
			}
			err := validatePin(context.Background(), read, test.filename, match[2], test.line, manifestPin{Package: match[2], Version: match[3]}, test.allowAgenticTags, nil)
			switch {
			case test.want == "" && err != nil:
				t.Fatalf("unexpected rejection: %v", err)
			case test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)):
				t.Fatalf("wanted %q, got %v", test.want, err)
			}
		})
	}
}

// TestNativeCompilerActionsRequiresOfficialTags checks every changed inventory pin, including raw SHA versions.
func TestNativeCompilerActionsRequiresOfficialTags(t *testing.T) {
	sha := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	cases := []struct {
		name     string
		previous string
		version  string
		tags     string
		reject   bool
	}{
		{name: "release tag", previous: "v1", version: "v2", tags: `[{"name":"v2","commit":{"sha":"` + sha + `"}}]`},
		{name: "stale unchanged version", previous: "v2", version: "v2", tags: `[{"name":"v2","commit":{"sha":"` + other + `"}}]`, reject: true},
		{name: "raw SHA with tag", previous: "v1", version: sha, tags: `[{"name":"v2","commit":{"sha":"` + sha + `"}}]`},
		{name: "raw SHA without tag", previous: "v1", version: sha, tags: `[]`, reject: true},
		{name: "different raw SHA", previous: "v1", version: other, tags: `[{"name":"v2","commit":{"sha":"` + sha + `"}}]`, reject: true},
		{name: "unchanged raw SHA with tag", previous: sha, version: sha, tags: `[{"name":"v2","commit":{"sha":"` + sha + `"}}]`},
		{name: "unchanged raw SHA without tag", previous: sha, version: sha, tags: `[]`, reject: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			left := map[string]any{"actions": []any{map[string]any{"repo": "actions/checkout", "sha": other, "version": test.previous}}}
			right := map[string]any{"actions": []any{map[string]any{"repo": "actions/checkout", "sha": sha, "version": test.version}}}
			pins := map[string]manifestPin{"pin": {Package: "actions/checkout", Version: sha}}
			read := func(_ context.Context, endpoint string, pages, ci bool) (json.RawMessage, error) {
				if endpoint != "repos/actions/checkout/tags?per_page=100&page=1" || pages || ci {
					t.Fatalf("unsupported official read %q", endpoint)
				}
				return json.RawMessage(test.tags), nil
			}
			err := validateCompilerActions(context.Background(), read, left, right, pins)
			if (err != nil) != test.reject {
				t.Fatalf("error = %v, reject = %t", err, test.reject)
			}
		})
	}
}
