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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadRuleSet(t *testing.T) {
	files := mapReader{
		"observability/alerts-a.yaml": `prometheusRules:
  rulesFolders:
  - alerts
  - ../service/alerts/service-prometheusRule.yaml
  untestedRules:
  - untested/upstream.yaml
  testDependencies:
  - recording-rules-a.yaml
  outputBicep: ../generated/zzz_AlertingRules.bicep
`,
		"observability/recording-rules-a.yaml": `prometheusRules:
  rulesFolders:
  - recording-rules
  untestedRules:
  - untested/not-loaded-for-dependencies.yaml
  outputBicep: ../generated/zzz_RecordingRules.bicep
`,
		"observability/alerts/a-prometheusRule.yaml": promRuleYAML(testGroup{name: "a", rules: []testRule{
			{alert: "AlertA", expr: "foo_total > 0"},
		}}),
		"observability/alerts/a-prometheusRule_test.yaml": "rule_files: []\n",
		"service/alerts/service-prometheusRule.yaml": promRuleYAML(testGroup{name: "svc", rules: []testRule{
			{alert: "ServiceAlert", expr: "rate(svc_requests_total[5m]) > 1"},
			{alert: "BrokenAlert", expr: "rate(svc_requests_total[5m]"},
		}}),
		"observability/untested/upstream.yaml": promRuleYAML(testGroup{name: "upstream", rules: []testRule{
			{alert: "UpstreamAlert", expr: "up == 0"},
		}}),
		"observability/untested/not-loaded-for-dependencies.yaml": "not: loaded",
		"observability/recording-rules/r-recordingRule.yaml": promRuleYAML(testGroup{name: "rec", rules: []testRule{
			{record: "job:foo:rate5m", expr: "sum by (job) (rate(foo_total[5m]))"},
		}}),
		"observability/recording-rules/r-recordingRule_test.yaml": "rule_files: []\n",
	}

	set, err := LoadRuleSet(files, []string{"observability/alerts-a.yaml"}, false)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"observability/alerts/a-prometheusRule.yaml",
		"observability/recording-rules/r-recordingRule.yaml",
		"observability/untested/upstream.yaml",
		"service/alerts/service-prometheusRule.yaml",
	}, set.RuleFiles, "rule folders (without _test files), untested rules and test dependency folders are loaded")
	assert.Equal(t, []string{"observability/alerts-a.yaml", "observability/recording-rules-a.yaml"}, set.ConfigFiles)
	assert.Equal(t, []string{"generated/zzz_AlertingRules.bicep", "generated/zzz_RecordingRules.bicep"}, set.OutputFiles)

	byName := map[string]Rule{}
	for _, r := range set.Rules {
		byName[r.Name] = r
	}
	require.Len(t, byName, 5)
	assert.Equal(t, KindRecord, byName["job:foo:rate5m"].Kind)
	assert.Equal(t, []string{"foo_total"}, byName["job:foo:rate5m"].metrics)
	assert.Equal(t, KindAlert, byName["ServiceAlert"].Kind)
	assert.Equal(t, "svc", byName["ServiceAlert"].Group)
	assert.Equal(t, "service/alerts/service-prometheusRule.yaml", byName["ServiceAlert"].File)
	assert.Error(t, byName["BrokenAlert"].parseErr, "invalid PromQL is recorded on the rule, not returned")
}

func TestLoadRuleSetMissingFiles(t *testing.T) {
	files := mapReader{
		"observability/alerts-a.yaml": configYAML([]string{"alerts/missing-prometheusRule.yaml"}),
	}

	t.Run("missing config is an error at head", func(t *testing.T) {
		_, err := LoadRuleSet(files, []string{"observability/alerts-new.yaml"}, false)
		require.ErrorContains(t, err, "observability/alerts-new.yaml")
	})
	t.Run("missing config is skipped at base", func(t *testing.T) {
		set, err := LoadRuleSet(files, []string{"observability/alerts-new.yaml"}, true)
		require.NoError(t, err)
		assert.Empty(t, set.Rules)
		assert.Empty(t, set.ConfigFiles)
	})
	t.Run("missing rule file is an error", func(t *testing.T) {
		_, err := LoadRuleSet(files, []string{"observability/alerts-a.yaml"}, true)
		require.ErrorContains(t, err, "alerts/missing-prometheusRule.yaml")
	})
	t.Run("rule path outside the repository is an error", func(t *testing.T) {
		escaping := mapReader{"observability/alerts-a.yaml": configYAML([]string{"../../elsewhere.yaml"})}
		_, err := LoadRuleSet(escaping, []string{"observability/alerts-a.yaml"}, false)
		require.ErrorContains(t, err, "outside the repository")
	})
	t.Run("invalid rule file is an error", func(t *testing.T) {
		invalid := mapReader{
			"observability/alerts-a.yaml":      configYAML([]string{"alerts/x.yaml"}),
			"observability/alerts/x.yaml":      "spec: {}\n",
			"observability/alerts/x_test.yaml": "rule_files: []\n",
		}
		_, err := LoadRuleSet(invalid, []string{"observability/alerts-a.yaml"}, false)
		require.ErrorContains(t, err, "no groups found")
	})
}

func TestWorkTreeReader(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "rules", "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "rules", "b.yaml"), []byte("b"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "rules", "nested", "a.yaml"), []byte("a"), 0o644))
	require.NoError(t, os.Symlink("b.yaml", filepath.Join(root, "rules", "link.yaml")))
	reader := WorkTree{Root: root}

	files, err := reader.ListFiles("rules")
	require.NoError(t, err)
	assert.Equal(t, []string{"rules/b.yaml", "rules/nested/a.yaml"}, files, "only regular files, like the generator's walk")

	files, err = reader.ListFiles("rules/b.yaml")
	require.NoError(t, err)
	assert.Equal(t, []string{"rules/b.yaml"}, files)

	content, err := reader.ReadFile("rules/nested/a.yaml")
	require.NoError(t, err)
	assert.Equal(t, "a", string(content))

	_, err = reader.ListFiles("missing")
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, err = reader.ReadFile("missing.yaml")
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestBaseConfigs(t *testing.T) {
	base := mapReader{
		// The old names of configs that the change renames.
		"observability/observability.yaml":    configYAML([]string{"alerts/a-prometheusRule.yaml"}),
		"observability/observability-rp.yaml": configYAML([]string{"alerts/b-prometheusRule.yaml"}),
		// Configs that exist on both sides.
		"observability/recording-rules-a.yaml": configYAML([]string{"recording-rules/r.yaml"}),
		// Files that are not rule configs.
		"observability/component-map.yaml":           "components: []\n",
		"observability/alert-metric-exemptions.yaml": "exemptions: []\n",
		"observability/alerts/a-prometheusRule.yaml": "spec: {}\n",
		"observability/notes.txt":                    "prometheusRules: {}\n",
		"elsewhere/alerts-x.yaml":                    configYAML([]string{"alerts/x.yaml"}),
	}

	t.Run("configs that exist at base", func(t *testing.T) {
		configs, err := BaseConfigs(base, []string{"observability/recording-rules-a.yaml"})
		require.NoError(t, err)
		assert.Equal(t, []string{"observability/recording-rules-a.yaml"}, configs)
	})
	t.Run("renamed configs bring the base configs of their directory", func(t *testing.T) {
		configs, err := BaseConfigs(base, []string{"observability/alerts-sl-services.yaml", "observability/alerts-rp-services.yaml", "observability/recording-rules-a.yaml"})
		require.NoError(t, err)
		assert.Equal(t, []string{
			"observability/alerts-sl-services.yaml",
			"observability/alerts-rp-services.yaml",
			"observability/recording-rules-a.yaml",
			"observability/observability-rp.yaml",
			"observability/observability.yaml",
		}, configs)
	})
	t.Run("a new directory has no base configs", func(t *testing.T) {
		configs, err := BaseConfigs(base, []string{"newdir/alerts-a.yaml"})
		require.NoError(t, err)
		assert.Equal(t, []string{"newdir/alerts-a.yaml"}, configs)
	})
}
