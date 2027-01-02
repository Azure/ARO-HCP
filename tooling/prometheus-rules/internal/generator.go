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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"time"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/prometheus/common/model"
	"github.com/sirupsen/logrus"

	"k8s.io/utils/ptr"
	"k8s.io/utils/set"

	"sigs.k8s.io/yaml"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"
)

var defaultEvaluationInterval = "1m"

func labelTemplateToken(label string) string {
	return "{{ $labels." + label + " }}"
}

type alertingRuleFile struct {
	DefaultEvaluationInterval string
	FolderName                string
	FileBaseName              string
	TestFileBaseName          string
	Rules                     monitoringv1.PrometheusRule
	TestFileContent           []byte
	testDependency            bool
}

type GroupAlerts struct {
	GroupName  string   `json:"groupName"`
	Alerts     []string `json:"alerts"`
	Namespaces []string `json:"namespaces,omitempty"`
}

type Options struct {
	promtoolPath            string
	outputBicep             string
	includedAlerts          map[string][]string
	namespaceFilters        map[string][]string
	internalSubFilter       InternalSubscriptionFilterConfig
	labelsToExtract         []string
	ruleFiles               []alertingRuleFile
	outputReplacements      []Replacements
	regexOutputReplacements []RegexReplacements
	groupNamePrefix         string
	// preserveAggregationLabels are labels that must survive every aggregation
	// in a rule's PromQL. Each aggregation is rewritten so these labels are
	// present on the output vector (see preserveLabelInAggregations).
	preserveAggregationLabels []string
}

// WithPreserveAggregationLabels configures the labels that must be preserved
// through every aggregation when generating rules.
func (o *Options) WithPreserveAggregationLabels(labels []string) *Options {
	o.preserveAggregationLabels = append([]string{}, labels...)
	return o
}

// applyLabelPreservation rewrites the expression so that every configured
// aggregation label survives to the output vector.
func (o *Options) applyLabelPreservation(expr string) (string, error) {
	result := expr
	for _, label := range o.preserveAggregationLabels {
		rewritten, err := preserveLabelInAggregations(result, label)
		if err != nil {
			return "", err
		}
		result = rewritten
	}
	return result, nil
}

type PrometheusRulesConfig struct {
	RulesFolders              []string       `json:"rulesFolders"`
	UntestedRules             []string       `json:"untestedRules,omitempty"`
	TestDependencies          []string       `json:"testDependencies,omitempty"`
	OutputBicep               string         `json:"outputBicep"`
	IncludedAlertsByGroup     []GroupAlerts  `json:"includedAlertsByGroup,omitempty"` // Optional: Only alerts listed here are included; if empty, all alerts are included
	LabelsToExtract           []string       `json:"labelsToExtract,omitempty"`
	OutputReplacements        []Replacements `json:"outputReplacements,omitempty"`
	RegexOutputReplacements   []Replacements `json:"regexOutputReplacements,omitempty"`
	DefaultEvaluationInterval string         `json:"defaultEvaluationInterval,omitempty"`
	GroupNamePrefix           string         `json:"groupNamePrefix,omitempty"`
}

// InternalSubscriptionFilterConfig configures post-expression filtering of
// internal (e2e/dev/test) subscriptions. When enabled, alerts that carry the
// label exclude_internal_subscriptions: "true" have their PromQL expression
// wrapped with an `unless on(subscription_id) <Table>` clause. The recording
// rule referenced by Table must exist in the Azure Monitor Workspace; if it
// does not, the unless is a no-op (empty set excludes nothing).
type InternalSubscriptionFilterConfig struct {
	Enabled bool   `json:"enabled,omitempty"`
	Table   string `json:"table,omitempty"`
}

type CliConfig struct {
	PrometheusRules            PrometheusRulesConfig            `json:"prometheusRules"`
	InternalSubscriptionFilter InternalSubscriptionFilterConfig `json:"internalSubscriptionFilter,omitempty"`
}

func NewOptions() *Options {
	o := &Options{}
	return o
}

func readRulesFile(filename string) (*monitoringv1.PrometheusRule, error) {
	rawRules, err := os.ReadFile(filename)
	if err != nil {
		return nil, fmt.Errorf("failed to read input rules: %v", err)
	}
	var rules monitoringv1.PrometheusRule
	if err := yaml.Unmarshal(rawRules, &rules); err != nil {
		return nil, fmt.Errorf("failed to parse input rules: %v", err)
	}

	if rules.Spec.Groups == nil {
		return nil, fmt.Errorf("no groups found in rules file %s", filename)
	}

	return &rules, nil
}

func (o *Options) Complete(configFilePath string, promtoolPath string) error {
	if promtoolPath == "" {
		return fmt.Errorf("promtoolPath cannot be an empty string")
	}
	o.promtoolPath = promtoolPath

	o.ruleFiles = make([]alertingRuleFile, 0)

	cfgRaw, err := os.ReadFile(configFilePath)
	if err != nil {
		return fmt.Errorf("error reading configuration file %v", err)
	}

	baseDirectory := path.Dir(configFilePath)

	config := &CliConfig{}
	err = yaml.Unmarshal(cfgRaw, config)
	if err != nil {
		return fmt.Errorf("error unmarshaling configFile %s file %v", configFilePath, err)
	}

	o.outputReplacements = config.PrometheusRules.OutputReplacements
	for _, replacement := range o.outputReplacements {
		if replacement.From == "" || replacement.To == "" {
			return fmt.Errorf("expression replacement must have both from and to fields (from=%q, to=%q)", replacement.From, replacement.To)
		}
	}

	o.regexOutputReplacements = make([]RegexReplacements, len(config.PrometheusRules.RegexOutputReplacements))
	for i, regexReplacement := range config.PrometheusRules.RegexOutputReplacements {
		if regexReplacement.From == "" || regexReplacement.To == "" {
			return fmt.Errorf("regex expression replacement must have both from and to fields (from=%q, to=%q)", regexReplacement.From, regexReplacement.To)
		}
		compiledRegex, err := regexp.Compile(regexReplacement.From)
		if err != nil {
			return fmt.Errorf("invalid regex in regexOutputReplacements: %w", err)
		}
		o.regexOutputReplacements[i] = RegexReplacements{
			From: compiledRegex,
			To:   regexReplacement.To,
		}
	}

	o.outputBicep = path.Join(baseDirectory, config.PrometheusRules.OutputBicep)
	o.groupNamePrefix = config.PrometheusRules.GroupNamePrefix
	o.labelsToExtract = append([]string{}, config.PrometheusRules.LabelsToExtract...)

	o.internalSubFilter = config.InternalSubscriptionFilter
	if o.internalSubFilter.Enabled && o.internalSubFilter.Table == "" {
		return fmt.Errorf("internalSubscriptionFilter is enabled but no table (recording rule metric) is configured")
	}

	// Convert includedAlertsByGroup to a map
	o.includedAlerts = make(map[string][]string)
	o.namespaceFilters = make(map[string][]string)
	for _, ga := range config.PrometheusRules.IncludedAlertsByGroup {
		o.includedAlerts[ga.GroupName] = ga.Alerts
		if len(ga.Namespaces) > 0 {
			o.namespaceFilters[ga.GroupName] = ga.Namespaces
		}
	}

	for _, untestedRules := range config.PrometheusRules.UntestedRules {
		filePath := path.Join(baseDirectory, untestedRules)
		rules, err := readRulesFile(filePath)
		if err != nil {
			return fmt.Errorf("error reading rules file %v", err)
		}
		o.ruleFiles = append(o.ruleFiles, alertingRuleFile{
			FileBaseName: filePath,
			Rules:        *rules,
		})
	}

	for _, dep := range config.PrometheusRules.TestDependencies {
		depPath := path.Join(baseDirectory, dep)
		depRaw, err := os.ReadFile(depPath)
		if err != nil {
			return fmt.Errorf("error reading test dependency config %s: %w", depPath, err)
		}
		depConfig := &CliConfig{}
		if err := yaml.Unmarshal(depRaw, depConfig); err != nil {
			return fmt.Errorf("error unmarshaling test dependency config %s: %w", depPath, err)
		}
		depBase := path.Dir(depPath)
		for _, rulesDir := range depConfig.PrometheusRules.RulesFolders {
			err := filepath.WalkDir(path.Join(depBase, rulesDir), func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !d.Type().IsRegular() || strings.Contains(filepath.Base(p), "_test") {
					return nil
				}
				rules, err := readRulesFile(p)
				if err != nil {
					return fmt.Errorf("error reading test dependency %s: %w", p, err)
				}
				o.ruleFiles = append(o.ruleFiles, alertingRuleFile{
					FileBaseName:   filepath.Base(p),
					Rules:          *rules,
					testDependency: true,
				})
				return nil
			})
			if err != nil {
				return fmt.Errorf("error loading test dependency rules from %s: %w", dep, err)
			}
		}
	}

	for _, rulesDir := range config.PrometheusRules.RulesFolders {
		err = filepath.WalkDir(path.Join(baseDirectory, rulesDir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return fmt.Errorf("error reading rules directory %s, %v", path, err)
			}

			if d.Type().IsRegular() {
				if strings.Contains(path, "_test") {
					return nil
				}

				folderName := filepath.Dir(path)
				fileBaseName := filepath.Base(path)

				rules, err := readRulesFile(path)
				if err != nil {
					return fmt.Errorf("error reading rules file %v", err)
				}

				fileNameParts := strings.Split(fileBaseName, ".")
				if len(fileNameParts) != 2 {
					return fmt.Errorf("missing filename extension or using '.' in filename")
				}

				testFile := filepath.Join(folderName, fmt.Sprintf("%s_test.%s", fileNameParts[0], fileNameParts[1]))
				_, err = os.Stat(testFile)
				if err != nil {
					return fmt.Errorf("missing testfile %s for rule file %s", testFile, path)
				}
				testFileContent, err := os.ReadFile(testFile)
				if err != nil {
					return fmt.Errorf("error reading testfile %s: %v", testFile, err)
				}
				o.ruleFiles = append(o.ruleFiles, alertingRuleFile{
					DefaultEvaluationInterval: config.PrometheusRules.DefaultEvaluationInterval,
					FolderName:                folderName,
					FileBaseName:              fileBaseName,
					TestFileBaseName:          filepath.Base(testFile),
					TestFileContent:           testFileContent,
					Rules:                     *rules,
				})
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("error reading rules dir %s: %w", rulesDir, err)
		}
	}

	return nil
}

func (o *Options) RunTests() error {
	dir, err := os.MkdirTemp("/tmp", "prom-rule-test")
	if err != nil {
		return fmt.Errorf("error creating tempdir %v", err)
	}
	defer func() {
		os.RemoveAll(dir)
	}()

	logrus.Debugf("Created tempdir %s", dir)

	// Write all rule files to the temp dir so that cross-file references
	// in test rule_files lists are resolvable by promtool.
	written := map[string][]byte{}
	for _, irf := range o.ruleFiles {
		if irf.FileBaseName == "" {
			continue
		}
		ruleGroups, err := yaml.Marshal(irf.Rules.Spec)
		if err != nil {
			return fmt.Errorf("error Marshalling rule groups %v", err)
		}
		base := filepath.Base(irf.FileBaseName)
		if prev, exists := written[base]; exists {
			if !bytes.Equal(prev, ruleGroups) {
				return fmt.Errorf("basename conflict: multiple rule files named %q have different content", base)
			}
			continue
		}
		written[base] = ruleGroups
		tmpFile := filepath.Join(dir, base)
		if err = os.WriteFile(tmpFile, ruleGroups, 0644); err != nil {
			return fmt.Errorf("error writing rule groups file %v", err)
		}
	}

	// Run tests for files that have a test file.
	for _, irf := range o.ruleFiles {
		if irf.TestFileBaseName == "" {
			continue
		}

		fileNameParts := strings.Split(irf.FileBaseName, ".")
		if len(fileNameParts) != 2 {
			return fmt.Errorf("missing filename extension or using '.' in filename")
		}

		testFile := filepath.Join(dir, irf.TestFileBaseName)
		if err = os.WriteFile(testFile, irf.TestFileContent, 0644); err != nil {
			return fmt.Errorf("error writing rule groups test file %v", err)
		}
		logrus.Debugf("running test %s", irf.TestFileBaseName)
		cmd := exec.Command(o.promtoolPath, "test", "rules", testFile)
		output, err := cmd.CombinedOutput()
		if err != nil {
			logrus.Error(string(output))
			return fmt.Errorf("error running promtool %v", err)
		}
	}

	return nil
}

var whitespaceMatcher = regexp.MustCompile(`\s*\n\s*`)
var labelReferenceMatcher = regexp.MustCompile(`\$labels\.([^\s}]+)`)

func (o *Options) labelsFromTextInConfiguredOrder(text string) []string {
	if text == "" {
		return nil
	}

	// Extract all label references from the text. This ensures that the correlationId
	// includes all dimensions mentioned in the description, providing sufficiently
	// specific IDs so alerts don't get incorrectly aggregated under one IcM incident.
	seen := set.New[string]()
	var orderedLabels []string

	// When labelsToExtract is configured, emit those labels first (in the configured
	// order) — but only the ones actually referenced in the text.
	for _, label := range o.labelsToExtract {
		if !strings.Contains(text, labelTemplateToken(label)) {
			continue
		}
		if seen.Has(label) {
			continue
		}
		seen.Insert(label)
		orderedLabels = append(orderedLabels, label)
	}

	// Then append any remaining labels found in the text that weren't already covered.
	for _, match := range labelReferenceMatcher.FindAllStringSubmatch(text, -1) {
		label := match[1]
		if seen.Has(label) {
			continue
		}
		seen.Insert(label)
		orderedLabels = append(orderedLabels, label)
	}

	return orderedLabels
}

func (o *Options) Generate() error {
	output, err := os.Create(o.outputBicep)
	if err != nil {
		logrus.WithError(err).Fatal("failed to create output file")
	}
	defer func() {
		if err := output.Close(); err != nil {
			logrus.WithError(err).Error("failed to close output file")
		}
	}()

	// Determine if we're generating recording rules or alerting rules based on filename
	isRecordingRulesFile := strings.Contains(o.outputBicep, "RecordingRules")
	isAlertingRulesFile := strings.Contains(o.outputBicep, "AlertingRules")

	// Validate that the filename identifies exactly one rule type.
	if isRecordingRulesFile == isAlertingRulesFile {
		return fmt.Errorf("output filename must contain exactly one of 'AlertingRules' or 'RecordingRules' to determine the rule type. Got: %s", o.outputBicep)
	}

	generatedRules := &bytes.Buffer{}
	replacementWriter := NewReplacementWriter(generatedRules, o.outputReplacements, o.regexOutputReplacements)
	hasGeneratedRules := false
	// Required-field violations are collected rather than returned one at a
	// time, so that a single run reports every alerting rule that needs fixing.
	var fieldErrs []error
	for _, irf := range o.ruleFiles {
		if irf.testDependency {
			continue
		}
		// ruleFile locates the rule source in error messages. It is empty for
		// rule files that were not read from disk.
		ruleFile := filepath.Join(irf.FolderName, irf.FileBaseName)
		for _, group := range irf.Rules.Spec.Groups {
			// Skip this group if not in includedAlerts
			if len(o.includedAlerts) > 0 {
				if _, exists := o.includedAlerts[group.Name]; !exists {
					continue
				}
			}

			logger := logrus.WithFields(logrus.Fields{
				"group": group.Name,
			})
			if group.QueryOffset != nil {
				logger.Warn("query offset is not supported in Microsoft.AlertsManagement/prometheusRuleGroups")
			}
			if group.Limit != nil {
				logger.Warn("alert limit is not supported in Microsoft.AlertsManagement/prometheusRuleGroups")
			}
			if group.Interval == nil {
				if irf.DefaultEvaluationInterval == "" {
					group.Interval = monitoringv1.DurationPointer(defaultEvaluationInterval)
				} else {
					group.Interval = monitoringv1.DurationPointer(irf.DefaultEvaluationInterval)
				}
			}
			armGroup := armprometheusrulegroups.PrometheusRuleGroupResource{
				Name: ptr.To(o.groupNamePrefix + group.Name),
				Properties: &armprometheusrulegroups.PrometheusRuleGroupProperties{
					Interval: parseToAzureDurationString(group.Interval),
					Enabled:  ptr.To(true),
				},
			}

			for _, rule := range group.Rules {
				// If includedAlerts is set for this group, ONLY include those alerts
				if len(o.includedAlerts) > 0 {
					if includedAlerts, exists := o.includedAlerts[group.Name]; exists {
						shouldInclude := false
						for _, includedAlert := range includedAlerts {
							if rule.Alert == includedAlert {
								shouldInclude = true
								break
							}
						}
						if !shouldInclude {
							continue
						}
					}
				}

				labels := map[string]*string{}
				for k, v := range group.Labels {
					labels[k] = ptr.To(strings.ReplaceAll(v, "'", "\\'"))
				}
				for k, v := range rule.Labels {
					labels[k] = ptr.To(strings.ReplaceAll(v, "'", "\\'"))
				}

				// Check if this alert opts in to internal subscription filtering.
				// The label is a build-time directive consumed by the generator;
				// strip it so it does not appear in the deployed Azure Monitor rule.
				//
				// CONTRACT: alerts using this label MUST retain subscription_id in
				// their output vector (via by(..., subscription_id, ...) or no
				// aggregation). If a future alert aggregates subscription_id away,
				// the unless clause silently becomes a no-op instead of filtering.
				excludeInternalSubs := false
				if val, exists := labels["exclude_internal_subscriptions"]; exists {
					delete(labels, "exclude_internal_subscriptions")
					switch ptr.Deref(val, "") {
					case "true":
						excludeInternalSubs = true
					default:
						return fmt.Errorf("alert %q has exclude_internal_subscriptions=%q; only \"true\" is valid", rule.Alert, ptr.Deref(val, ""))
					}
				}

				annotations := map[string]*string{}
				for k, v := range rule.Annotations {
					annotations[k] = ptr.To(strings.ReplaceAll(v, "'", "\\'"))
				}

				descriptionText := ""
				// Some part of the Azure Monitor stack consumes the `description` annotation, removing it from the
				// alert context. We want to use this value in our IcM connector, so we need to have it in the alert
				// context - simply duplicating it in the annotations and referring to our new copy is enough to side-
				// step the post-processing.
				if description, exists := annotations["description"]; exists {
					descriptionText = ptr.Deref(description, "")
					annotations["info"] = description
				}

				extractedLabels := o.labelsFromTextInConfiguredOrder(descriptionText)

				// If the summary annotation is present, use it as the title.
				// Otherwise, use the alert name as the title.
				// The title is only a human-readable label: Azure Monitor adds every
				// label and annotation to the IcM body, and the correlationId (not the
				// title) is what groups firings into incidents.
				if summary, exists := annotations["summary"]; exists {
					title := ptr.Deref(summary, "")
					annotations["title"] = ptr.To(title)
				} else {
					annotations["title"] = ptr.To(rule.Alert)
				}

				// Default correlationId groups all firings of an alert on the same cluster into one
				// IcM incident. Individual alerts can override this by setting a `correlationId`
				// annotation in their source rule — useful when finer-grained grouping is wanted
				// (e.g. one incident per hosted cluster, not per management cluster).
				if _, hasOverride := annotations["correlationId"]; !hasOverride {
					correlationID := rule.Alert + "/{{ $labels.cluster }}"
					for _, label := range extractedLabels {
						if strings.Contains(correlationID, labelTemplateToken(label)) {
							continue
						}
						correlationID += "/" + labelTemplateToken(label)
					}
					annotations["correlationId"] = ptr.To(correlationID)
				}

				// Filter rules based on the output file type
				if rule.Alert != "" && isAlertingRulesFile {
					exprStr := strings.TrimSpace(
						whitespaceMatcher.ReplaceAllString(rule.Expr.String(), " "),
					)
					if namespaces, ok := o.namespaceFilters[group.Name]; ok && len(namespaces) > 0 {
						filtered, err := injectNamespaceFilter(exprStr, namespaces)
						if err != nil {
							return fmt.Errorf("failed to inject namespace filter for alert %s in group %s: %w", rule.Alert, group.Name, err)
						}
						exprStr = filtered
					} else {
						normalized, err := normalizeExpr(exprStr)
						if err != nil {
							return fmt.Errorf("failed to normalize expression for alert %s in group %s: %w", rule.Alert, group.Name, err)
						}
						exprStr = normalized
					}
					preserved, err := o.applyLabelPreservation(exprStr)
					if err != nil {
						return fmt.Errorf("failed to preserve aggregation labels for alert %s in group %s: %w", rule.Alert, group.Name, err)
					}
					exprStr = preserved
					if excludeInternalSubs && o.internalSubFilter.Enabled {
						exprStr = fmt.Sprintf("(%s) unless on(subscription_id) %s", exprStr, o.internalSubFilter.Table)
						normalized, parseErr := normalizeExpr(exprStr)
						if parseErr != nil {
							return fmt.Errorf("alert %q: internal subscription filter produced invalid PromQL: %w", rule.Alert, parseErr)
						}
						exprStr = normalized
					} else if excludeInternalSubs && !o.internalSubFilter.Enabled {
						return fmt.Errorf("alert %q has exclude_internal_subscriptions label but internalSubscriptionFilter is not enabled in the config", rule.Alert)
					}
					severity, errs := checkAlertFields(labels, annotations, rule.Alert, group.Name)
					if len(errs) > 0 {
						for _, err := range errs {
							if ruleFile != "" {
								err = fmt.Errorf("%s: %w", ruleFile, err)
							}
							fieldErrs = append(fieldErrs, err)
						}
						continue
					}
					if runbookURL := strings.TrimSpace(ptr.Deref(annotations["runbook_url"], "")); !runbookURLConvention.MatchString(runbookURL) {
						logger.WithFields(logrus.Fields{"alert": rule.Alert, "file": ruleFile}).Warnf("runbook_url %q does not match https://aka.ms/*", runbookURL)
					}
					armGroup.Properties.Rules = append(armGroup.Properties.Rules, &armprometheusrulegroups.PrometheusRule{
						Alert:       ptr.To(rule.Alert),
						Enabled:     ptr.To(true),
						Labels:      labels,
						Annotations: annotations,
						For:         parseToAzureDurationString(rule.For),
						Expression:  ptr.To(exprStr),
						Severity:    severity,
					})
				} else if rule.Record != "" && isRecordingRulesFile {
					exprStr := strings.TrimSpace(
						whitespaceMatcher.ReplaceAllString(rule.Expr.String(), " "),
					)
					if namespaces, ok := o.namespaceFilters[group.Name]; ok && len(namespaces) > 0 {
						filtered, err := injectNamespaceFilter(exprStr, namespaces)
						if err != nil {
							return fmt.Errorf("failed to inject namespace filter for record %s in group %s: %w", rule.Record, group.Name, err)
						}
						exprStr = filtered
					} else {
						normalized, err := normalizeExpr(exprStr)
						if err != nil {
							return fmt.Errorf("failed to normalize expression for record %s in group %s: %w", rule.Record, group.Name, err)
						}
						exprStr = normalized
					}
					preserved, err := o.applyLabelPreservation(exprStr)
					if err != nil {
						return fmt.Errorf("failed to preserve aggregation labels for record %s in group %s: %w", rule.Record, group.Name, err)
					}
					exprStr = preserved
					armGroup.Properties.Rules = append(armGroup.Properties.Rules, &armprometheusrulegroups.PrometheusRule{
						Record:     ptr.To(rule.Record),
						Enabled:    ptr.To(true),
						Labels:     labels,
						Expression: ptr.To(exprStr),
					})
				}
			}

			if len(armGroup.Properties.Rules) > 0 {
				// Use the file type to determine which function to call
				// Groups are guaranteed to contain only one type of rule

				if isRecordingRulesFile {
					if err := writeRecordingGroups(armGroup, replacementWriter); err != nil {
						return err
					}
				} else if isAlertingRulesFile {
					if err := writeAlertGroups(armGroup, replacementWriter); err != nil {
						return err
					}
				}
				hasGeneratedRules = true
			}
		}
	}
	if len(fieldErrs) > 0 {
		return fmt.Errorf("%d alerting rule field violation(s) (see docs/alerts.md):\n%w", len(fieldErrs), errors.Join(fieldErrs...))
	}
	// Write parameters based on file type. Empty alerting modules need to
	// suppress severityCeiling because no generated rule references it.
	if isAlertingRulesFile {
		severityCeilingSuppression := ""
		if !hasGeneratedRules {
			severityCeilingSuppression = "#disable-next-line no-unused-params\n"
		}
		if _, err := fmt.Fprintf(output, `#disable-next-line no-unused-params
param azureMonitoring string

#disable-next-line no-unused-params
param actionGroups array

@description('The minimum IcM severity level (highest priority) that alerts can fire at. Alerts more critical than this ceiling will be degraded to this value. 0 means no ceiling.')
%sparam severityCeiling int = 0

#disable-next-line no-unused-params
param location string = resourceGroup().location
`, severityCeilingSuppression); err != nil {
			return err
		}
	} else {
		if _, err := output.Write([]byte(`
param azureMonitoring string

param location string = resourceGroup().location
`)); err != nil {
			return err
		}
	}

	_, err = generatedRules.WriteTo(output)
	return err
}

// A note on IcM: the connection between prometheusRuleGroups to IcM via actionGroups is tenuous. Keep the following
// references in mind when working in this area:
// 1. a general document on how to customize what IcM alerts look like:  https://msazure.visualstudio.com/One/_git/EngSys-MDA-GenevaDocs?path=/documentation/alerts/HowDoI/CustomizeICMFields.md&_a=preview&version=GBmaster&anchor=using-template-parameters
// 2. the best reference for which IcM fields exist and how to set them: https://dev.azure.com/msazure/One/_git/EngSys-MDA-GenevaDocs?path=/documentation/metrics/Prometheus/PromIcMConnectorsetup.md&_a=preview&version=GBmaster
// 3. the official top-level document: https://eng.ms/docs/products/icm/developers/connectors/icmaction#edit-an-azure-monitor-icm-connector-definition-icm-action

func writeAlertGroups(groups armprometheusrulegroups.PrometheusRuleGroupResource, into io.Writer) error {
	tmpl, err := template.New("prometheusRuleGroup").Funcs(
		map[string]any{"contains": strings.Contains},
	).Parse(`
resource {{.name}} 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: '{{.groups.Name}}'
  location: location
  properties: {
    interval: '{{.groups.Properties.Interval}}'
    rules: [
{{- range .groups.Properties.Rules}}
      {
        actions: [for g in actionGroups: {
          actionGroupId: g
          actionProperties: {
            'IcM.Title': '[{{.Alert}}] #$.labels.cluster#: #$.annotations.title#'
            'IcM.CorrelationId': '#$.annotations.correlationId#'
          }
        }]
        alert: '{{.Alert}}'
        enabled: {{.Enabled}}
{{- if .Labels}}
        labels: {
{{- range $key, $value := .Labels}}
          {{$key}}: '{{$value}}'
{{- end }}
        }
{{- end -}}
{{- if .Annotations}}
        annotations: {
{{- range $key, $value := .Annotations}}
          {{- if contains $value "\n" }}
          {{$key}}: '''{{$value}}'''
          {{- else }}
          {{$key}}: '{{$value}}'
          {{- end }}
{{- end }}
        }
{{- end }}
        expression: '{{.Expression}}'
{{- if .For }}
        for: '{{.For}}'
{{- end }}
        severity: severityCeiling > 0 ? max({{.Severity}}, severityCeiling) : {{.Severity}}
      }
{{- end}}
    ]
    scopes: [
      azureMonitoring
    ]
  }
}
`)
	if err != nil {
		return err
	}

	return tmpl.Execute(into, map[string]any{
		"name":   bicepName(groups.Name),
		"groups": groups,
	})
}

func writeRecordingGroups(groups armprometheusrulegroups.PrometheusRuleGroupResource, into io.Writer) error {
	tmpl, err := template.New("prometheusRecordingRuleGroup").Parse(`
resource {{.name}} 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: '{{.groups.Name}}'
  location: location
  properties: {
{{- if .groups.Properties.Description }}
    description: '{{.groups.Properties.Description}}'
{{- end }}
    scopes: [
      azureMonitoring
    ]
    enabled: {{.groups.Properties.Enabled}}
    interval: '{{.groups.Properties.Interval}}'
    rules: [
{{- range .groups.Properties.Rules}}
      {
        record: '{{.Record}}'
        expression: '{{.Expression}}'
{{- if .Labels}}
        labels: {
{{- range $key, $value := .Labels}}
          {{$key}}: '{{$value}}'
{{- end }}
        }
{{- end }}
      }
{{- end}}
    ]
  }
}
`)
	if err != nil {
		return err
	}

	return tmpl.Execute(into, map[string]any{
		"name":   bicepName(groups.Name),
		"groups": groups,
	})
}

func bicepName(name *string) string {
	if name == nil {
		return "FIXME-NAME-NIL"
	}
	out := strings.Builder{}
	upper := false
	for _, c := range *name {
		if upper {
			out.WriteString(strings.ToUpper(string(c)))
			upper = false
			continue
		}
		if c == '-' || c == '.' || c == '_' {
			upper = true
			continue
		}
		out.WriteRune(c)
	}
	return out.String()
}

func parseToAzureDurationString(d *monitoringv1.Duration) *string {
	if d == nil {
		return nil
	}

	parsedDuration, err := model.ParseDuration(string(*d))
	if err != nil {
		logrus.Fatalf("Invalid duration %s", string(*d))
	}

	minduration, err := model.ParseDuration("1m")
	if err != nil {
		logrus.Fatalf("Invalid duration %s", string(*d))
	}

	if parsedDuration < minduration {
		logrus.Warningf("Duration '%s' is too short, setting default of 1M", parsedDuration.String())
		return ptr.To("PT1M")
	}

	// ISO 8601 only allows Y/M/D in the date part (before "T") and H/M/S in
	// the time part (after "T"); "W" cannot combine with "T" at all. But
	// model.Duration.String() happily emits a "d"/"w" shorthand once the
	// value is a clean multiple of a day/week (e.g. 48h -> "2d", 336h ->
	// "2w"), and naively prefixing that with "PT" produces an invalid
	// ISO 8601 string ("PT2D", "PT2W") that Azure rejects at deployment.
	// Always express the duration in hours/minutes/seconds after "T"
	// instead, regardless of how cleanly it divides into days/weeks.
	total := time.Duration(parsedDuration)
	hours := int64(total / time.Hour)
	minutes := int64((total % time.Hour) / time.Minute)
	seconds := int64((total % time.Minute) / time.Second)

	var sb strings.Builder
	sb.WriteString("PT")
	if hours > 0 {
		fmt.Fprintf(&sb, "%dH", hours)
	}
	if minutes > 0 {
		fmt.Fprintf(&sb, "%dM", minutes)
	}
	if seconds > 0 || (hours == 0 && minutes == 0) {
		fmt.Fprintf(&sb, "%dS", seconds)
	}
	return ptr.To(sb.String())
}

// requiredAlertAnnotations must be set to a non-blank value on every alerting
// rule. docs/alerts.md documents them with the required labels.
var requiredAlertAnnotations = []string{"summary", "description", "runbook_url"}

// runbookURLPlaceholders are runbook_url values that stand in for a link that
// was never written. They are compared case-insensitively, ignoring
// surrounding whitespace and trailing slashes.
var runbookURLPlaceholders = set.New("tbd", "todo", "fixme", "n/a", "none", "-")

// runbookURLConvention matches the preferred runbook_url form, an
// https://aka.ms/ short link. Other links only produce a warning.
var runbookURLConvention = regexp.MustCompile(`^https://aka\.ms/.+`)

// checkAlertFields validates the fields that every alerting rule must set, as
// documented in docs/alerts.md. It returns the rule's IcM severity and one
// error per violation, so that a single run reports all of them. labels must
// already merge the group and rule labels.
func checkAlertFields(labels, annotations map[string]*string, alert, group string) (*int32, []error) {
	var errs []error
	severity, err := requireSeverity(labels, alert, group)
	if err != nil {
		errs = append(errs, err)
	}
	if err := requireLabel(labels, "component", alert, group); err != nil {
		errs = append(errs, err)
	}
	for _, name := range requiredAlertAnnotations {
		if err := requireAnnotation(annotations, name, alert, group); err != nil {
			errs = append(errs, err)
		}
	}
	if err := rejectPlaceholderRunbookURL(annotations, alert, group); err != nil {
		errs = append(errs, err)
	}
	return severity, errs
}

// requireSeverity returns the IcM severity of an alerting rule. It fails like
// requireLabel when the severity label is missing or empty, and when
// severityFor rejects its value.
func requireSeverity(labels map[string]*string, alert, group string) (*int32, error) {
	if err := requireLabel(labels, "severity", alert, group); err != nil {
		return nil, err
	}
	severity, err := severityFor(labels)
	if err != nil {
		return nil, fmt.Errorf("alert %q in group %q: %w", alert, group, err)
	}
	return severity, nil
}

func requireLabel(labels map[string]*string, name, alert, group string) error {
	v, ok := labels[name]
	if !ok || v == nil || *v == "" {
		return fmt.Errorf("alert %q in group %q: missing required %q label (set at group or rule level)", alert, group, name)
	}
	return nil
}

// requireAnnotation is the annotation counterpart of requireLabel. A value
// made only of whitespace counts as empty.
func requireAnnotation(annotations map[string]*string, name, alert, group string) error {
	v, ok := annotations[name]
	if !ok || v == nil {
		return fmt.Errorf("alert %q in group %q: missing required %q annotation", alert, group, name)
	}
	if strings.TrimSpace(*v) == "" {
		return fmt.Errorf("alert %q in group %q: required %q annotation is empty", alert, group, name)
	}
	return nil
}

// rejectPlaceholderRunbookURL fails a runbook_url such as "TBD" that stands in
// for a link. requireAnnotation reports missing and blank values.
func rejectPlaceholderRunbookURL(annotations map[string]*string, alert, group string) error {
	runbookURL := strings.TrimSpace(ptr.Deref(annotations["runbook_url"], ""))
	if runbookURLPlaceholders.Has(strings.ToLower(strings.TrimRight(runbookURL, "/"))) {
		return fmt.Errorf("alert %q in group %q: runbook_url annotation %q is a placeholder, not a link", alert, group, runbookURL)
	}
	return nil
}

func severityFor(labels map[string]*string) (*int32, error) {
	severity, ok := labels["severity"]
	if !ok || severity == nil {
		return nil, nil
	}

	// Severity follows the Azure CEN standard and maps directly to the
	// IcM severity number. Set independently of burn rate.
	// https://msazure.visualstudio.com/AzureRedHatOpenShift/_wiki/wikis/ARO.wiki/838022/IcM-best-practices?anchor=severity-levels
	switch *severity {
	// Canonical Azure CEN vocabulary: the severity label is the IcM Sev number.
	case "2":
		return ptr.To(int32(2)), nil
	case "2.5", "25":
		return ptr.To(int32(25)), nil // IcM encodes Sev 2.5 as integer 25
	case "3":
		return ptr.To(int32(3)), nil
	case "4":
		return ptr.To(int32(4)), nil
	// Deprecated vocabulary, retained for backward compatibility.
	case "critical":
		return ptr.To(int32(2)), nil
	case "warning":
		return ptr.To(int32(3)), nil
	case "info":
		return ptr.To(int32(4)), nil
	// Azure CEN reserves Sev 1 for declared major incidents, so alerts must not
	// self-classify as Sev 1. Reject it with an explicit message.
	case "1":
		return nil, fmt.Errorf(`invalid severity label "1": Sev 1 is reserved for declared major incidents (use 2, 2.5, 3, or 4)`)
	default:
		// Fail fast rather than silently defaulting to Sev 4.
		return nil, fmt.Errorf("invalid severity label %q (use 2, 2.5, 3, or 4)", *severity)
	}
}

// CorrelationIDSegment is a single segment of a parsed correlation ID.
// Each segment is either a literal string value or a reference to a Prometheus label.
type CorrelationIDSegment struct {
	Type  string `json:"type"`
	Value string `json:"value,omitempty"`
	Name  string `json:"name,omitempty"`
}

// CorrelationMapEntry holds the mapping between a monitor identifier and its parsed correlation ID segments.
type CorrelationMapEntry struct {
	Alert    string                 `json:"alert"`
	Segments []CorrelationIDSegment `json:"correlationId"`
}

// correlationIDSegmentMatcher matches `{{ $labels.X }}` tokens in a correlation ID string.
var correlationIDSegmentMatcher = regexp.MustCompile(`\{\{\s*\$labels\.([^\s}]+)\s*\}\}`)

// parseCorrelationID splits a correlation ID string like
// "AlertName/{{ $labels.cluster }}/{{ $labels.namespace }}" into typed segments.
func parseCorrelationID(raw string) []CorrelationIDSegment {
	var segments []CorrelationIDSegment
	for raw != "" {
		loc := correlationIDSegmentMatcher.FindStringIndex(raw)
		if loc == nil {
			// No more label references; the rest is literal.
			for _, part := range strings.Split(raw, "/") {
				if part != "" {
					segments = append(segments, CorrelationIDSegment{Type: "literal", Value: part})
				}
			}
			break
		}
		// Everything before the match is literal text containing slash-separated segments.
		if loc[0] > 0 {
			prefix := raw[:loc[0]]
			for _, part := range strings.Split(prefix, "/") {
				if part != "" {
					segments = append(segments, CorrelationIDSegment{Type: "literal", Value: part})
				}
			}
		}
		// The match itself is a label reference.
		match := correlationIDSegmentMatcher.FindStringSubmatch(raw)
		segments = append(segments, CorrelationIDSegment{Type: "label", Name: match[1]})
		raw = raw[loc[1]:]
		// Consume a trailing slash separator if present.
		raw = strings.TrimPrefix(raw, "/")
	}
	return segments
}

// CorrelationMap iterates all alerting rules (using the same logic as Generate)
// and returns the mapping between group/alert names and their parsed correlation ID segments.
func (o *Options) CorrelationMap() ([]CorrelationMapEntry, error) {
	var entries []CorrelationMapEntry

	for _, irf := range o.ruleFiles {
		if irf.testDependency {
			continue
		}
		for _, group := range irf.Rules.Spec.Groups {
			if len(o.includedAlerts) > 0 {
				if _, exists := o.includedAlerts[group.Name]; !exists {
					continue
				}
			}

			groupName := o.groupNamePrefix + group.Name

			for _, rule := range group.Rules {
				if rule.Alert == "" {
					continue
				}

				if len(o.includedAlerts) > 0 {
					if includedAlerts, exists := o.includedAlerts[group.Name]; exists {
						shouldInclude := false
						for _, includedAlert := range includedAlerts {
							if rule.Alert == includedAlert {
								shouldInclude = true
								break
							}
						}
						if !shouldInclude {
							continue
						}
					}
				}

				annotations := map[string]*string{}
				for k, v := range rule.Annotations {
					annotations[k] = ptr.To(v)
				}

				descriptionText := ""
				if description, exists := annotations["description"]; exists {
					descriptionText = ptr.Deref(description, "")
				}

				extractedLabels := o.labelsFromTextInConfiguredOrder(descriptionText)

				var correlationID string
				if override, hasOverride := annotations["correlationId"]; hasOverride {
					correlationID = ptr.Deref(override, "")
				} else {
					correlationID = rule.Alert + "/{{ $labels.cluster }}"
					for _, label := range extractedLabels {
						if strings.Contains(correlationID, labelTemplateToken(label)) {
							continue
						}
						correlationID += "/" + labelTemplateToken(label)
					}
				}

				entries = append(entries, CorrelationMapEntry{
					Alert:    groupName + "/" + rule.Alert,
					Segments: parseCorrelationID(correlationID),
				})
			}
		}
	}
	return entries, nil
}
