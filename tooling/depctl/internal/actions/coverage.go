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

package actions

import (
	"context"
	"fmt"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
)

// Stem strips the extension from a workflow source or compiled file.
func Stem(filename string) string {
	for _, suffix := range []string{".lock.yml", ".md", ".yml", ".yaml"} {
		if strings.HasSuffix(filename, suffix) {
			return strings.TrimSuffix(filename, suffix)
		}
	}
	return filename
}

// CoverageOption selects an additional proof for a workflow pin check.
type CoverageOption func(*coverageOptions)

type coverageOptions struct {
	requireExecutable bool
	checkLocations    func(filename, pkg, target string, uses map[workflowLocation]string) error
}

// RequireExecutablePins requires compiled workflows to execute the target pin.
func RequireExecutablePins(options *coverageOptions) {
	options.requireExecutable = true
}

// PreserveCompiledPins requires subsequent revisions to retain every executable target use from the first revision.
func PreserveCompiledPins() CoverageOption {
	type identity struct{ filename, pkg, target string }
	baseline := map[identity][]workflowLocation{}
	return func(options *coverageOptions) {
		options.requireExecutable = true
		options.checkLocations = func(filename, pkg, target string, uses map[workflowLocation]string) error {
			key := identity{filename, pkg, target}
			want := pkg + "@" + target
			if locations, ok := baseline[key]; ok {
				for _, location := range locations {
					if uses[location] != want {
						return policy.RejectEvidence(fmt.Sprintf("compiled workflow lost target at %s job %s step %d", filename, location.job, location.step))
					}
				}
				return nil
			}
			for location, use := range uses {
				if use == want {
					baseline[key] = append(baseline[key], location)
				}
			}
			return nil
		}
	}
}

type workflowLocation struct {
	job  string
	step int
}

// Reads uses from executable YAML keys, excluding scalar text and comments.
func executableUses(filename, text string) (map[workflowLocation]string, error) {
	var workflow struct {
		Jobs map[string]struct {
			Uses  string `yaml:"uses"`
			Steps []struct {
				Uses string `yaml:"uses"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(text), &workflow); err != nil || len(workflow.Jobs) == 0 {
		return nil, policy.RejectEvidence("cannot read executable workflow jobs: " + filename)
	}
	uses := map[workflowLocation]string{}
	for job, definition := range workflow.Jobs {
		if definition.Uses != "" {
			uses[workflowLocation{job, -1}] = definition.Uses
		}
		for index, step := range definition.Steps {
			if step.Uses != "" {
				uses[workflowLocation{job, index}] = step.Uses
			}
		}
	}
	return uses, nil
}

// VerifyCoverage checks the requested pin in each live workflow and its compiler metadata.
func VerifyCoverage(ctx context.Context, read ReadFunc, manifest, pkg, target string, reader func(string) (string, error), available map[string]bool, options ...CoverageOption) error {
	if pkg == "" || !policy.SafeRepositoryPath(manifest) || !strings.HasPrefix(manifest, ".github/workflows/") || (!actionSource(manifest) && !strings.HasSuffix(manifest, ".lock.yml")) {
		return policy.RejectEvidence("invalid coverage identity")
	}
	if !shaPattern.MatchString(target) {
		return policy.RejectEvidence("invalid Actions coverage target")
	}
	paths := []string{manifest}
	if available != nil {
		stem := Stem(manifest)
		if !available[manifest] {
			paths = []string{stem + ".md", stem + ".lock.yml"}
			if !available[paths[0]] || !available[paths[1]] {
				return policy.RejectEvidence("obsolete workflow has no live source and compiled replacement")
			}
		} else if strings.HasSuffix(manifest, ".md") {
			if !available[stem+".lock.yml"] {
				return policy.RejectEvidence("live action source lacks compiled consumer coverage")
			}
			paths = append(paths, stem+".lock.yml")
		} else if strings.HasSuffix(manifest, ".lock.yml") && available[stem+".md"] {
			paths = []string{stem + ".md", manifest}
		}
	}
	entries := map[string]any{}
	for _, filename := range paths {
		if available != nil && available[".github/aw/actions-lock.json"] && (strings.HasSuffix(filename, ".md") || strings.HasSuffix(filename, ".lock.yml")) {
			text, err := reader(".github/aw/actions-lock.json")
			if err != nil {
				return err
			}
			value, err := policy.DecodeEvidence([]byte(text))
			if err != nil {
				return err
			}
			document, err := policy.EvidenceObject(value)
			if err != nil {
				return err
			}
			var ok bool
			entries, ok = document["entries"].(map[string]any)
			if !ok {
				return policy.RejectEvidence("invalid compiler actions lock")
			}
			break
		}
	}
	references := map[string]bool{}
	var checks coverageOptions
	for _, option := range options {
		option(&checks)
	}
	minCompiledPins := 1
	for _, filename := range paths {
		text, err := reader(filename)
		if err != nil {
			return err
		}
		editable := strings.HasSuffix(filename, ".md")
		compiled := strings.HasSuffix(filename, ".lock.yml")
		matched, exact := 0, 0
		var pins []manifestPin
		if checks.requireExecutable && !editable {
			uses, err := executableUses(filename, text)
			if err != nil {
				return fmt.Errorf("read workflow coverage: %w", err)
			}
			if compiled && checks.checkLocations != nil {
				if err := checks.checkLocations(filename, pkg, target, uses); err != nil {
					return fmt.Errorf("verify executable locations: %w", err)
				}
			}
			for _, use := range uses {
				name, version, ok := strings.Cut(use, "@")
				if name == pkg && ok {
					pins = append(pins, manifestPin{Package: name, Version: version})
				}
			}
		} else {
			for _, use := range actionPinsInText(filename, text) {
				pins = append(pins, manifestPin{Package: use.Package, Version: use.Pin})
			}
		}
		for _, use := range pins {
			if use.Package != pkg {
				continue
			}
			matched++
			pin := use.Version
			if pin == target {
				exact++
				continue
			}
			if compiled {
				// A compiled consumer keeps the compiler's bundled revision of
				// the family until a newer compiler release replaces it, so an
				// older official pin is expected; a newer pin is never valid.
				newer, err := NewerRelease(ctx, read, Family(pkg), pin, target)
				if err != nil {
					return err
				}
				if newer {
					return policy.RejectEvidence("compiled consumer pins a newer release than the upgrade target: " + filename)
				}
				if err := VerifyOfficialRelease(ctx, read, Family(pkg), pin, pin); err != nil {
					return err
				}
				continue
			}
			if allowNewerRelease(manifest, filename) {
				newer, err := NewerRelease(ctx, read, Family(pkg), pin, target)
				if err != nil {
					return err
				}
				if newer {
					references[pin] = true
					continue
				}
			}
			entry, ok := entries[pkg+"@"+pin].(map[string]any)
			if !editable || shaPattern.MatchString(pin) || !ok || len(entry) != 3 || entry["repo"] != pkg || entry["version"] != pin || entry["sha"] != target {
				return policy.RejectEvidence("live Actions source tag lacks intended compiler lock resolution: " + filename)
			}
			if err := VerifyOfficialRelease(ctx, read, Family(pkg), pin, target); err != nil {
				return err
			}
			references[pin] = true
		}
		injected := editable && strings.HasSuffix(manifest, ".lock.yml")
		if matched == 0 && !injected {
			return policy.RejectEvidence("live Actions source/lock does not cover target: " + filename)
		}
		if editable {
			minCompiledPins = max(1, matched)
		}
		if compiled {
			// Compiler-injected pins may lag, but source-backed pins must execute the target.
			if checks.requireExecutable && exact < minCompiledPins {
				return policy.RejectEvidence("compiled workflow lacks executable pins at the target: " + filename)
			}
			headers := 0
			for _, line := range strings.Split(text, "\n") {
				if strings.HasPrefix(line, "# gh-aw-manifest: ") {
					headers++
					if headers > 1 {
						return policy.RejectEvidence("ambiguous compiler action inventory")
					}
					value, err := policy.DecodeEvidence([]byte(strings.TrimPrefix(line, "# gh-aw-manifest: ")))
					if err != nil {
						return err
					}
					document, err := policy.EvidenceObject(value)
					if err != nil {
						return err
					}
					actions, ok := document["actions"].([]any)
					if !ok {
						return policy.RejectEvidence("invalid compiler action inventory")
					}
					found := false
					for _, raw := range actions {
						entry, ok := raw.(map[string]any)
						if !ok {
							return policy.RejectEvidence("invalid compiler action inventory")
						}
						if entry["repo"] == pkg {
							found = true
							version, _ := entry["version"].(string)
							sha, _ := entry["sha"].(string)
							// The inventory lists the compiler's bundled
							// revision alongside the upgraded pins; only the
							// upgraded entries must resolve to the target.
							if version == "" || len(entry) != 3 || sha != target {
								continue
							}
							references[version] = true
						}
					}
					if !found {
						return policy.RejectEvidence("compiler action inventory does not cover target")
					}
				}
			}
		}
	}
	for key, raw := range entries {
		entry, ok := raw.(map[string]any)
		if !strings.HasPrefix(key, pkg+"@") && (!ok || entry["repo"] != pkg) {
			continue
		}
		version, vok := entry["version"].(string)
		if !ok || !vok || len(entry) != 3 || entry["repo"] != pkg || key != pkg+"@"+version {
			return policy.RejectEvidence("malformed relevant compiler action lock entry")
		}
		if (len(references) == 0 || references[version]) && entry["sha"] != target {
			return policy.RejectEvidence("compiler actions lock does not cover target: " + key)
		}
	}
	return nil
}

// allowNewerRelease limits the newer-pin rule to ordinary workflow files.
// A compiled consumer also permits an older same-family pin, because the
// compiler injects its own bundled revision until a newer compiler release
// replaces it; the source, lock and executable forms still agree on every
// source-backed pin.
func allowNewerRelease(manifest, filename string) bool {
	return !strings.HasSuffix(manifest, ".md") && !strings.HasSuffix(manifest, ".lock.yml")
}
