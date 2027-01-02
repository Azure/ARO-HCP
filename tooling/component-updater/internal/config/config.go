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

package config

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Components map[string]ComponentConfig `yaml:"components"`
}

type ComponentConfig struct {
	Provider  string   `yaml:"provider"`
	Paused    bool     `yaml:"paused"`
	Locations []string `yaml:"locations"`
	// Targets lists the files and JSON paths one bump reads and writes. Every
	// target must hold the same current value; the first target is primary:
	// ConstraintVersionPath resolves against its file.
	Targets []Target `yaml:"targets"`
	// ConstraintVersionPath points at a second configured value in the target
	// file that constrains candidate selection. Its meaning is
	// provider-specific (for azure-istio: the configured AKS version); the
	// live value is always included in the constraint set.
	ConstraintVersionPath string `yaml:"constraintVersionPath"`
	// ConstraintVersions lists additional constraint values a candidate must
	// satisfy, beyond the live value read from ConstraintVersionPath. Use it
	// to cover values pinned by out-of-repo overlays (for example sdp-pipelines
	// pinning INT/STG/PROD AKS below the in-repo default). Entries that drift
	// stale fail discovery instead of lingering silently: an entry equal to
	// the live value is rejected here, and providers fail when the current
	// version no longer satisfies a pinned entry.
	ConstraintVersions []string `yaml:"constraintVersions"`
}

type Target struct {
	JsonPath string `yaml:"jsonPath"`
	FilePath string `yaml:"filePath"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file %s: %w", path, err)
	}

	var cfg Config
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parsing config file %s: %w", path, err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("config file %s must contain exactly one YAML document", path)
	}
	if len(cfg.Components) == 0 {
		return nil, fmt.Errorf("at least one component is required")
	}

	// Names are visited in order so the reported error is deterministic.
	names := make([]string, 0, len(cfg.Components))
	for name := range cfg.Components {
		names = append(names, name)
	}
	sort.Strings(names)
	// Selection matches names case-insensitively, so two names that differ
	// only by case would both be selected by one --component.
	folded := map[string]string{}
	for _, name := range names {
		if other, exists := folded[strings.ToLower(name)]; exists {
			return nil, fmt.Errorf("components %q and %q differ only by case", other, name)
		}
		folded[strings.ToLower(name)] = name
		if err := validateComponent(name, cfg.Components[name]); err != nil {
			return nil, err
		}
	}

	// Two bumpers must never fight over one field, and one component must not
	// list a field twice. Targets are keyed by canonical path, so two
	// spellings of one file are the same target.
	type field struct{ file, jsonPath string }
	claimed := map[field]string{}
	for _, name := range names {
		for _, target := range cfg.Components[name].Targets {
			file := target.FilePath
			if !filepath.IsAbs(file) {
				file = filepath.Join(filepath.Dir(path), file)
			}
			key := field{file: CanonicalPath(file), jsonPath: target.JsonPath}
			owner, exists := claimed[key]
			switch {
			case !exists:
				claimed[key] = name
			case owner == name:
				return nil, fmt.Errorf("component %q lists the target %s in %s twice", name, target.JsonPath, target.FilePath)
			default:
				return nil, fmt.Errorf("components %q and %q share the target %s in %s; one field belongs to one bumper", owner, name, target.JsonPath, target.FilePath)
			}
		}
	}

	return &cfg, nil
}

func validateComponent(name string, comp ComponentConfig) error {
	if len(comp.Targets) < 1 {
		return fmt.Errorf("component %q: at least one target is required", name)
	}
	for i, t := range comp.Targets {
		if t.JsonPath == "" {
			return fmt.Errorf("component %q target[%d]: jsonPath is required", name, i)
		}
		if t.FilePath == "" {
			return fmt.Errorf("component %q target[%d]: filePath is required", name, i)
		}
	}

	switch comp.Provider {
	case "azure-istio":
		if len(comp.Locations) == 0 {
			return fmt.Errorf("component %q: at least one location is required", name)
		}
		if comp.ConstraintVersionPath == "" {
			return fmt.Errorf("component %q: constraintVersionPath is required", name)
		}
		seenVersions := map[string]bool{}
		for _, version := range comp.ConstraintVersions {
			if strings.TrimSpace(version) == "" {
				return fmt.Errorf("component %q: constraintVersions must not contain empty entries", name)
			}
			if seenVersions[version] {
				return fmt.Errorf("component %q: duplicate constraintVersions entry %q", name, version)
			}
			seenVersions[version] = true
		}
		seen := map[string]bool{}
		for _, location := range comp.Locations {
			if strings.TrimSpace(location) == "" || seen[location] {
				return fmt.Errorf("component %q: empty or duplicate location %q", name, location)
			}
			seen[location] = true
		}
		return nil
	case "":
		return fmt.Errorf("component %q: unsupported provider %q", name, comp.Provider)
	default:
		// Unknown providers are rejected at load time so typos fail closed.
		// Register new providers in providers.New and add a case here for
		// provider-specific required fields (locations, compatibility paths, etc.).
		return fmt.Errorf("component %q: unsupported provider %q", name, comp.Provider)
	}
}

func ReadCurrentVersion(filePath, jsonPath string) (string, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", filePath, err)
	}

	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return "", fmt.Errorf("parsing %s: %w", filePath, err)
	}

	node := findNode(&root, strings.Split(jsonPath, "."))
	if node == nil {
		return "", fmt.Errorf("path %q not found in %s", jsonPath, filePath)
	}
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" || node.Value == "" {
		return "", fmt.Errorf("path %q in %s must be a nonempty string scalar", jsonPath, filePath)
	}
	return node.Value, nil
}

func findNode(node *yaml.Node, parts []string) *yaml.Node {
	if len(parts) == 0 {
		return node
	}
	if node.Kind == yaml.DocumentNode {
		if len(node.Content) == 0 {
			return nil
		}
		return findNode(node.Content[0], parts)
	}
	if node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i < len(node.Content)-1; i += 2 {
		if node.Content[i].Value == parts[0] {
			return findNode(node.Content[i+1], parts[1:])
		}
	}
	return nil
}

// WriteVersion edits one target in place.
func WriteVersion(filePath, jsonPath, expected, newValue string) error {
	updated, err := PrepareVersion(filePath, jsonPath, expected, newValue)
	if err != nil {
		return err
	}
	return WriteFile(filePath, updated)
}

// PrepareVersion returns the target file's content with the version edited,
// without writing it, so a multi-target bump validates every edit first.
func PrepareVersion(filePath, jsonPath, expected, newValue string) ([]byte, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", filePath, err)
	}
	return EditVersion(data, filePath, jsonPath, expected, newValue)
}

// EditVersion edits the version in data, the content of filePath, so several
// targets in one file can compose their edits before a single write.
func EditVersion(data []byte, filePath, jsonPath, expected, newValue string) ([]byte, error) {

	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", filePath, err)
	}

	node := findNode(&root, strings.Split(jsonPath, "."))
	if node == nil {
		return nil, fmt.Errorf("path %q not found in %s", jsonPath, filePath)
	}
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" || node.Value != expected {
		return nil, fmt.Errorf("path %q changed since discovery or is not a string scalar", jsonPath)
	}
	if node.Value == newValue {
		return data, nil
	}
	lines := strings.Split(string(data), "\n")
	lineIdx := node.Line - 1
	if lineIdx < 0 || lineIdx >= len(lines) {
		return nil, fmt.Errorf("line %d out of range in %s", node.Line, filePath)
	}

	line := []rune(lines[lineIdx])
	start := node.Column - 1
	if start < 0 || start >= len(line) {
		return nil, fmt.Errorf("invalid scalar position for %q", jsonPath)
	}
	oldToken, newToken := node.Value, newValue
	switch node.Style {
	case yaml.DoubleQuotedStyle:
		oldToken, newToken = strconv.Quote(node.Value), strconv.Quote(newValue)
	case yaml.SingleQuotedStyle:
		oldToken = "'" + strings.ReplaceAll(node.Value, "'", "''") + "'"
		newToken = "'" + strings.ReplaceAll(newValue, "'", "''") + "'"
	case 0:
	default:
		return nil, fmt.Errorf("unsupported scalar style for %q", jsonPath)
	}
	if !strings.HasPrefix(string(line[start:]), oldToken) {
		return nil, fmt.Errorf("unsupported scalar encoding for %q", jsonPath)
	}
	lines[lineIdx] = string(line[:start]) + newToken + string(line[start+len([]rune(oldToken)):])
	updated := []byte(strings.Join(lines, "\n"))
	var verified yaml.Node
	if err := yaml.Unmarshal(updated, &verified); err != nil {
		return nil, fmt.Errorf("validating edited YAML: %w", err)
	}
	value := findNode(&verified, strings.Split(jsonPath, "."))
	if value == nil || value.Tag != "!!str" || value.Value != newValue {
		return nil, fmt.Errorf("edited YAML does not contain expected version at %q", jsonPath)
	}
	return updated, nil
}

// WriteFile atomically replaces filePath with data, keeping its mode.
func WriteFile(filePath string, updated []byte) error {
	info, err := os.Stat(filePath)
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(filePath), ".component-updater-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer func() {
		_ = os.Remove(tempPath)
	}()
	if _, err := temp.Write(updated); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Chmod(info.Mode().Perm()); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, filePath); err != nil {
		return fmt.Errorf("replacing %s: %w", filePath, err)
	}
	return nil
}

// CanonicalPath returns path absolute, cleaned and with symlinks resolved, so
// two spellings of one file compare equal. A file that does not exist yet is
// resolved through its directory.
func CanonicalPath(path string) string {
	absolute, err := filepath.Abs(path)
	if err != nil {
		absolute = filepath.Clean(path)
	}
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		return resolved
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(absolute)); err == nil {
		return filepath.Join(dir, filepath.Base(absolute))
	}
	return absolute
}
