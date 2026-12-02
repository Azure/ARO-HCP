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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/Azure/ARO-HCP/tooling/prometheus-rules/internal"
)

// Kind distinguishes alerting rules from recording rules.
type Kind string

const (
	KindAlert  Kind = "alert"
	KindRecord Kind = "record"
)

// Rule is an alerting or recording rule as written in its rule file, before
// any generator rewrite (output replacements, namespace filters, aggregation
// label preservation or the internal subscription filter).
type Rule struct {
	// File is the repository-relative path of the rule file.
	File  string
	Group string
	// Name is the alert or record name.
	Name string
	Kind Kind
	Expr string

	// normalized is the canonical expression; empty when parseErr is set.
	normalized string
	// metrics are the metric names the expression selects.
	metrics []string
	// warnings are metric extraction warnings.
	warnings []string
	parseErr error
}

// ruleKey identifies a rule for change detection. It is not unique: a group
// can hold several rules with the same alert name (for example mutually
// exclusive variants), so expressions are compared as a multiset per key.
type ruleKey struct {
	File  string
	Group string
	Name  string
	Kind  Kind
}

// newRule builds a Rule and parses its expression. A parse error is recorded
// on the rule rather than returned, so the caller decides whether it matters.
func newRule(file, group string, kind Kind, name, expr string) Rule {
	r := Rule{File: file, Group: group, Name: name, Kind: kind, Expr: strings.TrimSpace(expr)}
	parsed, err := parseExpr(r.Expr)
	if err != nil {
		r.parseErr = err
		return r
	}
	r.normalized = parsed.String()
	r.metrics, r.warnings = metricNamesFromAST(parsed)
	return r
}

func (r *Rule) key() ruleKey {
	return ruleKey{File: r.File, Group: r.Group, Name: r.Name, Kind: r.Kind}
}

// RuleSet holds the rules selected by a list of rule configs.
type RuleSet struct {
	// Rules are ordered by rule file, then by position in the file.
	Rules []Rule
	// RuleFiles lists every loaded rule file.
	RuleFiles []string
	// ConfigFiles lists every config that was read, including test dependencies.
	ConfigFiles []string
	// OutputFiles lists the generated output (outputBicep) of every config.
	OutputFiles []string
	// ExternalRecords are recording rules declared outside rule files, such
	// as hand-written Bicep prometheusRuleGroups. They are only collected for
	// the base side, where they count as recorded metrics.
	ExternalRecords []string
}

// FileReader reads files by repository-relative, slash-separated path.
type FileReader interface {
	// ReadFile returns the content of a file. The error wraps fs.ErrNotExist
	// when the path does not exist.
	ReadFile(path string) ([]byte, error)
	// ListFiles returns the regular files at or below path in lexical order;
	// a file yields itself. The error wraps fs.ErrNotExist when the path does
	// not exist.
	ListFiles(path string) ([]string, error)
}

// WorkTree reads files from a directory on disk, normally the repository root.
type WorkTree struct {
	Root string
}

func (w WorkTree) ReadFile(p string) ([]byte, error) {
	return os.ReadFile(filepath.Join(w.Root, filepath.FromSlash(p)))
}

func (w WorkTree) ListFiles(p string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(filepath.Join(w.Root, filepath.FromSlash(p)), func(fp string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(w.Root, fp)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

// LoadRuleSet loads the rules selected by the given rule configs
// (repository-relative paths). Files are selected like the generator does:
// every file in prometheusRules.rulesFolders except *_test files, every
// prometheusRules.untestedRules file, and the rulesFolders of each config
// listed in prometheusRules.testDependencies. When allowMissingConfigs is set,
// configs that do not exist are skipped, because a config added by the change
// under test has no base version.
func LoadRuleSet(reader FileReader, configFiles []string, allowMissingConfigs bool) (*RuleSet, error) {
	l := &ruleSetLoader{
		reader:             reader,
		loaded:             map[string]bool{},
		loadedAsDependency: map[string]bool{},
		configs:            map[string]bool{},
		ruleFiles:          map[string]bool{},
		outputs:            map[string]bool{},
	}
	for _, configFile := range configFiles {
		if err := l.loadConfig(configFile, allowMissingConfigs, false); err != nil {
			return nil, err
		}
	}

	set := &RuleSet{
		RuleFiles:   sortedKeys(l.ruleFiles),
		ConfigFiles: sortedKeys(l.configs),
		OutputFiles: sortedKeys(l.outputs),
	}
	for _, ruleFile := range set.RuleFiles {
		raw, err := reader.ReadFile(ruleFile)
		if err != nil {
			return nil, fmt.Errorf("reading rule file %s: %w", ruleFile, err)
		}
		parsed, err := internal.ParseRulesFile(raw, ruleFile)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ruleFile, err)
		}
		for _, group := range parsed.Spec.Groups {
			for _, rule := range group.Rules {
				switch {
				case rule.Alert != "":
					set.Rules = append(set.Rules, newRule(ruleFile, group.Name, KindAlert, rule.Alert, rule.Expr.String()))
				case rule.Record != "":
					set.Rules = append(set.Rules, newRule(ruleFile, group.Name, KindRecord, rule.Record, rule.Expr.String()))
				default:
					// Neither an alert nor a record; the generator ignores it too.
				}
			}
		}
	}
	return set, nil
}

type ruleSetLoader struct {
	reader FileReader
	// loaded tracks configs read in full; loadedAsDependency tracks configs
	// read as a test dependency, for which only rulesFolders matter.
	loaded             map[string]bool
	loadedAsDependency map[string]bool
	configs            map[string]bool
	ruleFiles          map[string]bool
	outputs            map[string]bool
}

func (l *ruleSetLoader) loadConfig(configFile string, allowMissing, dependency bool) error {
	if l.loaded[configFile] || (dependency && l.loadedAsDependency[configFile]) {
		return nil
	}
	if dependency {
		l.loadedAsDependency[configFile] = true
	} else {
		l.loaded[configFile] = true
	}

	raw, err := l.reader.ReadFile(configFile)
	if err != nil {
		if allowMissing && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("reading rule config %s: %w", configFile, err)
	}
	config := &internal.CliConfig{}
	if err := yaml.Unmarshal(raw, config); err != nil {
		return fmt.Errorf("parsing rule config %s: %w", configFile, err)
	}
	l.configs[configFile] = true

	dir := path.Dir(configFile)
	if config.PrometheusRules.OutputBicep != "" {
		output, err := joinRepoPath(dir, config.PrometheusRules.OutputBicep)
		if err != nil {
			return fmt.Errorf("%s: outputBicep: %w", configFile, err)
		}
		l.outputs[output] = true
	}
	for _, folder := range config.PrometheusRules.RulesFolders {
		folderPath, err := joinRepoPath(dir, folder)
		if err != nil {
			return fmt.Errorf("%s: rulesFolders: %w", configFile, err)
		}
		files, err := l.reader.ListFiles(folderPath)
		if err != nil {
			return fmt.Errorf("%s: listing rules folder %s: %w", configFile, folderPath, err)
		}
		for _, file := range files {
			if strings.Contains(path.Base(file), "_test") {
				continue
			}
			l.ruleFiles[file] = true
		}
	}
	if dependency {
		// The generator only loads the rulesFolders of test dependencies.
		return nil
	}
	for _, untested := range config.PrometheusRules.UntestedRules {
		untestedPath, err := joinRepoPath(dir, untested)
		if err != nil {
			return fmt.Errorf("%s: untestedRules: %w", configFile, err)
		}
		l.ruleFiles[untestedPath] = true
	}
	for _, dep := range config.PrometheusRules.TestDependencies {
		depPath, err := joinRepoPath(dir, dep)
		if err != nil {
			return fmt.Errorf("%s: testDependencies: %w", configFile, err)
		}
		if err := l.loadConfig(depPath, false, true); err != nil {
			return err
		}
	}
	return nil
}

// BaseConfigs returns the rule configs that describe the base side: the head
// configs, plus, for every head config that does not exist at base, each rule
// config at base in the same directory that the head list does not name.
// Without the latter, a change that renames configs would load no base rules
// and every alert would look new. A change that only adds a config also
// triggers the search, which then finds nothing beyond the head list.
func BaseConfigs(base FileReader, headConfigs []string) ([]string, error) {
	configs := append([]string{}, headConfigs...)
	listed := map[string]bool{}
	for _, configFile := range headConfigs {
		listed[configFile] = true
	}
	searched := map[string]bool{}
	for _, configFile := range headConfigs {
		_, err := base.ReadFile(configFile)
		if err == nil {
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("reading rule config %s: %w", configFile, err)
		}
		dir := path.Dir(configFile)
		if searched[dir] {
			continue
		}
		searched[dir] = true
		files, err := base.ListFiles(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("listing rule configs in %s: %w", dir, err)
		}
		for _, file := range files {
			if listed[file] || path.Dir(file) != dir || (path.Ext(file) != ".yaml" && path.Ext(file) != ".yml") {
				continue
			}
			raw, err := base.ReadFile(file)
			if err != nil {
				return nil, fmt.Errorf("reading %s: %w", file, err)
			}
			if isRuleConfig(raw) {
				configs = append(configs, file)
				listed[file] = true
			}
		}
	}
	return configs, nil
}

// isRuleConfig reports whether raw is a rule config (has prometheusRules).
func isRuleConfig(raw []byte) bool {
	config := &internal.CliConfig{}
	if err := yaml.Unmarshal(raw, config); err != nil {
		return false
	}
	rules := config.PrometheusRules
	return len(rules.RulesFolders) > 0 || len(rules.UntestedRules) > 0 || len(rules.TestDependencies) > 0 || rules.OutputBicep != ""
}

// joinRepoPath resolves a path written relative to a repository directory.
func joinRepoPath(dir, rel string) (string, error) {
	if path.IsAbs(rel) {
		return "", fmt.Errorf("path %q must be relative to the config file", rel)
	}
	joined := path.Join(dir, rel)
	if joined == ".." || strings.HasPrefix(joined, "../") {
		return "", fmt.Errorf("path %q points outside the repository", rel)
	}
	return joined, nil
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
