// Copyright 2025 Microsoft Corporation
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

package internal

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"
)

// testRunbookURL satisfies the generator's runbook_url checks in test fixtures.
const testRunbookURL = "https://aka.ms/arohcp-runbook-example"

func TestNewOptions(t *testing.T) {
	opts := NewOptions()
	assert.NotNil(t, opts)
	assert.Empty(t, opts.ruleFiles)
	assert.Empty(t, opts.outputBicep)
}

func TestReadRulesFile(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		expectError bool
		errorMsg    string
	}{
		{
			name: "valid rules file",
			content: `
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: test-rules
spec:
  groups:
  - name: test.rules
    rules:
    - alert: TestAlert
      expr: up == 0
      for: 5m
`,
			expectError: false,
		},
		{
			name: "no groups in spec",
			content: `
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: test-rules
spec: {}
`,
			expectError: true,
			errorMsg:    "no groups found",
		},
		{
			name:        "invalid yaml",
			content:     "invalid: yaml: content:",
			expectError: true,
			errorMsg:    "failed to parse input rules",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpFile := filepath.Join(t.TempDir(), "test.yaml")
			require.NoError(t, os.WriteFile(tmpFile, []byte(tt.content), 0644))

			rules, err := readRulesFile(tmpFile)

			if tt.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errorMsg)
				assert.Nil(t, rules)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, rules)
				assert.NotEmpty(t, rules.Spec.Groups)
			}
		})
	}

	t.Run("file not found", func(t *testing.T) {
		rules, err := readRulesFile("nonexistent.yaml")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to read input rules")
		assert.Nil(t, rules)
	})
}

func TestOptionsComplete(t *testing.T) {
	tests := []struct {
		name         string
		configFile   string
		setupFiles   func(tmpDir string) error
		expectError  bool
		errorMsg     string
		validateFunc func(t *testing.T, opts *Options)
	}{
		{
			name: "valid config with rules folders",
			configFile: `
prometheusRules:
  rulesFolders:
  - alerts
  outputBicep: generated.bicep
`,
			setupFiles: func(tmpDir string) error {
				alertsDir := filepath.Join(tmpDir, "alerts")
				if err := os.Mkdir(alertsDir, 0755); err != nil {
					return err
				}

				ruleContent := `
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: test-rules
spec:
  groups:
  - name: test.rules
    rules:
    - alert: TestAlert
      expr: up == 0
`
				testContent := `
rule_files:
- test.yaml
tests:
- interval: 1m
  input_series:
  - series: up
    values: '0 0 0'
  alert_rule_test:
  - eval_time: 5m
    alertname: TestAlert
    exp_alerts:
    - exp_labels:
        severity: critical
`
				if err := os.WriteFile(filepath.Join(alertsDir, "test.yaml"), []byte(ruleContent), 0644); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(alertsDir, "test_test.yaml"), []byte(testContent), 0644)
			},
			expectError: false,
			validateFunc: func(t *testing.T, opts *Options) {
				assert.Len(t, opts.ruleFiles, 1)
				assert.Contains(t, opts.outputBicep, "generated.bicep")
			},
		},
		{
			name: "untested rules",
			configFile: `
prometheusRules:
  untestedRules:
  - untested.yaml
  outputBicep: generated.bicep
`,
			setupFiles: func(tmpDir string) error {
				ruleContent := `
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: untested-rules
spec:
  groups:
  - name: untested.rules
    rules:
    - alert: UntestedAlert
      expr: up == 0
`
				return os.WriteFile(filepath.Join(tmpDir, "untested.yaml"), []byte(ruleContent), 0644)
			},
			expectError: false,
			validateFunc: func(t *testing.T, opts *Options) {
				assert.Len(t, opts.ruleFiles, 1)
				assert.Equal(t, "", opts.ruleFiles[0].TestFileBaseName)
			},
		},
		{
			name: "invalid regex replace",
			configFile: `
prometheusRules:
  untestedRules:
  - untested.yaml
  outputBicep: generated.bicep
  regexOutputReplacements:
  - from: '(badRegex'
    to: 'replacement'
`,
			expectError: true,
			errorMsg:    "invalid regex in regexOutputReplacements",
		},
		{
			name: "valid regex",
			configFile: `
prometheusRules:
  untestedRules:
  - untested.yaml
  outputBicep: generated.bicep
  regexOutputReplacements:
  - from: 'good(.+)t'
    to: 'great$1t'
`,
			setupFiles: func(tmpDir string) error {
				ruleContent := `
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: untested-rules
spec:
  groups:
  - name: untested.rules
    rules:
    - alert: goodAlert
      expr: up == 0
`
				return os.WriteFile(filepath.Join(tmpDir, "untested.yaml"), []byte(ruleContent), 0644)
			},
			expectError: false,
			validateFunc: func(t *testing.T, opts *Options) {
				assert.Len(t, opts.regexOutputReplacements, 1)
				assert.Equal(t, "good(.+)t", opts.regexOutputReplacements[0].From.String())
				assert.Equal(t, "great$1t", opts.regexOutputReplacements[0].To)
			},
		},
		{
			name:        "config file not found",
			expectError: true,
			errorMsg:    "error reading configuration file",
		},
		{
			name:        "invalid config yaml",
			configFile:  `invalid: yaml: content:`,
			expectError: true,
			errorMsg:    "error unmarshaling configFile",
		},
		{
			name: "config with labelsToExtract",
			configFile: `
prometheusRules:
  untestedRules:
  - untested.yaml
  outputBicep: generated.bicep
  labelsToExtract:
  - namespace
  - pod
  - container
`,
			setupFiles: func(tmpDir string) error {
				ruleContent := `
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: test-rules
spec:
  groups:
  - name: test.rules
    rules:
    - alert: IncludedAlert
      expr: up == 0
`
				return os.WriteFile(filepath.Join(tmpDir, "untested.yaml"), []byte(ruleContent), 0644)
			},
			expectError: false,
			validateFunc: func(t *testing.T, opts *Options) {
				require.Equal(t, []string{"namespace", "pod", "container"}, opts.labelsToExtract)
			},
		},
		{
			name: "config with includedAlertsByGroup",
			configFile: `
prometheusRules:
  untestedRules:
  - untested.yaml
  outputBicep: generated.bicep
  includedAlertsByGroup:
  - groupName: test.rules
    alerts:
    - IncludedAlert
    - AnotherIncludedAlert
`,
			setupFiles: func(tmpDir string) error {
				ruleContent := `
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: test-rules
spec:
  groups:
  - name: test.rules
    rules:
    - alert: IncludedAlert
      expr: up == 0
`
				return os.WriteFile(filepath.Join(tmpDir, "untested.yaml"), []byte(ruleContent), 0644)
			},
			expectError: false,
			validateFunc: func(t *testing.T, opts *Options) {
				assert.Len(t, opts.includedAlerts, 1)
				assert.Contains(t, opts.includedAlerts, "test.rules")
				assert.Len(t, opts.includedAlerts["test.rules"], 2)
				assert.Contains(t, opts.includedAlerts["test.rules"], "IncludedAlert")
				assert.Contains(t, opts.includedAlerts["test.rules"], "AnotherIncludedAlert")
			},
		},
		{
			name: "config with includedAlertsByGroup (multiple groups)",
			configFile: `
prometheusRules:
  untestedRules:
  - untested.yaml
  outputBicep: generated.bicep
  includedAlertsByGroup:
  - groupName: test.rules
    alerts:
    - IncludedAlert
    - AnotherIncludedAlert
  - groupName: other.rules
    alerts:
    - OtherAlert
`,
			setupFiles: func(tmpDir string) error {
				ruleContent := `
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: test-rules
spec:
  groups:
  - name: test.rules
    rules:
    - alert: IncludedAlert
      expr: up == 0
`
				return os.WriteFile(filepath.Join(tmpDir, "untested.yaml"), []byte(ruleContent), 0644)
			},
			expectError: false,
			validateFunc: func(t *testing.T, opts *Options) {
				assert.Len(t, opts.includedAlerts, 2)
				assert.Contains(t, opts.includedAlerts, "test.rules")
				assert.Len(t, opts.includedAlerts["test.rules"], 2)
				assert.Contains(t, opts.includedAlerts["test.rules"], "IncludedAlert")
				assert.Contains(t, opts.includedAlerts["test.rules"], "AnotherIncludedAlert")
				assert.Contains(t, opts.includedAlerts, "other.rules")
				assert.Len(t, opts.includedAlerts["other.rules"], 1)
				assert.Contains(t, opts.includedAlerts["other.rules"], "OtherAlert")
			},
		},
		{
			name: "config with includedAlertsByGroup and namespaces",
			configFile: `
prometheusRules:
  untestedRules:
  - untested.yaml
  outputBicep: generated.bicep
  includedAlertsByGroup:
  - groupName: kubernetes-resources
    namespaces:
    - aro-hcp
    - clusters-service
    alerts:
    - KubeQuotaAlmostFull
  - groupName: kubernetes-system
    alerts:
    - KubeClientErrors
`,
			setupFiles: func(tmpDir string) error {
				ruleContent := `
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: test-rules
spec:
  groups:
  - name: kubernetes-resources
    rules:
    - alert: KubeQuotaAlmostFull
      expr: up == 0
`
				return os.WriteFile(filepath.Join(tmpDir, "untested.yaml"), []byte(ruleContent), 0644)
			},
			expectError: false,
			validateFunc: func(t *testing.T, opts *Options) {
				assert.Len(t, opts.includedAlerts, 2)
				assert.Len(t, opts.namespaceFilters, 1)
				assert.Contains(t, opts.namespaceFilters, "kubernetes-resources")
				assert.Equal(t, []string{"aro-hcp", "clusters-service"}, opts.namespaceFilters["kubernetes-resources"])
				// Group without namespaces should not appear in namespaceFilters
				assert.NotContains(t, opts.namespaceFilters, "kubernetes-system")
			},
		},
		{
			name:       "config with explicit deps for promtool",
			configFile: "prometheusRules:\n  rulesFolders:\n  - alerts\n  testDependencies:\n  - recording-rules.yaml\n  outputBicep: generated.bicep\n",
			setupFiles: func(tmpDir string) error {
				alertsDir := filepath.Join(tmpDir, "alerts")
				if err := os.Mkdir(alertsDir, 0755); err != nil {
					return err
				}
				recDir := filepath.Join(tmpDir, "recording")
				if err := os.Mkdir(recDir, 0755); err != nil {
					return err
				}

				ruleContent := "apiVersion: monitoring.coreos.com/v1\nkind: PrometheusRule\nmetadata:\n  name: test-rules\nspec:\n  groups:\n  - name: test.rules\n    rules:\n    - alert: TestAlert\n      expr: up == 0\n"
				testContent := "rule_files:\n- test.yaml\ntests: []\n"
				recordContent := "apiVersion: monitoring.coreos.com/v1\nkind: PrometheusRule\nmetadata:\n  name: recording-rules\nspec:\n  groups:\n  - name: recording.rules\n    rules:\n    - record: my_recording_rule\n      expr: sum(up)\n"
				recConfig := "prometheusRules:\n  rulesFolders:\n  - recording/record.yaml\n  untestedRules: []\n  outputBicep: out.bicep\n"

				if err := os.WriteFile(filepath.Join(alertsDir, "test.yaml"), []byte(ruleContent), 0644); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(alertsDir, "test_test.yaml"), []byte(testContent), 0644); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(recDir, "record.yaml"), []byte(recordContent), 0644); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(tmpDir, "recording-rules.yaml"), []byte(recConfig), 0644)
			},
			expectError: false,
			validateFunc: func(t *testing.T, opts *Options) {
				assert.Len(t, opts.ruleFiles, 2)
				var hasDep bool
				for _, rf := range opts.ruleFiles {
					if rf.testDependency {
						hasDep = true
						assert.Equal(t, "record.yaml", rf.FileBaseName)
						assert.Empty(t, rf.TestFileBaseName)
					}
				}
				assert.True(t, hasDep, "expected a test dependency rule file")
			},
		},
		{
			name: "config with internal subscription filter enabled",
			configFile: `
prometheusRules:
  rulesFolders:
  - alerts
  outputBicep: generated.bicep
internalSubscriptionFilter:
  enabled: true
  table: internal_subscription:info
`,
			setupFiles: func(tmpDir string) error {
				alertsDir := filepath.Join(tmpDir, "alerts")
				if err := os.Mkdir(alertsDir, 0755); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(alertsDir, "test.yaml"),
					[]byte("apiVersion: monitoring.coreos.com/v1\nkind: PrometheusRule\nmetadata:\n  name: test\nspec:\n  groups:\n  - name: test\n    rules:\n    - alert: TestAlert\n      expr: up == 0\n"), 0644); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(alertsDir, "test_test.yaml"),
					[]byte("rule_files:\n  - test.yaml\nevaluation_interval: 1m\ntests: []\n"), 0644)
			},
			expectError: false,
			validateFunc: func(t *testing.T, opts *Options) {
				assert.True(t, opts.internalSubFilter.Enabled)
				assert.Equal(t, "internal_subscription:info", opts.internalSubFilter.Table)
			},
		},
		{
			name: "config with internal subscription filter enabled but no table",
			configFile: `
prometheusRules:
  rulesFolders:
  - alerts
  outputBicep: generated.bicep
internalSubscriptionFilter:
  enabled: true
`,
			setupFiles: func(tmpDir string) error {
				alertsDir := filepath.Join(tmpDir, "alerts")
				if err := os.Mkdir(alertsDir, 0755); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(alertsDir, "test.yaml"),
					[]byte("apiVersion: monitoring.coreos.com/v1\nkind: PrometheusRule\nmetadata:\n  name: test\nspec:\n  groups:\n  - name: test\n    rules:\n    - alert: TestAlert\n      expr: up == 0\n"), 0644); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(alertsDir, "test_test.yaml"),
					[]byte("rule_files:\n  - test.yaml\nevaluation_interval: 1m\ntests: []\n"), 0644)
			},
			expectError: true,
			errorMsg:    "internalSubscriptionFilter is enabled but no table",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "config.yaml")

			if tt.configFile != "" {
				require.NoError(t, os.WriteFile(configPath, []byte(tt.configFile), 0644))
			}

			if tt.setupFiles != nil {
				require.NoError(t, tt.setupFiles(tmpDir))
			}

			opts := NewOptions()
			err := opts.Complete(configPath, "promtool")

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
			} else {
				assert.NoError(t, err)
				if tt.validateFunc != nil {
					tt.validateFunc(t, opts)
				}
			}
		})
	}
}

func TestOptionsRunTests(t *testing.T) {
	t.Run("no test files", func(t *testing.T) {
		opts := &Options{
			ruleFiles: []alertingRuleFile{
				{
					FileBaseName: "test.yaml",
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{Name: "test"},
							},
						},
					},
				},
			},
		}

		err := opts.RunTests()
		assert.NoError(t, err)
	})

	t.Run("with test files but no promtool", func(t *testing.T) {
		opts := &Options{
			promtoolPath: "definitely-not-a-real-promtool",
			ruleFiles: []alertingRuleFile{
				{
					FileBaseName:     "test.yaml",
					TestFileBaseName: "test_test.yaml",
					TestFileContent:  []byte("test content"),
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{Name: "test"},
							},
						},
					},
				},
			},
		}

		err := opts.RunTests()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "error running promtool")
	})
}

func TestOptionsGenerate(t *testing.T) {
	const unusedSeverityCeilingSuppression = "#disable-next-line no-unused-params\nparam severityCeiling int = 0"

	t.Run("rejects ambiguous output filename", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRulesRecordingRules.bicep")

		opts := &Options{
			outputBicep: outputFile,
		}

		err := opts.Generate()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "must contain exactly one of 'AlertingRules' or 'RecordingRules'")
	})

	t.Run("empty alerting output suppresses unused severity ceiling", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRules.bicep")

		opts := &Options{
			outputBicep: outputFile,
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)

		generated := string(content)
		assert.Contains(t, generated, unusedSeverityCeilingSuppression)
		assert.NotContains(t, generated, "Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01")
	})

	t.Run("basic generation", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "AlertingRules_output.bicep")

		opts := &Options{
			outputBicep: outputFile,
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name:     "test.rules",
									Interval: (*monitoringv1.Duration)(ptr.To("30s")),
									Rules: []monitoringv1.Rule{
										{
											Alert: "TestAlert",
											Expr:  intstr.FromString("up == 0"),
											For:   (*monitoringv1.Duration)(ptr.To("5m")),
											Labels: map[string]string{
												"severity":  "critical",
												"component": "test",
											},
											Annotations: map[string]string{
												"summary":     "Test alert",
												"description": "Test alert description",
												"runbook_url": testRunbookURL,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)

		generated := string(content)
		assert.Contains(t, generated, "#disable-next-line no-unused-params")
		assert.Contains(t, generated, "param azureMonitoring string")
		assert.Contains(t, generated, "param actionGroups array")
		assert.Contains(t, generated, "param severityCeiling int = 0")
		assert.NotContains(t, generated, unusedSeverityCeilingSuppression)
		assert.Contains(t, generated, "Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01")
		assert.Contains(t, generated, "alert: 'TestAlert'")
		assert.Contains(t, generated, "severity: severityCeiling > 0 ? max(2, severityCeiling) : 2")
	})

	t.Run("with included alerts", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRules.bicep")

		opts := &Options{
			outputBicep: outputFile,
			includedAlerts: map[string][]string{
				"test-group": {"AllowedAlert"},
			},
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "test-group",
									Rules: []monitoringv1.Rule{
										{
											Alert: "AllowedAlert",
											Expr:  intstr.FromString("up == 0"),
											Labels: map[string]string{
												"severity":  "critical",
												"component": "test",
											},
											Annotations: map[string]string{
												"summary":     "Allowed alert",
												"description": "Allowed alert description",
												"runbook_url": testRunbookURL,
											},
										},
										{
											// Excluded alerts are not generated, so their
											// missing annotations are not reported.
											Alert: "BlockedAlert",
											Expr:  intstr.FromString("down == 1"),
											Labels: map[string]string{
												"severity":  "warning",
												"component": "test",
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)

		generated := string(content)
		assert.Contains(t, generated, "alert: 'AllowedAlert'")
		assert.NotContains(t, generated, "alert: 'BlockedAlert'")
	})

	t.Run("alerts filtered from output suppress unused severity ceiling", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRules.bicep")

		opts := &Options{
			outputBicep: outputFile,
			includedAlerts: map[string][]string{
				"test-group": {"MissingAlert"},
			},
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "test-group",
									Rules: []monitoringv1.Rule{
										{
											Alert: "FilteredAlert",
											Expr:  intstr.FromString("up == 0"),
											Labels: map[string]string{
												"severity":  "critical",
												"component": "test",
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)

		generated := string(content)
		assert.Contains(t, generated, unusedSeverityCeilingSuppression)
		assert.NotContains(t, generated, "alert: 'FilteredAlert'")
		assert.NotContains(t, generated, "Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01")
	})

	t.Run("preserves per-alert correlationId override", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRules.bicep")

		opts := &Options{
			outputBicep: outputFile,
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "hcp-hostedcluster-monitor-rules",
									Rules: []monitoringv1.Rule{
										{
											Alert: "hostedcluster-KubeAPIServer-ErrorBudgetBurn",
											Expr:  intstr.FromString("up == 0"),
											Labels: map[string]string{
												"severity":  "info",
												"component": "test",
											},
											Annotations: map[string]string{
												"summary":       "High KubeAPIServer error budget burn for HostedCluster {{ $labels.name }}",
												"description":   "KubeAPIServer error budget burn is high",
												"runbook_url":   testRunbookURL,
												"correlationId": "hostedcluster-KubeAPIServer-ErrorBudgetBurn/{{ $labels.cluster }}/{{ $labels._id }}",
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)

		generated := string(content)
		assert.Contains(t, generated, "correlationId: 'hostedcluster-KubeAPIServer-ErrorBudgetBurn/{{ $labels.cluster }}/{{ $labels._id }}'")
		assert.NotContains(t, generated, "correlationId: 'hostedcluster-KubeAPIServer-ErrorBudgetBurn/{{ $labels.cluster }}'")
	})

	t.Run("enriches default correlationId using labelsToExtract", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRules.bicep")

		opts := &Options{
			outputBicep:     outputFile,
			labelsToExtract: []string{"cluster", "namespace", "pod", "container"},
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "test-group",
									Rules: []monitoringv1.Rule{
										{
											Alert: "EnrichedAlert",
											Expr:  intstr.FromString("up == 0"),
											Labels: map[string]string{
												"severity":  "warning",
												"component": "test",
											},
											Annotations: map[string]string{
												"summary":     "Pod {{ $labels.namespace }}/{{ $labels.pod }} is unhealthy",
												"description": "Pod {{ $labels.namespace }}/{{ $labels.pod }} on {{ $labels.cluster }} has issues",
												"runbook_url": testRunbookURL,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)
		generated := string(content)

		assert.Contains(t, generated, "correlationId: 'EnrichedAlert/{{ $labels.cluster }}/{{ $labels.namespace }}/{{ $labels.pod }}'")
		assert.NotContains(t, generated, "{{ $labels.cluster }}/{{ $labels.cluster }}")
		assert.Contains(t, generated, "title: 'Pod {{ $labels.namespace }}/{{ $labels.pod }} is unhealthy'")
		assert.Contains(t, generated, "'IcM.Title': '[EnrichedAlert] #$.labels.cluster#: #$.annotations.title#'")
	})

	t.Run("labelsToExtract orders labels but auto-extraction still captures unlisted ones", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRules.bicep")

		opts := &Options{
			outputBicep: outputFile,
			// Only "pod" is in labelsToExtract — "namespace" and "node" are not
			labelsToExtract: []string{"pod"},
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "test-group",
									Rules: []monitoringv1.Rule{
										{
											Alert: "OrderingAlert",
											Expr:  intstr.FromString("up == 0"),
											Labels: map[string]string{
												"severity":  "warning",
												"component": "test",
											},
											Annotations: map[string]string{
												"summary":     "Issue on {{ $labels.namespace }}/{{ $labels.pod }} node {{ $labels.node }}",
												"description": "Issue on {{ $labels.namespace }}/{{ $labels.pod }} node {{ $labels.node }}",
												"runbook_url": testRunbookURL,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)
		generated := string(content)

		// "pod" is in labelsToExtract so it comes first, then "namespace" and "node" follow in description order
		assert.Contains(t, generated, "correlationId: 'OrderingAlert/{{ $labels.cluster }}/{{ $labels.pod }}/{{ $labels.namespace }}/{{ $labels.node }}'")
	})

	t.Run("auto-extracts labels from description into correlationId when labelsToExtract is not configured", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRules.bicep")

		opts := &Options{
			outputBicep: outputFile,
			// labelsToExtract is intentionally NOT set
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "test-group",
									Rules: []monitoringv1.Rule{
										{
											Alert: "AutoExtractAlert",
											Expr:  intstr.FromString("up == 0"),
											Labels: map[string]string{
												"severity":  "warning",
												"component": "test",
											},
											Annotations: map[string]string{
												"summary":     "Pod {{ $labels.pod }} in {{ $labels.namespace }} on node {{ $labels.node }} is down",
												"description": "Pod {{ $labels.namespace }}/{{ $labels.pod }} on node {{ $labels.node }} has issues",
												"runbook_url": testRunbookURL,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)
		generated := string(content)

		// Should auto-extract all labels from description and include them in correlationId
		assert.Contains(t, generated, "correlationId: 'AutoExtractAlert/{{ $labels.cluster }}/{{ $labels.namespace }}/{{ $labels.pod }}/{{ $labels.node }}'")
		// Should not duplicate cluster if it appears in description
		assert.NotContains(t, generated, "{{ $labels.cluster }}/{{ $labels.cluster }}")
	})

	t.Run("labels referenced only in the description are not required in summary", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRules.bicep")

		opts := &Options{
			outputBicep: outputFile,
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "test-group",
									Rules: []monitoringv1.Rule{
										{
											Alert: "SafeTitleAlert",
											Expr:  intstr.FromString("up == 0"),
											Labels: map[string]string{
												"severity":  "warning",
												"component": "test",
											},
											Annotations: map[string]string{
												"summary":     "Operation stuck in {{ $labels.phase }}",
												"description": "Operation for {{ $labels.resource_id }} is stuck in {{ $labels.phase }}",
												"runbook_url": testRunbookURL,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)
		generated := string(content)

		assert.Contains(t, generated, "title: 'Operation stuck in {{ $labels.phase }}'")
		// Still part of the correlationId, so incidents stay distinct per resource.
		assert.Contains(t, generated, "{{ $labels.resource_id }}")
		assert.Contains(t, generated, "correlationId: 'SafeTitleAlert/{{ $labels.cluster }}/{{ $labels.resource_id }}/{{ $labels.phase }}'")
	})

	t.Run("deps excluded from output", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "AlertingRules_output.bicep")

		opts := &Options{
			outputBicep: outputFile,
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "alert-group",
									Rules: []monitoringv1.Rule{
										{
											Alert: "RealAlert",
											Expr:  intstr.FromString("up == 0"),
											Labels: map[string]string{
												"severity":  "critical",
												"component": "test",
											},
											Annotations: map[string]string{
												"summary":     "Real alert",
												"description": "Real alert description",
												"runbook_url": testRunbookURL,
											},
										},
									},
								},
							},
						},
					},
				},
				{
					FileBaseName:   "recording.yaml",
					testDependency: true,
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "recording-group",
									Rules: []monitoringv1.Rule{
										{
											// Test dependencies are not generated, so their
											// missing annotations are not reported.
											Alert: "DependencyAlert",
											Expr:  intstr.FromString("sum(up)"),
											Labels: map[string]string{
												"severity":  "warning",
												"component": "test",
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)
		generated := string(content)

		assert.Contains(t, generated, "alert: 'RealAlert'")
		assert.NotContains(t, generated, "DependencyAlert")
	})

	t.Run("with namespace filter", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRules.bicep")

		opts := &Options{
			outputBicep: outputFile,
			includedAlerts: map[string][]string{
				"test-group": {"QuotaAlert"},
			},
			namespaceFilters: map[string][]string{
				"test-group": {"aro-hcp", "clusters-service"},
			},
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "test-group",
									Rules: []monitoringv1.Rule{
										{
											Alert: "QuotaAlert",
											Expr:  intstr.FromString(`kube_resourcequota{job="kube-state-metrics", type="used"} > 0.9`),
											Labels: map[string]string{
												"severity":  "warning",
												"component": "test",
											},
											Annotations: map[string]string{
												"summary":     "Quota almost full",
												"description": "Quota almost full description",
												"runbook_url": testRunbookURL,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)
		generated := string(content)

		assert.Contains(t, generated, "alert: 'QuotaAlert'")
		assert.Contains(t, generated, `namespace=~"aro-hcp|clusters-service"`)
	})

	t.Run("namespace filter does not modify selectors with existing namespace matcher", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRules.bicep")

		opts := &Options{
			outputBicep: outputFile,
			includedAlerts: map[string][]string{
				"test-group": {"ScopedAlert"},
			},
			namespaceFilters: map[string][]string{
				"test-group": {"aro-hcp"},
			},
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "test-group",
									Rules: []monitoringv1.Rule{
										{
											Alert: "ScopedAlert",
											Expr:  intstr.FromString(`up{namespace="already-scoped"}`),
											Labels: map[string]string{
												"severity":  "warning",
												"component": "test",
											},
											Annotations: map[string]string{
												"summary":     "Already scoped alert",
												"description": "Already scoped alert description",
												"runbook_url": testRunbookURL,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)
		generated := string(content)

		assert.Contains(t, generated, `namespace="already-scoped"`)
		assert.NotContains(t, generated, `namespace=~"aro-hcp"`)
	})

	t.Run("exclude_internal_subscriptions label appends unless clause when filter enabled", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRules.bicep")

		opts := &Options{
			outputBicep: outputFile,
			internalSubFilter: InternalSubscriptionFilterConfig{
				Enabled: true,
				Table:   "internal_subscription:info",
			},
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "test.rules",
									Rules: []monitoringv1.Rule{
										{
											Alert: "FilteredAlert",
											Expr:  intstr.FromString(`max by (subscription_id, cluster) (some_metric{}) > 100`),
											Labels: map[string]string{
												"severity":                       "3",
												"component":                      "backend",
												"exclude_internal_subscriptions": "true",
											},
											Annotations: map[string]string{
												"summary":     "test {{ $labels.cluster }}",
												"description": "test description",
												"runbook_url": testRunbookURL,
											},
										},
										{
											Alert: "UnfilteredAlert",
											Expr:  intstr.FromString("up == 0"),
											Labels: map[string]string{
												"severity":  "3",
												"component": "test",
											},
											Annotations: map[string]string{
												"summary":     "test {{ $labels.cluster }}",
												"description": "test description",
												"runbook_url": testRunbookURL,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.NoError(t, err)

		content, err := os.ReadFile(outputFile)
		assert.NoError(t, err)
		generated := string(content)

		// FilteredAlert should have unless clause appended
		assert.Contains(t, generated, "unless on (subscription_id) internal_subscription:info")
		// exclude_internal_subscriptions label should be stripped from output
		assert.NotContains(t, generated, "exclude_internal_subscriptions")
		// UnfilteredAlert should exist but NOT have unless clause
		assert.Contains(t, generated, "alert: 'UnfilteredAlert'")
		// Split output by alert to verify per-alert scoping
		parts := strings.Split(generated, "alert: 'UnfilteredAlert'")
		assert.Len(t, parts, 2, "expected exactly one UnfilteredAlert in output")
		assert.NotContains(t, parts[1], "unless on", "UnfilteredAlert should not have the unless clause")
	})

	t.Run("exclude_internal_subscriptions label errors when filter not enabled", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "generatedAlertingRules.bicep")

		opts := &Options{
			outputBicep: outputFile,
			// Filter NOT enabled
			internalSubFilter: InternalSubscriptionFilterConfig{
				Enabled: false,
			},
			ruleFiles: []alertingRuleFile{
				{
					Rules: monitoringv1.PrometheusRule{
						Spec: monitoringv1.PrometheusRuleSpec{
							Groups: []monitoringv1.RuleGroup{
								{
									Name: "test.rules",
									Rules: []monitoringv1.Rule{
										{
											Alert: "MisconfiguredAlert",
											Expr:  intstr.FromString("up == 0"),
											Labels: map[string]string{
												"severity":                       "3",
												"component":                      "test",
												"exclude_internal_subscriptions": "true",
											},
											Annotations: map[string]string{
												"summary":     "test {{ $labels.cluster }}",
												"description": "test description",
												"runbook_url": testRunbookURL,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		err := opts.Generate()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "exclude_internal_subscriptions label but internalSubscriptionFilter is not enabled")
	})
}

func TestGenerateRequiredAlertFields(t *testing.T) {
	// newGroup returns a group whose only alert sets every required field.
	// Each case breaks the field it covers.
	newGroup := func() monitoringv1.RuleGroup {
		return monitoringv1.RuleGroup{
			Name: "test-group",
			Rules: []monitoringv1.Rule{
				{
					Alert: "TestAlert",
					Expr:  intstr.FromString("up == 0"),
					Labels: map[string]string{
						"severity":  "3",
						"component": "test",
					},
					Annotations: map[string]string{
						"summary":     "Test alert",
						"description": "Test alert description",
						"runbook_url": testRunbookURL,
					},
				},
			},
		}
	}
	setAnnotation := func(name, value string) func(*monitoringv1.RuleGroup) {
		return func(g *monitoringv1.RuleGroup) { g.Rules[0].Annotations[name] = value }
	}
	deleteAnnotation := func(name string) func(*monitoringv1.RuleGroup) {
		return func(g *monitoringv1.RuleGroup) { delete(g.Rules[0].Annotations, name) }
	}
	const alert = `alert "TestAlert" in group "test-group": `
	const nonAkaMSWarning = "does not match https://aka.ms/*"

	tests := []struct {
		name   string
		mutate func(*monitoringv1.RuleGroup)
		// wantErrs holds one substring per expected violation; empty means
		// that generation succeeds.
		wantErrs []string
		// wantWarning is a runbook_url that must be logged as a warning.
		wantWarning string
	}{
		{
			name:   "all required fields set",
			mutate: func(*monitoringv1.RuleGroup) {},
		},
		{
			name: "severity and component set at group level",
			mutate: func(g *monitoringv1.RuleGroup) {
				g.Labels = map[string]string{"severity": "3", "component": "test"}
				g.Rules[0].Labels = nil
			},
		},
		{
			name:     "missing severity",
			mutate:   func(g *monitoringv1.RuleGroup) { delete(g.Rules[0].Labels, "severity") },
			wantErrs: []string{alert + `missing required "severity" label`},
		},
		{
			name:     "empty severity",
			mutate:   func(g *monitoringv1.RuleGroup) { g.Rules[0].Labels["severity"] = "" },
			wantErrs: []string{alert + `missing required "severity" label`},
		},
		{
			name: "empty rule severity overrides group severity",
			mutate: func(g *monitoringv1.RuleGroup) {
				g.Labels = map[string]string{"severity": "3"}
				g.Rules[0].Labels["severity"] = ""
			},
			wantErrs: []string{alert + `missing required "severity" label`},
		},
		{
			name:     "invalid severity",
			mutate:   func(g *monitoringv1.RuleGroup) { g.Rules[0].Labels["severity"] = "urgent" },
			wantErrs: []string{alert + `invalid severity label "urgent" (use 2, 2.5, 3, or 4)`},
		},
		{
			name:     "reserved Sev 1 severity",
			mutate:   func(g *monitoringv1.RuleGroup) { g.Rules[0].Labels["severity"] = "1" },
			wantErrs: []string{alert + `invalid severity label "1": Sev 1 is reserved for declared major incidents`},
		},
		{
			name:     "missing component",
			mutate:   func(g *monitoringv1.RuleGroup) { delete(g.Rules[0].Labels, "component") },
			wantErrs: []string{alert + `missing required "component" label`},
		},
		{
			name:     "missing summary",
			mutate:   deleteAnnotation("summary"),
			wantErrs: []string{alert + `missing required "summary" annotation`},
		},
		{
			name:     "empty summary",
			mutate:   setAnnotation("summary", ""),
			wantErrs: []string{alert + `required "summary" annotation is empty`},
		},
		{
			name:     "whitespace-only summary",
			mutate:   setAnnotation("summary", " \n\t"),
			wantErrs: []string{alert + `required "summary" annotation is empty`},
		},
		{
			name:     "missing description",
			mutate:   deleteAnnotation("description"),
			wantErrs: []string{alert + `missing required "description" annotation`},
		},
		{
			name:     "empty description",
			mutate:   setAnnotation("description", ""),
			wantErrs: []string{alert + `required "description" annotation is empty`},
		},
		{
			name:     "whitespace-only description",
			mutate:   setAnnotation("description", "   "),
			wantErrs: []string{alert + `required "description" annotation is empty`},
		},
		{
			name:     "missing runbook_url",
			mutate:   deleteAnnotation("runbook_url"),
			wantErrs: []string{alert + `missing required "runbook_url" annotation`},
		},
		{
			name:     "empty runbook_url",
			mutate:   setAnnotation("runbook_url", ""),
			wantErrs: []string{alert + `required "runbook_url" annotation is empty`},
		},
		{
			name:     "whitespace-only runbook_url",
			mutate:   setAnnotation("runbook_url", "  "),
			wantErrs: []string{alert + `required "runbook_url" annotation is empty`},
		},
		{
			name:     "placeholder runbook_url TBD",
			mutate:   setAnnotation("runbook_url", "TBD"),
			wantErrs: []string{alert + `runbook_url annotation "TBD" is a placeholder, not a link`},
		},
		{
			name:     "placeholder runbook_url is case-insensitive",
			mutate:   setAnnotation("runbook_url", "tbd"),
			wantErrs: []string{alert + `runbook_url annotation "tbd" is a placeholder, not a link`},
		},
		{
			name:     "placeholder runbook_url ignores surrounding whitespace and trailing slashes",
			mutate:   setAnnotation("runbook_url", " TODO/ "),
			wantErrs: []string{alert + `runbook_url annotation "TODO/" is a placeholder, not a link`},
		},
		{
			name:     "placeholder runbook_url FIXME",
			mutate:   setAnnotation("runbook_url", "FIXME"),
			wantErrs: []string{alert + `runbook_url annotation "FIXME" is a placeholder, not a link`},
		},
		{
			name:     "placeholder runbook_url N/A",
			mutate:   setAnnotation("runbook_url", "N/A"),
			wantErrs: []string{alert + `runbook_url annotation "N/A" is a placeholder, not a link`},
		},
		{
			name:     "placeholder runbook_url none",
			mutate:   setAnnotation("runbook_url", "None"),
			wantErrs: []string{alert + `runbook_url annotation "None" is a placeholder, not a link`},
		},
		{
			name:     "placeholder runbook_url dash",
			mutate:   setAnnotation("runbook_url", "-"),
			wantErrs: []string{alert + `runbook_url annotation "-" is a placeholder, not a link`},
		},
		{
			name:        "runbook_url outside https://aka.ms/ is accepted with a warning",
			mutate:      setAnnotation("runbook_url", "https://runbooks.prometheus-operator.dev/runbooks/kubernetes/kubepodnotready"),
			wantWarning: "https://runbooks.prometheus-operator.dev/runbooks/kubernetes/kubepodnotready",
		},
		{
			name:        "schemeless aka.ms runbook_url is accepted with a warning",
			mutate:      setAnnotation("runbook_url", "aka.ms/arohcp-runbook-example"),
			wantWarning: "aka.ms/arohcp-runbook-example",
		},
		{
			name: "every violation of an alert is reported",
			mutate: func(g *monitoringv1.RuleGroup) {
				g.Rules[0].Labels = nil
				g.Rules[0].Annotations = map[string]string{"runbook_url": "TBD"}
			},
			wantErrs: []string{
				alert + `missing required "severity" label`,
				alert + `missing required "component" label`,
				alert + `missing required "summary" annotation`,
				alert + `missing required "description" annotation`,
				alert + `runbook_url annotation "TBD" is a placeholder, not a link`,
			},
		},
		{
			name: "invalid severity is reported with the other violations",
			mutate: func(g *monitoringv1.RuleGroup) {
				g.Rules[0].Labels = map[string]string{"severity": "urgent"}
				delete(g.Rules[0].Annotations, "summary")
			},
			wantErrs: []string{
				alert + `invalid severity label "urgent" (use 2, 2.5, 3, or 4)`,
				alert + `missing required "component" label`,
				alert + `missing required "summary" annotation`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLogs(t)
			group := newGroup()
			tt.mutate(&group)
			outputFile := filepath.Join(t.TempDir(), "generatedAlertingRules.bicep")
			opts := &Options{
				outputBicep: outputFile,
				ruleFiles: []alertingRuleFile{
					{
						Rules: monitoringv1.PrometheusRule{
							Spec: monitoringv1.PrometheusRuleSpec{
								Groups: []monitoringv1.RuleGroup{group},
							},
						},
					},
				},
			}

			err := opts.Generate()

			if len(tt.wantErrs) == 0 {
				require.NoError(t, err)
				content, err := os.ReadFile(outputFile)
				require.NoError(t, err)
				assert.Contains(t, string(content), "alert: 'TestAlert'")
			} else {
				// The count also proves that no other violation was reported.
				require.ErrorContains(t, err, fmt.Sprintf("%d alerting rule field violation(s)", len(tt.wantErrs)))
				for _, want := range tt.wantErrs {
					assert.ErrorContains(t, err, want)
				}
			}

			if tt.wantWarning != "" {
				assert.Contains(t, logs.String(), "level=warning")
				assert.Contains(t, logs.String(), tt.wantWarning)
				assert.Contains(t, logs.String(), nonAkaMSWarning)
			} else {
				assert.NotContains(t, logs.String(), nonAkaMSWarning)
			}
		})
	}
}

// captureLogs redirects the standard logrus logger to a buffer until the test
// ends.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs := &bytes.Buffer{}
	previousOutput := logrus.StandardLogger().Out
	logrus.SetOutput(logs)
	t.Cleanup(func() { logrus.SetOutput(previousOutput) })
	return logs
}

func TestGenerateReportsAllAlertFieldViolations(t *testing.T) {
	logs := captureLogs(t)
	newAlert := func(name string, annotations map[string]string) monitoringv1.Rule {
		return monitoringv1.Rule{
			Alert:       name,
			Expr:        intstr.FromString("up == 0"),
			Labels:      map[string]string{"severity": "3"},
			Annotations: annotations,
		}
	}
	serviceAFile := filepath.Join("service-a", "alerts", "service-a-prometheusRule.yaml")
	serviceBFile := filepath.Join("service-b", "alerts", "service-b-prometheusRule.yaml")

	opts := &Options{
		outputBicep: filepath.Join(t.TempDir(), "generatedAlertingRules.bicep"),
		ruleFiles: []alertingRuleFile{
			{
				FolderName:   filepath.Dir(serviceAFile),
				FileBaseName: filepath.Base(serviceAFile),
				Rules: monitoringv1.PrometheusRule{
					Spec: monitoringv1.PrometheusRuleSpec{
						Groups: []monitoringv1.RuleGroup{
							{
								Name:   "service-a",
								Labels: map[string]string{"component": "service-a"},
								Rules: []monitoringv1.Rule{
									newAlert("ValidAlert", map[string]string{
										"summary":     "Valid alert",
										"description": "Valid alert description",
										"runbook_url": testRunbookURL,
									}),
									newAlert("NoRunbookAlert", map[string]string{
										"summary":     "No runbook alert",
										"description": "No runbook alert description",
									}),
									newAlert("UpstreamRunbookAlert", map[string]string{
										"summary":     "Upstream runbook alert",
										"description": "Upstream runbook alert description",
										"runbook_url": "https://runbooks.prometheus-operator.dev/runbooks/kubernetes/kubepodnotready",
									}),
								},
							},
						},
					},
				},
			},
			{
				// Untested rule files keep their whole path in FileBaseName.
				FileBaseName: serviceBFile,
				Rules: monitoringv1.PrometheusRule{
					Spec: monitoringv1.PrometheusRuleSpec{
						Groups: []monitoringv1.RuleGroup{
							{
								Name: "service-b",
								Rules: []monitoringv1.Rule{
									newAlert("PlaceholderAlert", map[string]string{
										"summary":     "Placeholder alert",
										"description": "Placeholder alert description",
										"runbook_url": "TBD",
									}),
									{
										// An invalid severity is collected like the other
										// violations, so it does not hide the ones above.
										Alert:  "InvalidSeverityAlert",
										Expr:   intstr.FromString("up == 0"),
										Labels: map[string]string{"severity": "urgent", "component": "service-b"},
										Annotations: map[string]string{
											"summary":     "Invalid severity alert",
											"description": "Invalid severity alert description",
											"runbook_url": testRunbookURL,
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	err := opts.Generate()

	assert.EqualError(t, err, "4 alerting rule field violation(s) (see docs/alerts.md):\n"+
		serviceAFile+`: alert "NoRunbookAlert" in group "service-a": missing required "runbook_url" annotation`+"\n"+
		serviceBFile+`: alert "PlaceholderAlert" in group "service-b": missing required "component" label (set at group or rule level)`+"\n"+
		serviceBFile+`: alert "PlaceholderAlert" in group "service-b": runbook_url annotation "TBD" is a placeholder, not a link`+"\n"+
		serviceBFile+`: alert "InvalidSeverityAlert" in group "service-b": invalid severity label "urgent" (use 2, 2.5, 3, or 4)`)
	// A valid alert whose runbook_url is not an https://aka.ms/ link is not a
	// violation, but its warning locates the rule.
	assert.Contains(t, logs.String(), "level=warning")
	assert.Contains(t, logs.String(), "alert=UpstreamRunbookAlert file="+serviceAFile+" group=service-a")
}

func TestWriteGroups(t *testing.T) {
	group := armprometheusrulegroups.PrometheusRuleGroupResource{
		Name: ptr.To("test-group"),
		Properties: &armprometheusrulegroups.PrometheusRuleGroupProperties{
			Interval: ptr.To("PT30S"),
			Enabled:  ptr.To(true),
			Rules: []*armprometheusrulegroups.PrometheusRule{
				{
					Alert:   ptr.To("TestAlert"),
					Enabled: ptr.To(true),
					Labels: map[string]*string{
						"severity": ptr.To("critical"),
					},
					Annotations: map[string]*string{
						"summary":     ptr.To("Test summary"),
						"description": ptr.To("Multi\nline\ndescription"),
					},
					Expression: ptr.To("up == 0"),
					For:        ptr.To("PT5M"),
					Severity:   ptr.To(int32(2)),
				},
			},
		},
	}

	var buf bytes.Buffer
	err := writeAlertGroups(group, &buf)
	assert.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "resource testGroup 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01'")
	assert.Contains(t, output, "name: 'test-group'")
	assert.Contains(t, output, "alert: 'TestAlert'")
	assert.Contains(t, output, "severity: 'critical'")
	assert.Contains(t, output, "'''Multi\nline\ndescription'''")
}

func TestBicepName(t *testing.T) {
	tests := []struct {
		input    *string
		expected string
	}{
		{ptr.To("test-group"), "testGroup"},
		{ptr.To("test.group"), "testGroup"},
		{ptr.To("test_group"), "testGroup"},
		{ptr.To("test-group-name"), "testGroupName"},
		{ptr.To("simple"), "simple"},
		{nil, "FIXME-NAME-NIL"},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("input_%v", tt.input), func(t *testing.T) {
			result := bicepName(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestParseToAzureDurationString(t *testing.T) {
	tests := []struct {
		input    *monitoringv1.Duration
		expected *string
	}{
		{nil, nil},
		{(*monitoringv1.Duration)(ptr.To("30s")), ptr.To("PT1M")}, // too short, gets default
		{(*monitoringv1.Duration)(ptr.To("5m")), ptr.To("PT5M")},
		{(*monitoringv1.Duration)(ptr.To("1h")), ptr.To("PT1H")},
		{(*monitoringv1.Duration)(ptr.To("1h30m")), ptr.To("PT1H30M")},
		// model.Duration.String() shortens exact-multiple-of-a-day/week values
		// to "d"/"w" (e.g. "2d", "2w"). Neither "D" after "T" nor "W" at all
		// is valid ISO 8601, so these must come out as hours, not day/week
		// shorthand - regression coverage for that bug.
		{(*monitoringv1.Duration)(ptr.To("48h")), ptr.To("PT48H")},
		{(*monitoringv1.Duration)(ptr.To("336h")), ptr.To("PT336H")},
		{(*monitoringv1.Duration)(ptr.To("24h")), ptr.To("PT24H")},
		{(*monitoringv1.Duration)(ptr.To("168h")), ptr.To("PT168H")},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("input_%v", tt.input), func(t *testing.T) {
			result := parseToAzureDurationString(tt.input)
			if tt.expected == nil {
				assert.Nil(t, result)
			} else {
				assert.Equal(t, *tt.expected, *result)
			}
		})
	}
}

func TestSeverityFor(t *testing.T) {
	tests := []struct {
		labels    map[string]*string
		expected  *int32
		expectErr bool
	}{
		// Canonical Azure CEN vocabulary: the severity label is the IcM Sev number.
		{map[string]*string{"severity": ptr.To("2")}, ptr.To(int32(2)), false},
		{map[string]*string{"severity": ptr.To("2.5")}, ptr.To(int32(25)), false},
		{map[string]*string{"severity": ptr.To("25")}, ptr.To(int32(25)), false},
		{map[string]*string{"severity": ptr.To("3")}, ptr.To(int32(3)), false},
		{map[string]*string{"severity": ptr.To("4")}, ptr.To(int32(4)), false},
		// Deprecated vocabulary, still accepted.
		{map[string]*string{"severity": ptr.To("critical")}, ptr.To(int32(2)), false},
		{map[string]*string{"severity": ptr.To("warning")}, ptr.To(int32(3)), false},
		{map[string]*string{"severity": ptr.To("info")}, ptr.To(int32(4)), false},
		// "1" (Sev 1) is rejected: Azure CEN reserves Sev 1 for declared incidents.
		{map[string]*string{"severity": ptr.To("1")}, nil, true},
		// Unknown values fail fast instead of silently defaulting to Sev 4.
		{map[string]*string{"severity": ptr.To("unknown")}, nil, true},
		// No severity label: nil, no error. severityFor only validates values;
		// requireSeverity rejects a missing or empty label before calling it
		// (see TestGenerateRequiredAlertFields).
		{map[string]*string{}, nil, false},
		{map[string]*string{"other": ptr.To("value")}, nil, false},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("labels_%v", tt.labels), func(t *testing.T) {
			result, err := severityFor(tt.labels)
			if tt.expectErr {
				require.Error(t, err)
				assert.Nil(t, result)
				return
			}
			require.NoError(t, err)
			if tt.expected == nil {
				assert.Nil(t, result)
			} else {
				require.NotNil(t, result)
				assert.Equal(t, *tt.expected, *result)
			}
		})
	}
}
