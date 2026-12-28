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

package plan

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/testkit"
)

// TestRegistryPlan checks committed policy isolation and both command entry points.
func TestRegistryPlan(t *testing.T) {
	f, err := testkit.CreateFixture(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(f.Dir, ".github/depctl.yml")
	writePlanFile(t, config, "minimumReleaseAgeDays: 3\n")
	writePlanFile(t, filepath.Join(f.Dir, ".github/dependabot.yml"), "invalid: [")
	writePlanFile(t, filepath.Join(f.Dir, "api/package-lock.json"), `{"lockfileVersion":3,"packages":{"":{}}}`)
	writePlanFile(t, filepath.Join(f.Dir, "api/package.json"), `{"dependencies":{}}`)
	writePlanFile(t, filepath.Join(f.Dir, "image-sync/oc-mirror/Dockerfile"), "FROM mcr.microsoft.com/azure-cli@sha256:"+strings.Repeat("a", 64)+"\n")
	if err := f.Commit(t.Context(), "registry pins"); err != nil {
		t.Fatal(err)
	}
	writePlanFile(t, config, "invalid: [")
	for _, ecosystem := range []string{"npm", "docker"} {
		t.Run(ecosystem, func(t *testing.T) {
			cmd, err := NewCommand("")
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs([]string{ecosystem, "--repo", " "})
			if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "--repo") {
				t.Fatalf("invalid repository: %v", err)
			}
			cmd.SetArgs([]string{ecosystem, "--repo", f.Dir})
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			var plan discovery.UpdatePlan
			if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
				t.Fatal(err)
			}
			if plan.Kind != "UpdatePlan" || plan.Ecosystem != ecosystem || plan.BaseSHA == "" {
				t.Fatalf("unexpected plan: %+v", plan)
			}
			if ecosystem == "npm" {
				if len(plan.Updates) != 0 {
					t.Fatalf("unexpected npm updates: %+v", plan.Updates)
				}
				return
			}
			if len(plan.Updates) != 1 || plan.Updates[0].Status != "blocked" || plan.Updates[0].Target != "" {
				t.Fatalf("unexpected untagged plan: %+v", plan)
			}
			want := discovery.Consumer{Manifest: "image-sync/oc-mirror/Dockerfile", Current: "sha256:" + strings.Repeat("a", 64)}
			if pins := plan.Updates[0].Consumers; len(pins) != 1 || pins[0] != want {
				t.Fatalf("consumers = %+v, want [%+v]", pins, want)
			}
		})
	}
}
