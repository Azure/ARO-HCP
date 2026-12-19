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

// compilerFixture renders a compiled consumer with a header, summary block,
// schedule and mixed-version pins: source pins move to the new release while
// compiler-injected pins keep the compiler's bundled revision.
func compilerFixture(summary []string, cron string, pins ...string) string {
	var builder strings.Builder
	builder.WriteString("# gh-aw-metadata: {\"frontmatter_hash\":\"" + strings.Repeat("a", 64) + "\",\"body_hash\":\"" + strings.Repeat("b", 64) + "\",\"compiler_version\":\"v1.4.8\"}\n")
	inventory := "["
	for index, pin := range pins {
		if index != 0 {
			inventory += ","
		}
		sha, comment, _ := strings.Cut(strings.TrimPrefix(pin, "actions/create-github-app-token@"), " # ")
		inventory += "{\"repo\":\"actions/create-github-app-token\",\"sha\":\"" + sha + "\",\"version\":\"" + strings.TrimSpace(comment) + "\"}"
	}
	inventory += "]"
	builder.WriteString("# gh-aw-manifest: {\"actions\":" + inventory + "}\n")
	builder.WriteString("name: agent\non:\n  schedule:\n    - cron: \"" + cron + "\"\njobs:\n  conclusion:\n    steps:\n")
	builder.WriteString("# Custom actions used:\n")
	for _, entry := range summary {
		builder.WriteString("#   - actions/create-github-app-token@" + entry + "\n")
	}
	for _, pin := range pins {
		builder.WriteString("      - uses: " + pin + "\n")
	}
	return builder.String()
}

// TestCompiledPinsAcceptCompilerOwnedRevisions proves a compiled consumer can
// upgrade its source-backed pins while compiler-injected pins of the same
// family keep the compiler's bundled revision.
func TestCompiledPinsAcceptCompilerOwnedRevisions(t *testing.T) {
	oldSource := guardOldSHA
	newSource := guardNewSHA
	compilerSHA := strings.Repeat("c", 40)
	read := func(_ context.Context, endpoint string, pages, ci bool) (json.RawMessage, error) {
		if pages || ci || endpoint != "repos/actions/create-github-app-token/tags?per_page=100&page=1" {
			return nil, errors.New("unexpected official read: " + endpoint)
		}
		return json.RawMessage(`[{"name":"v3.5.0","commit":{"sha":"` + newSource + `"}},{"name":"v3.4.0","commit":{"sha":"` + compilerSHA + `"}}]`), nil
	}
	before := compilerFixture(
		[]string{compilerSHA + " # v3.4.0"},
		"21 22 * * *",
		"actions/create-github-app-token@"+compilerSHA+" # v3.4.0",
		"actions/create-github-app-token@"+oldSource+" # v3.4.0",
	)
	after := compilerFixture(
		[]string{compilerSHA + " # v3.4.0", newSource + " # v3.5.0"},
		"11 7 * * *",
		"actions/create-github-app-token@"+compilerSHA+" # v3.4.0",
		"actions/create-github-app-token@"+newSource+" # v3.5.0",
	)
	entries, err := Changes(context.Background(), read, ".github/workflows/agent.lock.yml", before, after, false)
	if err != nil {
		t.Fatalf("mixed-version compiled pins rejected: %v", err)
	}
	if len(entries) != 1 || entries[0]["old"] != oldSource || entries[0]["target"] != newSource {
		t.Fatalf("unexpected change record: %+v", entries)
	}
}

// TestCompiledPinsRejectRemovedConsumer proves the occurrence pairing still
// rejects a compiled consumer that lost a uses line outright.
func TestCompiledPinsRejectRemovedConsumer(t *testing.T) {
	compilerSHA := strings.Repeat("c", 40)
	before := compilerFixture(
		[]string{compilerSHA + " # v3.4.0"},
		"21 22 * * *",
		"actions/create-github-app-token@"+compilerSHA+" # v3.4.0",
		"actions/create-github-app-token@"+guardOldSHA+" # v3.4.0",
	)
	after := compilerFixture(
		[]string{compilerSHA + " # v3.4.0"},
		"21 22 * * *",
		"actions/create-github-app-token@"+compilerSHA+" # v3.4.0",
	)
	if _, err := Changes(context.Background(), nil, ".github/workflows/agent.lock.yml", before, after, false); err == nil || !strings.Contains(err.Error(), "added/removed dependency") {
		t.Fatalf("removed compiled consumer accepted: %v", err)
	}
}
