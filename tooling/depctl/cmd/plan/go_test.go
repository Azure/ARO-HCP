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
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/testkit"
	"github.com/Azure/ARO-HCP/tooling/depctl/pkg/depctl"
)

// SharedPlanGOFLAGS makes the module cache writable so tests can remove the bundled FIPS module Go extracts into GOMODCACHE.
const SharedPlanGOFLAGS = "-modcacherw"

// Write a manifest or proxy response in the fixture directory.
func writePlanFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// Serve known stable versions without contacting external proxies.
func setupGoProxy(t *testing.T) string {
	t.Helper()
	proxy := t.TempDir()
	t.Setenv("GOPROXY", "file://"+proxy)
	modcache := t.TempDir()
	// Go 1.27 extracts the bundled fips140 module into the cache read-only, so let cleanup remove it before testing.go deletes the temp directory.
	t.Cleanup(func() {
		_ = filepath.WalkDir(modcache, func(name string, _ fs.DirEntry, err error) error {
			if err == nil {
				_ = os.Chmod(name, 0o700)
			}
			return nil
		})
	})
	t.Setenv("GOMODCACHE", modcache)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", SharedPlanGOFLAGS)
	t.Setenv("GOPRIVATE", "")
	t.Setenv("GONOPROXY", "none")
	for name, version := range map[string]string{"example.com/library": "v1.2.0", "example.com/current": "v1.0.0"} {
		prefix := filepath.Join(proxy, name, "@v")
		writePlanFile(t, filepath.Join(prefix, "list"), version+"\n")
		writePlanFile(t, filepath.Join(prefix, version+".info"), `{"Version":"`+version+`","Time":"2026-01-01T00:00:00Z"}`)
		writePlanFile(t, filepath.Join(prefix, version+".mod"), "module "+name+"\n")
	}
	return proxy
}

// TestSecurityDiscovery checks the alert scope against committed indirect requirements.
func TestSecurityDiscovery(t *testing.T) {
	fixture, err := testkit.CreateFixture(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writePlanFile(t, filepath.Join(fixture.Dir, "service/go.mod"), "module example.com/service\nrequire example.com/indirect v1.1.0 // indirect\n")
	writePlanFile(t, filepath.Join(fixture.Dir, "blocked/go.mod"), "module example.com/blocked\nrequire example.com/indirect v1.1.0 // indirect\n")
	if err := fixture.Commit(t.Context(), "indirect requirement"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, alerts, target string
		invalid              bool
	}{
		{"patched indirect", `[{"number":8,"manifest":"service/go.mod","ecosystem":"go","package":"example.com/indirect","first_patched":"1.2.0"}]`, "v1.2.0", false},
		{"already on main", `[{"number":8,"manifest":"service/go.mod","ecosystem":"go","package":"example.com/indirect","first_patched":"1.1.0"}]`, "", false},
		{"wrong consumer", `[{"number":8,"manifest":"other/go.mod","ecosystem":"go","package":"example.com/indirect","first_patched":"1.2.0"}]`, "", false},
		{"outside affected range", `[{"number":8,"manifest":"service/go.mod","ecosystem":"go","package":"example.com/indirect","first_patched":"1.3.0","vulnerable_range":">= 1.2.0, < 1.3.0"}]`, "", false},
		{"independent consumer", `[{"number":7,"manifest":"blocked/go.mod","ecosystem":"go","package":"example.com/indirect"},{"number":8,"manifest":"service/go.mod","ecosystem":"go","package":"example.com/indirect","first_patched":"1.2.0"}]`, "v1.2.0", false},
		{"invalid inventory", `null`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "alerts.json")
			writePlanFile(t, file, tc.alerts)
			cmd, err := NewCommand("")
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"go", "--repo", fixture.Dir, "--module", "example.com/indirect", "--alerts", file})
			err = cmd.ExecuteContext(t.Context())
			if tc.invalid && err != nil {
				return
			}
			if err != nil || tc.invalid {
				t.Fatalf("unexpected result: %v", err)
			}
			var plan discovery.UpdatePlan
			if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
				t.Fatal(err)
			}
			if tc.name == "independent consumer" {
				if len(plan.Updates) != 2 || plan.Updates[0].Reason != "no stable patched release" || !slices.Equal(plan.Updates[0].Alerts, []int{7}) {
					t.Fatalf("expected isolated blocker: %+v", plan.Updates)
				}
				plan.Updates = plan.Updates[1:]
			}
			if tc.target == "" && len(plan.Updates) == 0 {
				return
			}
			if len(plan.Updates) != 1 || plan.Updates[0].Target != tc.target || !slices.Equal(plan.Updates[0].Alerts, []int{8}) || !plan.Updates[0].Consumers[0].Indirect {
				t.Fatalf("unexpected updates: %+v", plan.Updates)
			}
		})
	}
}

// TestGoPlan selects a stable fallback without reintroducing retracted releases.
func TestGoPlan(t *testing.T) {
	fixture, err := testkit.CreateFixture(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(setupGoProxy(t), "example.com/library/@v")
	writePlanFile(t, filepath.Join(prefix, "list"), "v1.2.0\nv1.3.0\nv1.4.0-rc.1\nv1.4.0\n")
	writePlanFile(t, filepath.Join(prefix, "v1.4.0.info"), `{"Version":"v1.4.0","Time":"2099-01-01T00:00:00Z"}`)
	writePlanFile(t, filepath.Join(prefix, "v1.4.0.mod"), "module example.com/library\nretract v1.3.0\n")
	work := filepath.Join(fixture.Dir, "go.work")
	writePlanFile(t, work, "go 1.26.0\nuse ./app\n")
	app := filepath.Join(fixture.Dir, "app/go.mod")
	writePlanFile(t, app, `module example.com/app
require (
	example.com/broken v1.0.0
	example.com/current v1.0.0
	example.com/library v1.0.0
	example.com/local v0.0.0
	example.com/pinned v1.0.0
	example.com/transitive v1.0.0 // indirect
)
replace example.com/pinned => ../fork
`)
	writePlanFile(t, filepath.Join(fixture.Dir, "standalone/go.mod"), "module example.com/local\nrequire example.com/library v1.1.0\n")
	writePlanFile(t, filepath.Join(fixture.Dir, "other/go.mod"), "module example.com/other\nrequire example.com/library v1.0.0 // indirect\n")
	writePlanFile(t, filepath.Join(fixture.Dir, "standalone/vendor/ignored/go.mod"), "not a manifest\n")
	if err := fixture.Commit(t.Context(), "Go consumers"); err != nil {
		t.Fatal(err)
	}
	writePlanFile(t, app, "uncommitted edit\n")
	writePlanFile(t, filepath.Join(fixture.Dir, "go.mod"), "module example.com/root\nexclude example.com/library v1.2.0\n")
	writePlanFile(t, work, "uncommitted edit\n")
	for _, tc := range []struct {
		name, filter, flags string
		partial             bool
	}{
		{name: "standalone and workspace pins survive another lookup error", partial: true},
		{name: "single dependency", filter: "example.com/library"},
		{name: "alternate manifest cannot exclude latest", filter: "example.com/library", flags: "-modfile=" + filepath.Join(fixture.Dir, "go.mod")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOFLAGS", strings.TrimSpace(SharedPlanGOFLAGS+" "+tc.flags))
			cmd, err := NewCommand("")
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs([]string{"go", "--repo", fixture.Dir, "--module", tc.filter})
			err = cmd.ExecuteContext(t.Context())
			var exit *depctl.ExitError
			if tc.partial {
				if !errors.As(err, &exit) || exit.Code != depctl.ExitIncomplete {
					t.Fatalf("expected incomplete discovery, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			var plan discovery.UpdatePlan
			if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
				t.Fatal(err)
			}
			if plan.Kind != "UpdatePlan" || plan.Ecosystem != "go" || plan.BaseSHA == "" {
				t.Fatalf("unexpected plan: %+v", plan)
			}
			rows := plan.Updates
			if tc.partial {
				if len(rows) != 3 || rows[0].Package != "example.com/broken" || rows[0].Status != "error" || rows[0].Reason == "" || rows[1].Status != "current" || rows[1].Target != "" {
					t.Fatalf("unexpected plan: %+v", rows)
				}
				rows = rows[2:]
			}
			want := []discovery.Consumer{
				{Manifest: "app/go.mod", Current: "v1.0.0"},
				{Manifest: "other/go.mod", Current: "v1.0.0", Indirect: true},
				{Manifest: "standalone/go.mod", Current: "v1.1.0"},
			}
			if len(rows) != 1 || rows[0].Package != "example.com/library" || rows[0].Target != "v1.2.0" || rows[0].Status != "outdated" || !slices.Equal(rows[0].Consumers, want) {
				t.Fatalf("unexpected grouped update: %+v", rows)
			}
		})
	}
}

// TestGoPlanCooldown keeps unrelated updates usable and honors the committed opt-out.
func TestGoPlanCooldown(t *testing.T) {
	prefix := filepath.Join(setupGoProxy(t), "example.com/current/@v")
	writePlanFile(t, filepath.Join(prefix, "v1.0.0.info"), `{"Version":"v1.0.0","Time":"2099-01-01T00:00:00Z"}`)
	for _, tc := range []struct{ days, status, target string }{
		{"3", "blocked", ""},
		{"0", "outdated", "v1.0.0"},
	} {
		t.Run(tc.days+" days", func(t *testing.T) {
			fixture, err := testkit.CreateFixture(t.Context(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			writePlanFile(t, filepath.Join(fixture.Dir, "app/go.mod"), "module example.com/app\nrequire example.com/current v0.9.0\nrequire example.com/library v1.0.0\n")
			config := filepath.Join(fixture.Dir, ".github/depctl.yml")
			writePlanFile(t, config, "minimumReleaseAgeDays: "+tc.days+"\n")
			if err := fixture.Commit(t.Context(), "Go cooldown"); err != nil {
				t.Fatal(err)
			}
			writePlanFile(t, config, "uncommitted edit")
			cmd := newDiscoveryCommand("go")
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"--repo", fixture.Dir})
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			var plan discovery.UpdatePlan
			if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
				t.Fatal(err)
			}
			rows := plan.Updates
			if len(rows) != 2 || rows[0].Status != tc.status || rows[0].Target != tc.target || rows[1].Target != "v1.2.0" {
				t.Fatalf("unexpected plan: %+v", rows)
			}
			if tc.status == "blocked" && !strings.Contains(rows[0].Reason, "2099-01-04") {
				t.Fatalf("missing eligibility date: %+v", rows[0])
			}
		})
	}
}

// TestGoPlanConstraints checks that committed rules affect only the consumers they govern.
func TestGoPlanConstraints(t *testing.T) {
	setupGoProxy(t)
	resolver := &discovery.CLiResolver{Directory: t.TempDir()}
	writePlanFile(t, filepath.Join(resolver.Directory, "go.mod"), "module example.com/lookup\n")
	const (
		lib           = "example.com/library"
		workspace     = "go 1.26.0\nuse (\n ./app\n ./peer\n)\n"
		requirement   = "\nrequire example.com/library v1.0.0\n"
		exclude       = "exclude example.com/library v1.2.0\n"
		replaceTarget = "replace example.com/library v1.2.0 => ../fork\n"
	)
	for _, tc := range []struct {
		name, work, peer, standalone string
		want                         []string
	}{
		{name: "standalone excludes latest", standalone: exclude},
		{name: "standalone replaces target", standalone: replaceTarget},
		{name: "workspace fork", work: workspace + "replace example.com/library => ./fork\n", want: []string{"standalone/go.mod"}},
		{name: "workspace replaces target only", work: workspace + replaceTarget, want: []string{"standalone/go.mod"}},
		{name: "member replaces current", work: workspace, peer: "replace example.com/library v1.0.0 => ../fork\n", want: []string{"standalone/go.mod"}},
		{name: "member excludes target", work: workspace, peer: exclude, want: []string{"standalone/go.mod"}},
		{name: "member ahead of stable", work: workspace, peer: "require example.com/library v1.3.0-rc.1\n", want: []string{"standalone/go.mod"}},
		{name: "indirect member ahead", work: workspace, peer: "require example.com/library v1.3.0-rc.1 // indirect\n", want: []string{"standalone/go.mod"}},
		{name: "standalone exclusion stays local", work: workspace, standalone: exclude, want: []string{"app/go.mod"}},
		{name: "unrelated version", work: workspace, standalone: "replace example.com/library v1.1.0 => ../fork\n", want: []string{"app/go.mod", "standalone/go.mod"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := testkit.CreateFixture(t.Context(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			files := map[string]string{"standalone/go.mod": "module example.com/standalone" + requirement + tc.standalone}
			if tc.work != "" {
				files["go.work"] = tc.work
				files["app/go.mod"] = "module example.com/app" + requirement
				files["peer/go.mod"] = "module example.com/peer\n" + tc.peer
			}
			for name, data := range files {
				writePlanFile(t, filepath.Join(fixture.Dir, name), data)
			}
			if err := fixture.Commit(t.Context(), "module constraints"); err != nil {
				t.Fatal(err)
			}
			repo, err := repository.Open(fixture.Dir)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := discovery.PlanGoUpdates(t.Context(), repo, resolver, lib, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Updates) != 1 {
				t.Fatalf("expected one module: %+v", plan)
			}
			row := plan.Updates[0]
			if len(tc.want) == 0 {
				if row.Status != "blocked" || row.Target != "" || row.Reason == "" {
					t.Fatalf("expected blocked target: %+v", row)
				}
				return
			}
			var got []string
			for _, pin := range row.Consumers {
				got = append(got, pin.Manifest)
			}
			if row.Status != "outdated" || row.Target != "v1.2.0" || !slices.Equal(got, tc.want) {
				t.Fatalf("plan = %+v, want update for %v", row, tc.want)
			}
		})
	}
}

// Reject a version query before trying to open a missing checkout.
func TestGoPlanInvalidModule(t *testing.T) {
	cmd, err := NewCommand("")
	if err != nil {
		t.Fatal(err)
	}
	cmd.SetArgs([]string{"go", "--repo", filepath.Join(t.TempDir(), "missing"), "--module", "example.com/lib@v1.0.0"})
	var exit *depctl.ExitError
	if err := cmd.ExecuteContext(t.Context()); !errors.As(err, &exit) || exit.Code != depctl.ExitInvalid || !strings.Contains(err.Error(), "invalid --module") {
		t.Fatalf("expected invalid --module, got %v", err)
	}
}
