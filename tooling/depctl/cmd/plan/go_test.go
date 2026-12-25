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

// Exercise the real resolver with an isolated module proxy and no network access.
func TestGoPlan(t *testing.T) {
	fixture, err := testkit.CreateFixture(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	proxy := t.TempDir()
	t.Setenv("GOPROXY", "file://"+proxy)
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOPRIVATE", "")
	t.Setenv("GONOPROXY", "none")
	for name, version := range map[string]string{"example.com/library": "v1.2.0", "example.com/current": "v1.0.0"} {
		prefix := filepath.Join(proxy, name, "@v")
		writePlanFile(t, filepath.Join(prefix, "list"), version+"\n")
		writePlanFile(t, filepath.Join(prefix, version+".info"), `{"Version":"`+version+`","Time":"2026-01-01T00:00:00Z"}`)
		writePlanFile(t, filepath.Join(prefix, version+".mod"), "module "+name+"\n")
	}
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
			t.Setenv("GOFLAGS", tc.flags)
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
			var plan discovery.GoUpdatePlan
			if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
				t.Fatal(err)
			}
			rows := plan.Modules
			if tc.partial {
				if len(rows) != 3 || rows[0].Module != "example.com/broken" || rows[0].Status != "error" || rows[0].Reason == "" || rows[1].Status != "current" || rows[1].Target != "" {
					t.Fatalf("unexpected plan: %+v", rows)
				}
				rows = rows[2:]
			}
			want := []discovery.GoConsumer{
				{Manifest: "app/go.mod", Current: "v1.0.0"},
				{Manifest: "other/go.mod", Current: "v1.0.0", Indirect: true},
				{Manifest: "standalone/go.mod", Current: "v1.1.0"},
			}
			if len(rows) != 1 || rows[0].Module != "example.com/library" || rows[0].Target != "v1.2.0" || rows[0].Status != "outdated" || !slices.Equal(rows[0].Consumers, want) {
				t.Fatalf("unexpected grouped update: %+v", rows)
			}
		})
	}
}

// TestGoPlanConstraints checks that committed rules affect only the consumers they govern.
func TestGoPlanConstraints(t *testing.T) {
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
			plan, err := discovery.PlanGoUpdates(t.Context(), repo, testkit.FakeResolver{Modules: map[string]string{lib: "v1.2.0"}}, lib)
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Modules) != 1 {
				t.Fatalf("expected one module: %+v", plan)
			}
			row := plan.Modules[0]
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
