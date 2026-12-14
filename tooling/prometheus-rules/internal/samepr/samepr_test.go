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

package samepr

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"sigs.k8s.io/yaml"

	"github.com/Azure/ARO-HCP/tooling/prometheus-rules/pkg/ruleinventory"
)

// gitTest runs git commands and writes files in a throwaway repository.
type gitTest struct {
	t   *testing.T
	dir string
}

func newGitTest(t *testing.T) *gitTest {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	return &gitTest{t: t, dir: t.TempDir()}
}

func (g *gitTest) run(args ...string) string {
	g.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = g.dir
	out, err := cmd.CombinedOutput()
	require.NoError(g.t, err, string(out))
	return string(out)
}

func (g *gitTest) writeFile(file, content string) {
	g.t.Helper()
	file = filepath.Join(g.dir, file)
	require.NoError(g.t, os.MkdirAll(filepath.Dir(file), 0o755))
	require.NoError(g.t, os.WriteFile(file, []byte(content), 0o644))
}

func TestRunWithGit(t *testing.T) {
	record := func(name string, uses ...string) ruleinventory.Rule {
		return ruleinventory.Rule{Target: "services", Source: "records.yaml", Record: name, Uses: uses}
	}
	alert := func(uses ...string) ruleinventory.Rule {
		return ruleinventory.Rule{Target: "services", Source: "alerts.yaml", Alert: "High", Uses: uses}
	}
	raw := alert("B")
	indirect := alert("A")
	oldA := record("A", "raw")
	newA := record("A", "B")
	b := record("B", "raw")
	hcp := b
	hcp.Target = "hcps"
	open := alert()
	open.Open = true
	openWithExact := alert("B")
	openWithExact.Open = true
	for _, tc := range []struct {
		name       string
		base, head []ruleinventory.Rule
		want       string
	}{
		{"direct", nil, []ruleinventory.Rule{raw, b}, "High (alerts.yaml) -> B (records.yaml)"},
		{"existing record", []ruleinventory.Rule{b}, []ruleinventory.Rule{raw, b}, ""},
		{"threshold edit and new producer", []ruleinventory.Rule{raw}, []ruleinventory.Rule{raw, b}, ""},
		{"record only", nil, []ruleinventory.Rule{b}, ""},
		{"raw metric only", nil, []ruleinventory.Rule{raw}, ""},
		{"different workspace", nil, []ruleinventory.Rule{raw, hcp}, ""},
		{"ambiguous selector at base", []ruleinventory.Rule{open}, []ruleinventory.Rule{raw, b}, ""},
		{"ambiguous selector at head", nil, []ruleinventory.Rule{open, b}, ""},
		{"exact selector alongside open selector", nil, []ruleinventory.Rule{openWithExact, b}, "High (alerts.yaml) -> B (records.yaml)"},
		{"indirect unchanged alert", []ruleinventory.Rule{indirect, oldA}, []ruleinventory.Rule{indirect, newA, b}, "High (alerts.yaml) -> A (records.yaml) -> B (records.yaml)"},
		{"old indirect selection", []ruleinventory.Rule{indirect, newA}, []ruleinventory.Rule{indirect, newA, b}, ""},
		{"ambiguous intermediate", []ruleinventory.Rule{indirect, oldA}, []ruleinventory.Rule{indirect, oldA, newA, b}, ""},
		{"cycle", []ruleinventory.Rule{indirect, record("A", "A")}, []ruleinventory.Rule{indirect, record("A", "A", "B"), b}, "High (alerts.yaml) -> A (records.yaml) -> B (records.yaml)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGitTest(t)
			g.run("init", "-q")
			write := func(rules []ruleinventory.Rule) {
				data, err := yaml.Marshal(ruleinventory.Inventory{Version: 1, Rules: rules})
				require.NoError(t, err)
				g.writeFile(ruleinventory.Path, string(data))
				g.run("add", "-A")
				g.run("commit", "--allow-empty", "-qm", "snapshot")
			}
			write(tc.base)
			base := strings.TrimSpace(g.run("rev-parse", "HEAD"))
			write(tc.head)
			git, err := ExecGit(g.dir)
			require.NoError(t, err)
			var out bytes.Buffer
			err = Run(&out, git, func(k string) string {
				if k == "BASE_REF" {
					return base
				}
				return ""
			})
			if tc.want == "" {
				require.NoError(t, err)
				require.Contains(t, out.String(), "PASS")
			} else {
				require.ErrorContains(t, err, "split this PR")
				require.Contains(t, out.String(), tc.want)
			}
			require.Empty(t, g.run("status", "--short"))
		})
	}
}

func TestBaseSelection(t *testing.T) {
	g := newGitTest(t)
	g.run("init", "-q")
	g.run("commit", "--allow-empty", "-qm", "fork")
	base := strings.TrimSpace(g.run("rev-parse", "HEAD"))
	g.run("checkout", "-qb", "advanced")
	g.run("commit", "--allow-empty", "-qm", "advance")
	g.run("checkout", "--detach", base)
	g.run("commit", "--allow-empty", "-qm", "PR")
	git, err := ExecGit(g.dir)
	require.NoError(t, err)
	for _, tc := range []struct {
		name                        string
		env                         map[string]string
		wantBase, wantSkip, wantErr string
	}{
		{"advanced ref", map[string]string{"BASE_REF": "advanced"}, base, "", ""},
		{"explicit ref during rehearsal", map[string]string{"BASE_REF": "advanced", "JOB_NAME": "rehearse-foo"}, base, "", ""},
		{"presubmit", map[string]string{"JOB_TYPE": "presubmit", "PULL_BASE_SHA": base}, base, "", ""},
		{"missing SHA", map[string]string{"JOB_TYPE": "presubmit"}, "", "", "PULL_BASE_SHA"},
		{"unknown ref", map[string]string{"BASE_REF": "missing"}, "", "", "not a commit"},
		{"rehearsal", map[string]string{"JOB_NAME": "rehearse-foo"}, "", "SKIP", ""},
		{"postsubmit", map[string]string{"JOB_TYPE": "postsubmit"}, "", "SKIP", ""},
		{"no local base", nil, "", "WARNING", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rev, skip, err := resolveBase(git, func(k string) string { return tc.env[k] })
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantBase, rev)
			if tc.wantSkip == "" {
				require.Empty(t, skip)
			} else {
				require.Contains(t, skip, tc.wantSkip)
			}
		})
	}
}

func TestInventoryRollout(t *testing.T) {
	g := newGitTest(t)
	g.run("init", "-q")
	g.run("commit", "--allow-empty", "-qm", "before inventory")
	base := strings.TrimSpace(g.run("rev-parse", "HEAD"))
	git, err := ExecGit(g.dir)
	require.NoError(t, err)
	env := func(k string) string {
		if k == "BASE_REF" {
			return base
		}
		return ""
	}
	var out bytes.Buffer
	require.Error(t, Run(&out, git, env), "missing HEAD inventory")
	g.writeFile(ruleinventory.Path, "version: 1\nrules: []\n")
	g.run("add", "-A")
	g.run("commit", "-qm", "inventory")
	require.NoError(t, Run(&out, git, env))
	require.Contains(t, out.String(), "base predates")
}
