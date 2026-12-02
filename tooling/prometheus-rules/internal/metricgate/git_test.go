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

package metricgate

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testRepo is a throwaway git repository.
type testRepo struct {
	t   *testing.T
	dir string
}

func newTestRepo(t *testing.T) *testRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	r := &testRepo{t: t, dir: t.TempDir()}
	r.git("init", "--quiet")
	r.git("symbolic-ref", "HEAD", "refs/heads/main")
	return r
}

// testGitEnv drops variables that would point git at another repository.
func testGitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		switch strings.SplitN(kv, "=", 2)[0] {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES":
			continue
		}
		env = append(env, kv)
	}
	return env
}

func (r *testRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = testGitEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(r.t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func (r *testRepo) write(files map[string]string) {
	r.t.Helper()
	for name, content := range files {
		p := filepath.Join(r.dir, filepath.FromSlash(name))
		require.NoError(r.t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(r.t, os.WriteFile(p, []byte(content), 0o644))
	}
}

func (r *testRepo) commit(message string) string {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "--quiet", "--allow-empty", "-m", message)
	return r.git("rev-parse", "HEAD")
}

func (r *testRepo) status() string {
	r.t.Helper()
	return r.git("status", "--porcelain", "--untracked-files=all")
}

func TestParseUnifiedDiff(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/pkg/metrics.go b/pkg/metrics.go",
		"index 1111111..2222222 100644",
		"--- a/pkg/metrics.go",
		"+++ b/pkg/metrics.go",
		"@@ -10,0 +11,2 @@ var (",
		`+	Name: "new_requests_total",`,
		"+++ content that looks like a header",
		"@@ -20 +22 @@",
		"-	old_line_total",
		"+	replaced_line_total",
		"diff --git a/removed.go b/removed.go",
		"deleted file mode 100644",
		"--- a/removed.go",
		"+++ /dev/null",
		"@@ -1 +0,0 @@",
		"-gone_total",
		`diff --git "a/with \"quote\".txt" "b/with \"quote\".txt"`,
		"new file mode 100644",
		"--- /dev/null",
		`+++ "b/with \"quote\".txt"`,
		"@@ -0,0 +1 @@",
		"+quoted_total",
		"diff --git a/with space.txt b/with space.txt",
		"new file mode 100644",
		"--- /dev/null",
		"+++ b/with space.txt\t",
		"@@ -0,0 +1 @@",
		"+spaced_total",
		"diff --git a/blob.bin b/blob.bin",
		"index 3333333..4444444 100644",
		"Binary files a/blob.bin and b/blob.bin differ",
		"",
	}, "\n")

	var got []string
	require.NoError(t, parseUnifiedDiff(strings.NewReader(diff), func(file, line string) {
		got = append(got, file+": "+line)
	}))
	assert.Equal(t, []string{
		`pkg/metrics.go: 	Name: "new_requests_total",`,
		"pkg/metrics.go: ++ content that looks like a header",
		"pkg/metrics.go: 	replaced_line_total",
		`with "quote".txt: quoted_total`,
		"with space.txt: spaced_total",
	}, got)
}

func TestLineTokens(t *testing.T) {
	var got []string
	lineTokens(`	Name: "frontend_requests_total", Help: 'x', job:foo:rate5m{a="b"} 1e10 my_metric:`, func(token string) {
		got = append(got, token)
	})
	assert.Equal(t, []string{
		"Name:", "Name", "frontend_requests_total", "Help:", "Help", "x", "job:foo:rate5m", "a", "b", "e10", "my_metric:", "my_metric",
	}, got)
}

func TestScanExclusions(t *testing.T) {
	exclusions := scanExclusions{
		paths: map[string]bool{
			"observability/alerts/x-prometheusRule.yaml": true,
			"observability/alert-metric-exemptions.yaml": true,
		},
		dirs: map[string]bool{"observability/alerts": true},
	}
	for p, want := range map[string]bool{
		"observability/alerts/x-prometheusRule.yaml":                               true,
		"observability/alerts/kubernetesControlPlane-prometheusRule.yaml.diff":     true,
		"observability/alerts/kubernetesControlPlane-prometheusRule.upstream.yaml": true,
		"observability/alerts/nested/other.yaml":                                   false,
		"observability/grafana-dashboards/maestro/maestro-server.json":             true,
		"observability/alert-metric-exemptions.yaml":                               true,
		"observability/alerts/x-prometheusRule_test.yaml":                          true,
		"backend/alerts/backend-prometheusRule_test.yml":                           true,
		"tooling/prometheus-rules/testdata/x.yaml":                                 true,
		"testdata/top.yaml":                          true,
		"docs/alerts.md":                             true,
		"docs/diagram.png":                           true,
		"frontend/README.md":                         true,
		"frontend/pkg/metrics/metrics.go":            false,
		"frontend/pkg/metrics/metrics_test.go":       false,
		"dev-infrastructure/modules/metrics/x.bicep": false,
		"observability/alerts-rp-services.yaml":      false,
	} {
		assert.Equal(t, want, exclusions.excluded(p), p)
	}
}

func TestGitTree(t *testing.T) {
	repo := newTestRepo(t)
	repo.write(map[string]string{
		"observability/alerts/x.yaml":      "x: base\n",
		"observability/alerts/x_test.yaml": "tests: []\n",
		"observability/config.yaml":        "config: base\n",
	})
	require.NoError(t, os.Symlink("x.yaml", filepath.Join(repo.dir, "observability", "alerts", "link.yaml")))
	base := repo.commit("base")
	repo.write(map[string]string{"observability/alerts/x.yaml": "x: changed\n", "observability/alerts/new.yaml": "new\n"})
	repo.commit("head")
	repo.write(map[string]string{"observability/alerts/x.yaml": "x: uncommitted\n"})

	tree := GitTree{Git: &Git{Dir: repo.dir}, Rev: base}
	content, err := tree.ReadFile("observability/alerts/x.yaml")
	require.NoError(t, err)
	assert.Equal(t, "x: base\n", string(content), "files are read from the base revision")

	_, err = tree.ReadFile("observability/alerts/new.yaml")
	assert.ErrorIs(t, err, os.ErrNotExist)

	files, err := tree.ListFiles("observability/alerts")
	require.NoError(t, err)
	assert.Equal(t, []string{"observability/alerts/x.yaml", "observability/alerts/x_test.yaml"}, files, "symlinks are skipped like in the generator's walk")

	files, err = tree.ListFiles("observability/config.yaml")
	require.NoError(t, err)
	assert.Equal(t, []string{"observability/config.yaml"}, files)

	_, err = tree.ListFiles("observability/missing")
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestGitLookups(t *testing.T) {
	repo := newTestRepo(t)
	repo.write(map[string]string{
		"pkg/metrics.go":              "package pkg\n\nconst existing = \"existing_total\"\n",
		"observability/alerts/r.yaml": "rules: []\n",
		"docs/metrics.md":             "# Metrics\n",
	})
	base := repo.commit("base")
	repo.write(map[string]string{
		"pkg/metrics.go": "package pkg\n\nconst existing = \"existing_total\"\nconst committed = \"committed_new_total\"\n",
	})
	repo.commit("add a metric")
	repo.write(map[string]string{
		// Uncommitted and untracked changes are part of the working tree.
		"pkg/metrics.go":                   "package pkg\n\nconst existing = \"existing_total\"\nconst committed = \"committed_new_total\"\nconst uncommitted = \"uncommitted_new_total\"\n",
		"pkg/untracked.go":                 "package pkg\n\nconst untracked = \"untracked_new_total\"\n",
		"pkg/blob.bin":                     "\x00binary_only_total",
		"observability/alerts/r.yaml":      "rules: []\n# rule_only_total\n",
		"observability/alerts/r_test.yaml": "input_series: test_only_total\n",
		"docs/metrics.md":                  "# Metrics\n\ndoc_only_total\n",
		"cmd/testdata/fixture.txt":         "testdata_only_total\n",
	})
	statusBefore := repo.status()

	lookups := &gitLookups{
		git:      &Git{Dir: repo.dir},
		base:     base,
		excluded: scanExclusions{paths: map[string]bool{"observability/alerts/r.yaml": true}}.excluded,
	}
	added, err := lookups.AddedTokens(func(token string) bool { return strings.HasSuffix(token, "_total") })
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"committed_new_total":   "pkg/metrics.go",
		"uncommitted_new_total": "pkg/metrics.go",
		"untracked_new_total":   "pkg/untracked.go",
	}, added, "rule files, tests, testdata, docs, binaries and unchanged lines do not introduce names")

	found, err := lookups.BaseTreeContains([]string{"committed_new_total", "existing_total", "existing", "missing_name"})
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"existing_total": true, "existing": true}, found)

	var many []string
	for i := 0; i < 2*grepBatchSize+3; i++ {
		many = append(many, fmt.Sprintf("absent_name_%d", i))
	}
	many = append(many, "existing_total")
	found, err = lookups.BaseTreeContains(many)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"existing_total": true}, found, "tokens are searched in batches")

	assert.Equal(t, statusBefore, repo.status(), "lookups must not modify the repository")
}

func TestGitBicepRecords(t *testing.T) {
	repo := newTestRepo(t)
	repo.write(map[string]string{
		"dev-infrastructure/modules/metrics/underlay.bicep": `resource underlay 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  properties: {
    rules: [
      {
        record: 'underlay_clusters'
        expression: 'vector(1)'
      }
    ]
  }
}
`,
		"dev-infrastructure/modules/metrics/rules/defaults.bicep": "    rules: [\n      {\n        record:   'node_namespace_pod_container:container_memory_rss'\n      }\n      {\n        record: 'underlay_clusters'\n      }\n    ]\n",
		"docs/records.md": "record: 'not_from_bicep'\n",
	})
	base := repo.commit("base")
	repo.write(map[string]string{"dev-infrastructure/modules/metrics/new.bicep": "record: 'added_after_base'\n"})
	repo.commit("head")

	records, err := (&Git{Dir: repo.dir}).BicepRecords(base)
	require.NoError(t, err)
	assert.Equal(t, []string{"node_namespace_pod_container:container_memory_rss", "underlay_clusters"}, records)

	empty := newTestRepo(t)
	empty.write(map[string]string{"README.md": "no bicep\n"})
	records, err = (&Git{Dir: empty.dir}).BicepRecords(empty.commit("base"))
	require.NoError(t, err)
	assert.Empty(t, records)
}

func TestGitCommits(t *testing.T) {
	repo := newTestRepo(t)
	repo.write(map[string]string{"sub/dir/a.txt": "a\n"})
	base := repo.commit("base")
	repo.git("update-ref", "refs/remotes/origin/main", base)
	head := repo.commit("head")
	git := &Git{Dir: repo.dir}

	root, err := FindRepoRoot(filepath.Join(repo.dir, "sub", "dir"))
	require.NoError(t, err)
	wantRoot, err := filepath.EvalSymlinks(repo.dir)
	require.NoError(t, err)
	gotRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	assert.Equal(t, wantRoot, gotRoot)

	sha, err := git.ResolveCommit("HEAD")
	require.NoError(t, err)
	assert.Equal(t, head, sha)
	sha, err = git.ResolveCommit(base[:10])
	require.NoError(t, err)
	assert.Equal(t, base, sha)
	_, err = git.ResolveCommit("0123456789012345678901234567890123456789")
	assert.Error(t, err, "a SHA that is not in the repository")
	_, err = git.ResolveCommit("--output=/tmp/x")
	assert.Error(t, err, "options are not accepted as revisions")

	mergeBase, err := git.MergeBase("HEAD", "origin/main")
	require.NoError(t, err)
	assert.Equal(t, base, mergeBase)
	assert.True(t, git.IsAncestor(base, head))
	assert.False(t, git.IsAncestor(head, base))
}

func TestRunLocal(t *testing.T) {
	repo := newTestRepo(t)
	repo.write(map[string]string{
		"observability/alerts-a.yaml": configYAML([]string{"alerts/a-prometheusRule.yaml"}),
		"observability/alerts/a-prometheusRule.yaml": promRuleYAML(testGroup{name: "a", rules: []testRule{
			{alert: "Old", expr: "known_total > 0"},
		}}),
		"observability/alert-metric-exemptions.yaml": "exemptions: []\n",
	})
	base := repo.commit("base")
	repo.write(map[string]string{
		"observability/alerts/a-prometheusRule.yaml": promRuleYAML(testGroup{name: "a", rules: []testRule{
			{alert: "Old", expr: "known_total > 0"},
			{alert: "New", expr: "unknown_total > 0"},
		}}),
	})
	noProw := func(string) string { return "" }
	opts := Options{
		ConfigFiles:    []string{"alerts-a.yaml"},
		ExemptionsFile: "alert-metric-exemptions.yaml",
		Dir:            filepath.Join(repo.dir, "observability"),
		Getenv:         noProw,
	}

	t.Run("without origin/main the gate is skipped with a warning", func(t *testing.T) {
		var out strings.Builder
		passed, err := Run(opts, &out)
		require.NoError(t, err)
		assert.True(t, passed)
		assert.Contains(t, out.String(), "WARNING: alert metric gate skipped: cannot determine the base commit")
	})

	repo.git("update-ref", "refs/remotes/origin/main", base)
	t.Run("the merge base with origin/main is the base", func(t *testing.T) {
		var out strings.Builder
		passed, err := Run(opts, &out)
		require.NoError(t, err)
		assert.False(t, passed)
		assert.Contains(t, out.String(), "alert metric gate: base "+base+" (git merge-base HEAD origin/main)")
		assert.Contains(t, out.String(), "- unknown_total  [unknown-metric]")
	})
	t.Run("exempted", func(t *testing.T) {
		repo.write(map[string]string{"observability/alert-metric-exemptions.yaml": "exemptions:\n- metric: unknown_total\n  reason: emitted in PROD\n"})
		var out strings.Builder
		passed, err := Run(opts, &out)
		require.NoError(t, err)
		assert.True(t, passed, out.String())
		assert.Contains(t, out.String(), "unknown_total (exempted)")
	})
	t.Run("invalid exemptions file is an error", func(t *testing.T) {
		repo.write(map[string]string{"observability/alert-metric-exemptions.yaml": "exemptions:\n- metric: unknown_total\n"})
		_, err := Run(opts, &strings.Builder{})
		require.ErrorContains(t, err, "observability/alert-metric-exemptions.yaml: exemptions[0] (metric unknown_total): reason is required")
	})
	t.Run("outside a repository the gate is skipped with a warning", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "alerts-a.yaml"), []byte(configYAML(nil)), 0o644))
		var out strings.Builder
		passed, err := Run(Options{ConfigFiles: []string{"alerts-a.yaml"}, Dir: dir, Getenv: noProw}, &out)
		require.NoError(t, err)
		assert.True(t, passed)
		assert.Contains(t, out.String(), "WARNING: alert metric gate skipped: cannot determine the base commit")
	})
	t.Run("config outside the repository is an error", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "alerts-x.yaml")
		require.NoError(t, os.WriteFile(outside, []byte(configYAML(nil)), 0o644))
		_, err := Run(Options{ConfigFiles: []string{outside}, Dir: repo.dir, Getenv: noProw, BaseRef: base}, &strings.Builder{})
		require.ErrorContains(t, err, "is outside the repository")
	})
}
