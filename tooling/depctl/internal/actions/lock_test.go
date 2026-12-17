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
	"strings"
	"testing"
)

// TestNativeActionLockPreservesContainersAndOfficialIntent checks official tag evidence and lock boundaries.
func TestNativeActionLockPreservesContainersAndOfficialIntent(t *testing.T) {
	sha := strings.Repeat("a", 40)
	before := `{"entries":{"actions/checkout@v1":{"repo":"actions/checkout","version":"v1","sha":"` + strings.Repeat("b", 40) + `"}},"containers":{"fixed":"unchanged"}}`
	after := `{"entries":{"actions/checkout@v2":{"repo":"actions/checkout","version":"v2","sha":"` + sha + `"}},"containers":{"fixed":"unchanged"}}`
	intents := []map[string]any{{"ecosystem": "actions", "package": "actions/checkout", "target": sha}}
	read := func(context.Context, string, bool, bool) (json.RawMessage, error) {
		return json.RawMessage(`[{"name":"v2","commit":{"sha":"` + sha + `"}}]`), nil
	}
	if err := ValidateLockChanges(context.Background(), read, before, after, "actions/checkout", intents); err != nil {
		t.Fatal(err)
	}
	if err := ValidateLockChanges(context.Background(), read, before, strings.ReplaceAll(after, "unchanged", "changed"), "actions/checkout", intents); err == nil {
		t.Fatal("accepted changed containers")
	}
	sha = strings.Repeat("f", 40)
	if err := ValidateLockChanges(context.Background(), read, before, after, "actions/checkout", intents); err == nil {
		t.Fatal("accepted unofficial action release")
	}
}
