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
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Options configures Run.
type Options struct {
	// ConfigFiles are the rule configs to evaluate (alerting and recording
	// rule configs), relative to Dir or absolute.
	ConfigFiles []string
	// ExemptionsFile is the exemptions file, relative to Dir or absolute.
	// Empty means no exemptions.
	ExemptionsFile string
	// BaseRef overrides base commit detection (see ResolveBase).
	BaseRef string
	// Dir is the directory relative paths start from; empty means the
	// current directory. It must be inside the git repository.
	Dir string
	// Getenv looks up environment variables; nil means os.Getenv.
	Getenv func(string) string
}

// Run evaluates the gate for the working tree and writes a report to out. It
// returns false when the gate found violations, and an error when the gate
// could not run. Run only reads: the base revision is read with git show,
// never checked out.
func Run(opts Options, out io.Writer) (bool, error) {
	if len(opts.ConfigFiles) == 0 {
		return false, errors.New("at least one rule config is required")
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	dir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return false, err
	}
	// Outside a repository every git command fails, so base resolution
	// reports the same outcome as for a clone without upstream branches: a
	// warning for local runs and an error in CI.
	root, rootErr := FindRepoRoot(dir)
	git := &Git{Dir: root}
	if rootErr != nil {
		git = &Git{Dir: dir}
	}

	base, err := ResolveBase(opts.BaseRef, getenv, git)
	if err != nil {
		return false, err
	}
	if base.Skip {
		if base.Warn {
			fmt.Fprintf(out, "WARNING: alert metric gate skipped: %s\n", base.Reason)
		} else {
			fmt.Fprintf(out, "alert metric gate: SKIP: %s\n", base.Reason)
		}
		return true, nil
	}
	if rootErr != nil {
		return false, rootErr
	}

	configs := make([]string, 0, len(opts.ConfigFiles))
	for _, configFile := range opts.ConfigFiles {
		rel, err := repoRelative(root, dir, configFile)
		if err != nil {
			return false, fmt.Errorf("rule config %s: %w", configFile, err)
		}
		configs = append(configs, rel)
	}

	var exemptions *Exemptions
	exemptionsFile := ""
	if opts.ExemptionsFile != "" {
		if exemptionsFile, err = repoRelative(root, dir, opts.ExemptionsFile); err != nil {
			return false, fmt.Errorf("exemptions file %s: %w", opts.ExemptionsFile, err)
		}
		raw, err := WorkTree{Root: root}.ReadFile(exemptionsFile)
		if err != nil {
			return false, fmt.Errorf("reading exemptions file: %w", err)
		}
		if exemptions, err = ParseExemptions(raw, exemptionsFile); err != nil {
			return false, fmt.Errorf("invalid exemptions file: %w", err)
		}
	}

	head, err := LoadRuleSet(WorkTree{Root: root}, configs, false)
	if err != nil {
		return false, fmt.Errorf("loading rules from the working tree: %w", err)
	}
	baseTree := GitTree{Git: git, Rev: base.Commit}
	baseConfigs, err := BaseConfigs(baseTree, configs)
	if err != nil {
		return false, fmt.Errorf("finding rule configs at base commit %s: %w", base.Commit, err)
	}
	baseRules, err := LoadRuleSet(baseTree, baseConfigs, true)
	if err != nil {
		return false, fmt.Errorf("loading rules from base commit %s: %w", base.Commit, err)
	}
	if baseRules.ExternalRecords, err = git.BicepRecords(base.Commit); err != nil {
		return false, fmt.Errorf("listing Bicep recording rules at base commit %s: %w", base.Commit, err)
	}

	exclusions := scanExclusions{paths: map[string]bool{}, dirs: map[string]bool{}}
	for _, set := range []*RuleSet{head, baseRules} {
		for _, files := range [][]string{set.RuleFiles, set.ConfigFiles, set.OutputFiles} {
			for _, file := range files {
				exclusions.paths[file] = true
			}
		}
		for _, file := range set.RuleFiles {
			exclusions.dirs[path.Dir(file)] = true
		}
	}
	if exemptionsFile != "" {
		exclusions.paths[exemptionsFile] = true
	}

	report, err := Evaluate(baseRules, head, exemptions, &gitLookups{git: git, base: base.Commit, excluded: exclusions.excluded})
	if err != nil {
		return false, err
	}
	report.BaseCommit, report.BaseSource, report.ExemptionsFile = base.Commit, base.Source, exemptionsFile
	report.Write(out)
	return report.Passed(), nil
}

// repoRelative converts a path given relative to dir (or absolute) into a
// slash-separated path relative to the repository root. The file must exist
// in the working tree.
func repoRelative(root, dir, p string) (string, error) {
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(resolvedRoot, resolved)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%s is outside the repository %s", p, root)
	}
	return rel, nil
}
