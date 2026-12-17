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
	"encoding/json"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

func TestPrepareCompilerArtifact(t *testing.T) {
	const old = "3e5f45b2cfb9172054b4087a40e8e0b5a5461e7c"
	const latest = "9000827ccba6bdab643e8b6fd33ac0654aef8333"
	const manifest = ".github/workflows/agent.lock.yml"
	const cachePath = ".github/aw/actions-lock.json"
	for _, tc := range []struct {
		name, pin string
		want      string
	}{
		{name: "older compiler pin", pin: old, want: latest},
		{name: "current compiler pin", pin: latest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newActionsUpgradeFixture(t)
			f.write(manifest, "      - uses: actions/download-artifact@"+tc.pin+"\n")
			original := `{"entries":{"actions/checkout@v1.0.0":{"repo":"actions/checkout","sha":"keep"}},"containers":{"keep":{"opaque":true}}}`
			f.write(cachePath, original)
			f.git(f.root, "add", "-A")
			f.git(f.root, "commit", "-m", "artifact workflow")
			ref := strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
			f.tags["repos/actions/download-artifact/tags?per_page=100&page=1"] = `[{"name":"v8.0.1","commit":{"sha":"` + old + `"}},{"name":"v8.0.2","commit":{"sha":"` + latest + `"}},{"name":"v9.0.0-rc.1","commit":{"sha":"` + actionsNewCheckout + `"}}]`
			repo, err := repository.Open(f.root)
			if err != nil {
				t.Fatal(err)
			}
			cache, sha, err := PrepareCompilerArtifact(t.Context(), f.readTags, repo, ref)
			if err != nil || sha != tc.want {
				t.Fatalf("prepared pin = %q, %v; want %q", sha, err, tc.want)
			}
			if got := f.read(f.root, cachePath); got != original {
				t.Fatalf("preparation changed the checkout: %s", got)
			}
			if tc.want == "" {
				if cache != nil {
					t.Fatalf("current pin produced a cache update: %s", cache)
				}
				return
			}
			var prepared struct {
				Entries    map[string]map[string]string
				Containers map[string]map[string]bool
			}
			if err := json.Unmarshal(cache, &prepared); err != nil {
				t.Fatal(err)
			}
			if prepared.Entries[artifactAction+"@v8.0.2"]["sha"] != latest || prepared.Entries["actions/checkout@v1.0.0"]["sha"] != "keep" || !prepared.Containers["keep"]["opaque"] {
				t.Fatalf("wrong artifact SHA or unrelated data lost: %s", cache)
			}
			if err := VerifyCompilerArtifact(t.Context(), repo, latest); err == nil {
				t.Fatal("verification accepted a stale generated pin")
			}
			f.write(manifest, "      - uses: actions/download-artifact@"+latest+"\n")
			if err := VerifyCompilerArtifact(t.Context(), repo, latest); err != nil {
				t.Fatalf("verification rejected the regenerated pin: %v", err)
			}
		})
	}
}
