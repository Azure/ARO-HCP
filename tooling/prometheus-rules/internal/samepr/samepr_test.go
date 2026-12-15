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
	record := func(name string, uses ...string) rule {
		return rule{Source: ruleDirectory + "generatedRecordingRules.bicep", Record: name, Uses: uses}
	}
	alert := func(uses ...string) rule {
		return rule{Source: ruleDirectory + "generatedPrometheusAlertingRules.bicep", Alert: "High", Uses: uses}
	}
	raw := alert("B")
	indirect := alert("A")
	oldA := record("A", "raw")
	newA := record("A", "B")
	b := record("B", "raw")
	hcp := b
	hcp.Source = ruleDirectory + "generatedHCPRecordingRules.bicep"
	open := alert()
	open.Open = true
	openWithExact := alert("B")
	openWithExact.Open = true
	authored := raw
	authored.Source = "component/alerts/rules.yaml"
	authoredRecord := b
	authoredRecord.Source = "observability/recording-rules/test.yaml"
	upstream := raw
	upstream.Source = upstreamSource
	directChain := "High (" + raw.Source + ") -> B (" + b.Source + ")"
	indirectChain := "High (" + raw.Source + ") -> A (" + oldA.Source + ") -> B (" + b.Source + ")"
	for _, tc := range []struct {
		name       string
		base, head []rule
		want       string
	}{
		{"direct", nil, []rule{raw, b}, directChain},
		{"authored alert only", nil, []rule{authored, b}, ""},
		{"authored record only", nil, []rule{raw, authoredRecord}, ""},
		{"authored and deployed copies", nil, []rule{authored, authoredRecord, raw, b}, directChain},
		{"promoted upstream alert", nil, []rule{upstream, raw, b}, ""},
		{"existing record", []rule{b}, []rule{raw, b}, ""},
		{"threshold edit and new producer", []rule{raw}, []rule{raw, b}, ""},
		{"record only", nil, []rule{b}, ""},
		{"raw metric only", nil, []rule{raw}, ""},
		{"different workspace", nil, []rule{raw, hcp}, ""},
		{"ambiguous selector at base", []rule{open}, []rule{raw, b}, ""},
		{"ambiguous selector at head", nil, []rule{open, b}, ""},
		{"exact selector alongside open selector", nil, []rule{openWithExact, b}, directChain},
		{"indirect unchanged alert", []rule{indirect, oldA}, []rule{indirect, newA, b}, indirectChain},
		{"old indirect selection", []rule{indirect, newA}, []rule{indirect, newA, b}, ""},
		{"ambiguous intermediate", []rule{indirect, oldA}, []rule{indirect, oldA, newA, b}, ""},
		{"cycle", []rule{indirect, record("A", "A")}, []rule{indirect, record("A", "A", "B"), b}, indirectChain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGitTest(t)
			g.run("init", "-q")
			write := func(rules []rule) {
				snapshot := []rule{{Source: "unused.yaml", Alert: "Baseline", Uses: []string{}}}
				for _, r := range rules {
					if r.Uses == nil {
						r.Uses = []string{}
					}
					snapshot = append(snapshot, r)
				}
				data, err := yaml.Marshal(snapshot)
				require.NoError(t, err)
				g.writeFile(corpusPath, string(data))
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
	g.writeFile(corpusPath, "- source: old.yaml\n  alert: Existing\n  input: up\n  plan: {}\n")
	g.run("add", "-A")
	g.run("commit", "-qm", "legacy corpus")
	legacy := strings.TrimSpace(g.run("rev-parse", "HEAD"))
	g.writeFile(corpusPath, "- source: example.yaml\n  record: metric\n  uses: []\n")
	g.run("add", "-A")
	g.run("commit", "-qm", "inventory")
	require.NoError(t, Run(&out, git, env))
	require.Contains(t, out.String(), "base predates")
	base = legacy
	out.Reset()
	require.NoError(t, Run(&out, git, env))
	require.Contains(t, out.String(), "base predates")
}
