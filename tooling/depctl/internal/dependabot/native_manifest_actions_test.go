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

package dependabot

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
			match := nativeActionLine.FindStringSubmatch(test.line)
			if match == nil {
				t.Fatalf("fixture line does not parse: %s", test.line)
			}
			err := nativeActionPinChange(context.Background(), read, test.filename, match[2], test.line, nativeVersion{Package: match[2], Version: match[3]}, test.allowAgenticTags, nil)
			switch {
			case test.want == "" && err != nil:
				t.Fatalf("unexpected rejection: %v", err)
			case test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)):
				t.Fatalf("wanted %q, got %v", test.want, err)
			}
		})
	}
}
