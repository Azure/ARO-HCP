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

package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/config"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/providers"
)

type ComponentResult struct {
	Name          string
	Current       string
	Available     []string
	Candidate     string
	Next          string
	Compatibility string
	// ConstraintVersions holds the constraint values read at discovery time
	// (for example every AKS kubernetes version the environments run). The
	// first entry is read from the target file; the rest are configured
	// literals. Empty when unused.
	ConstraintVersions []string
	Locations          []string
	Detail             string
	Error              error
	Regions            []providers.RegionResult
	Updated            bool
	Paused             bool
	// Blocked: see providers.Result.Blocked.
	Blocked bool
}

// MarshalJSON encodes Error as its message; an error value would encode as {}.
func (r ComponentResult) MarshalJSON() ([]byte, error) {
	type plain ComponentResult
	encoded := struct {
		plain
		Error string `json:",omitempty"`
	}{plain: plain(r)}
	if r.Error != nil {
		encoded.Error = r.Error.Error()
	}
	return json.Marshal(encoded)
}

// ProviderFactory resolves a VersionProvider for a component's configured
// provider name (for example azure-istio). Callers typically wrap providers.New.
type ProviderFactory func(providerName string) (providers.VersionProvider, error)

func ValidateComponents(cfg *config.Config, components []string) error {
	for _, requested := range components {
		found := false
		for name := range cfg.Components {
			if strings.EqualFold(requested, name) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("unknown component %q", requested)
		}
	}
	return nil
}

func Check(ctx context.Context, cfg *config.Config, configDir string, factory ProviderFactory, components []string) ([]ComponentResult, error) {
	return checkComponents(ctx, cfg, configDir, factory, components, false)
}

func checkComponents(ctx context.Context, cfg *config.Config, configDir string, factory ProviderFactory, components []string, skipPaused bool) ([]ComponentResult, error) {
	if err := ValidateComponents(cfg, components); err != nil {
		return nil, err
	}
	var results []ComponentResult
	var names []string
	for name := range cfg.Components {
		names = append(names, name)
	}
	sort.Strings(names)
	providersByName := map[string]providers.VersionProvider{}
	var failures []error
	for _, name := range names {
		if len(components) > 0 && !containsString(components, name) {
			continue
		}
		comp := cfg.Components[name]
		if skipPaused && comp.Paused {
			results = append(results, ComponentResult{
				Name: name, Paused: true, Detail: "automatic updates paused in component-updater configuration",
			})
			continue
		}
		provider, err := providerFor(factory, providersByName, comp.Provider)
		if err != nil {
			result := ComponentResult{Name: name, Locations: comp.Locations, Error: err}
			results = append(results, result)
			failures = append(failures, fmt.Errorf("%s: %w", name, err))
			continue
		}
		result := checkComponent(ctx, name, comp, configDir, provider)
		results = append(results, result)
		if result.Error != nil {
			failures = append(failures, fmt.Errorf("%s: %w", name, result.Error))
		}
	}
	return results, errors.Join(failures...)
}

func providerFor(factory ProviderFactory, cache map[string]providers.VersionProvider, providerName string) (providers.VersionProvider, error) {
	if provider, ok := cache[providerName]; ok {
		return provider, nil
	}
	if factory == nil {
		return nil, fmt.Errorf("provider factory is required")
	}
	provider, err := factory(providerName)
	if err != nil {
		return nil, err
	}
	cache[providerName] = provider
	return provider, nil
}

func checkComponent(ctx context.Context, name string, comp config.ComponentConfig, configDir string, provider providers.VersionProvider) ComponentResult {
	result := ComponentResult{Name: name, Locations: comp.Locations}
	if len(comp.Targets) < 1 {
		result.Error = fmt.Errorf("at least one target is required")
		return result
	}
	// Every target must hold the same current value, so a bump cannot move
	// one file past another. The first target is primary: the constraint
	// version resolves against its file.
	current := ""
	primary := ""
	first := true
	for _, target := range comp.Targets {
		value, err := config.ReadCurrentVersion(resolveFilePath(configDir, target.FilePath), target.JsonPath)
		if err != nil {
			result.Error = fmt.Errorf("reading configured version: %w", err)
			return result
		}
		if first {
			current, primary, first = value, target.FilePath, false
			continue
		}
		if value != current {
			result.Error = fmt.Errorf("targets disagree: %s has %q, %s has %q; reconcile before bumping", primary, current, target.FilePath, value)
			return result
		}
	}
	result.Current = current
	req := providers.CheckRequest{
		Current:   current,
		Locations: comp.Locations,
	}
	if comp.ConstraintVersionPath != "" {
		constraint, err := config.ReadCurrentVersion(resolveFilePath(configDir, comp.Targets[0].FilePath), comp.ConstraintVersionPath)
		if err != nil {
			result.Error = fmt.Errorf("reading constraint version: %w", err)
			return result
		}
		// The live value always leads; configured literals (values pinned by
		// out-of-repo overlays) extend the set a candidate must satisfy. A
		// literal that matches the live value means the overlay it tracked has
		// caught up: fail loudly so the stale entry is removed instead of
		// silently deduplicated and forgotten.
		req.ConstraintVersions = []string{constraint}
		for _, version := range comp.ConstraintVersions {
			if version == constraint {
				result.Error = fmt.Errorf("stale constraintVersions entry %q equals the live value at %s; remove it from the component-updater configuration", version, comp.ConstraintVersionPath)
				return result
			}
			req.ConstraintVersions = append(req.ConstraintVersions, version)
		}
		result.ConstraintVersions = req.ConstraintVersions
	}
	discovery, err := provider.Check(ctx, req)
	result.Compatibility = discovery.Compatibility
	result.Available = discovery.Available
	result.Candidate = discovery.Candidate
	result.Regions = discovery.Regions
	result.Detail = discovery.Detail
	if err != nil {
		result.Error = err
		return result
	}
	result.Next = discovery.Next
	result.Blocked = discovery.Blocked
	return result
}

func Update(ctx context.Context, cfg *config.Config, configDir string, factory ProviderFactory, components []string) ([]ComponentResult, error) {
	if err := ValidateComponents(cfg, components); err != nil {
		return nil, err
	}
	providersByName := map[string]providers.VersionProvider{}
	names := make([]string, 0, len(cfg.Components))
	for name := range cfg.Components {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		component := cfg.Components[name]
		if component.Paused || len(components) > 0 && !containsString(components, name) {
			continue
		}
		provider, err := providerFor(factory, providersByName, component.Provider)
		if err != nil {
			err = fmt.Errorf("%s: %w", name, err)
			return []ComponentResult{{Name: name, Error: err}}, err
		}
		if validator, ok := provider.(providers.UpdateValidator); ok {
			if err := validator.ValidateUpdate(providers.UpdateRequest{Locations: component.Locations}); err != nil {
				err = fmt.Errorf("%s: %w", name, err)
				return []ComponentResult{{Name: name, Error: err}}, err
			}
		}
	}
	results, err := checkComponents(ctx, cfg, configDir, factory, components, true)
	if err != nil {
		return results, err
	}
	var failures []error
	for i, r := range results {
		if r.Paused || r.Next == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			results[i].Error = err
			return results, err
		}
		comp := cfg.Components[r.Name]
		// The constraint re-read resolves against the first target's file,
		// the same file discovery read it from.
		if comp.ConstraintVersionPath != "" {
			constraint, err := config.ReadCurrentVersion(resolveFilePath(configDir, comp.Targets[0].FilePath), comp.ConstraintVersionPath)
			if err != nil {
				results[i].Error = fmt.Errorf("re-reading constraint version before write: %w", err)
				failures = append(failures, results[i].Error)
				continue
			}
			if len(r.ConstraintVersions) == 0 || constraint != r.ConstraintVersions[0] {
				results[i].Error = fmt.Errorf("constraint %q changed since discovery (was %q, now %q); refusing to write", comp.ConstraintVersionPath, r.ConstraintVersions, constraint)
				failures = append(failures, results[i].Error)
				continue
			}
		}
		if err := writeTargets(configDir, comp.Targets, r.Current, r.Next); err != nil {
			results[i].Error = err
			failures = append(failures, err)
			continue
		}
		results[i].Updated = true
	}
	return results, errors.Join(failures...)
}

// writeTargets moves every target or none: all edits are validated before the
// first write, targets sharing a file compose their edits so each file is
// written once, and a failed write restores the files already written.
func writeTargets(configDir string, targets []config.Target, current, next string) error {
	type edit struct {
		path             string
		original, edited []byte
	}
	var edits []*edit
	byPath := map[string]*edit{}
	for _, target := range targets {
		path := config.CanonicalPath(resolveFilePath(configDir, target.FilePath))
		e, seen := byPath[path]
		if !seen {
			original, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("reading %s: %w", target.FilePath, err)
			}
			e = &edit{path: path, original: original, edited: original}
			byPath[path] = e
			edits = append(edits, e)
		}
		edited, err := config.EditVersion(e.edited, path, target.JsonPath, current, next)
		if err != nil {
			return fmt.Errorf("updating %s in %s: %w", target.JsonPath, target.FilePath, err)
		}
		e.edited = edited
	}
	for i, e := range edits {
		if err := config.WriteFile(e.path, e.edited); err != nil {
			failures := []error{fmt.Errorf("writing %s: %w", e.path, err)}
			for _, done := range edits[:i] {
				if restoreErr := config.WriteFile(done.path, done.original); restoreErr != nil {
					failures = append(failures, fmt.Errorf("%s was updated and could not be restored: %w", done.path, restoreErr))
				}
			}
			return errors.Join(failures...)
		}
	}
	return nil
}

func resolveFilePath(configDir, filePath string) string {
	if filepath.IsAbs(filePath) {
		return filePath
	}
	return filepath.Join(configDir, filePath)
}

func containsString(ss []string, s string) bool {
	for _, v := range ss {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}
