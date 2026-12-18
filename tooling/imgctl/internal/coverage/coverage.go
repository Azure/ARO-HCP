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

// Package coverage verifies that every committed image digest in the configured
// target files is written by an image-updater component or declared unmanaged.
package coverage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/config"
	imageyaml "github.com/Azure/ARO-HCP/tooling/imgctl/internal/yaml"
)

// Report summarizes the image fields found in the target files.
type Report struct {
	// Files is the number of distinct target files that were checked.
	Files int
	// Digests is the number of nonempty digest and sha fields in image objects.
	Digests int
	// Managed is the number of digests written by a component.
	Managed int
	// Unmanaged is the number of digest and sha fields covered by the allowlist.
	Unmanaged int
}

// Check checks the coverage of each committed digest or sha in the updater's
// target files. Like the updater, it resolves relative files from the working directory.
func Check(cfg *config.Config) (Report, error) {
	targets, files, err := collectTargets(cfg)
	if err != nil {
		return Report{}, err
	}

	images, err := loadImages(files)
	if err != nil {
		return Report{}, err
	}

	managed, issues := checkTargets(targets, images)
	unmanaged, unmanagedIssues := checkUnmanaged(cfg.Unmanaged, managed, images)
	issues = append(issues, unmanagedIssues...)

	report := Report{Files: len(files)}
	for _, file := range files {
		for node, path := range images[file].paths {
			for _, field := range digestFields {
				value := imageyaml.FindPath(node, field)
				digest := committedValue(value)
				if digest == "" {
					continue
				}
				report.Digests++
				switch {
				case managed[value]:
					report.Managed++
				case unmanaged[node]:
					report.Unmanaged++
				default:
					issues = append(issues, fmt.Errorf("%s: image %s has %s %s but no component targets it (field %s.%s) and it is not listed as unmanaged", file, path, field, digest, path, field))
				}
			}
		}
	}

	if len(issues) > 0 {
		return Report{}, errors.Join(issues...)
	}
	return report, nil
}

// imageFile indexes image mappings by node identity so literal keys containing
// dots cannot collide with nested keys.
type imageFile struct {
	root  *yaml.Node
	paths map[*yaml.Node]string
}

// target is one file and jsonPath pair a component writes.
type target struct {
	file      string
	component string
	path      string
	imagePath string
	field     string
}

var digestFields = [...]string{"digest", "sha"}

// collectTargets validates the configured paths and collects their distinct files.
func collectTargets(cfg *config.Config) ([]target, []string, error) {
	var targets []target
	fileSet := map[string]struct{}{}

	var issues []error
	for _, name := range sortedComponentNames(cfg) {
		component := cfg.Images[name]
		for _, entry := range component.Targets {
			if strings.Contains(entry.JsonPath, "[") {
				issues = append(issues, fmt.Errorf("component %q: target %q uses a sequence path, which the updater cannot resolve", name, entry.JsonPath))
				continue
			}
			imagePath, field, ok := splitTargetPath(entry.JsonPath)
			if !ok {
				issues = append(issues, fmt.Errorf("component %q: target %q must end with .digest or .sha", name, entry.JsonPath))
				continue
			}
			if strings.TrimSpace(entry.FilePath) == "" {
				issues = append(issues, fmt.Errorf("component %q: target %q has no filePath", name, entry.JsonPath))
				continue
			}

			file := filepath.Clean(entry.FilePath)
			fileSet[file] = struct{}{}
			targets = append(targets, target{file: file, component: name, path: entry.JsonPath, imagePath: imagePath, field: field})
		}
	}

	issues = append(issues, checkTargetFiles(fileSet)...)

	files := make([]string, 0, len(fileSet))
	for file := range fileSet {
		files = append(files, file)
	}
	sort.Strings(files)

	return targets, files, errors.Join(issues...)
}

// checkTargetFiles confirms every target file exists.
func checkTargetFiles(files map[string]struct{}) []error {
	var issues []error
	for file := range files {
		info, err := os.Stat(file)
		if err != nil {
			issues = append(issues, fmt.Errorf("target file %s: %w", file, err))
			continue
		}
		if info.IsDir() {
			issues = append(issues, fmt.Errorf("target file %s is a directory", file))
		}
	}
	return issues
}

// splitTargetPath splits a jsonPath into the image object path and the field it
// writes.
func splitTargetPath(jsonPath string) (imagePath, field string, ok bool) {
	index := strings.LastIndexByte(jsonPath, '.')
	if index <= 0 {
		return "", "", false
	}
	field = jsonPath[index+1:]
	return jsonPath[:index], field, field == "digest" || field == "sha"
}

// loadImages parses each target file once for both discovery and path resolution.
func loadImages(files []string) (map[string]imageFile, error) {
	images := make(map[string]imageFile, len(files))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("read target file %s: %w", file, err)
		}

		var document yaml.Node
		if err := yaml.Unmarshal(data, &document); err != nil {
			return nil, fmt.Errorf("parse target file %s: %w", file, err)
		}

		fileImages := imageFile{root: &document, paths: map[*yaml.Node]string{}}
		walkImages(&fileImages, &document, nil)
		images[file] = fileImages
	}

	return images, nil
}

// walkImages records image mappings without flattening literal keys for lookup.
func walkImages(file *imageFile, node *yaml.Node, path []string) {
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			walkImages(file, child, path)
		}
	case yaml.MappingNode:
		if isImageNode(node) && inheritsImageShape(file.root, path) {
			file.paths[node] = strings.Join(path, ".")
			return
		}
		for index := 0; index+1 < len(node.Content); index += 2 {
			walkImages(file, node.Content[index+1], append(path, node.Content[index].Value))
		}
	case yaml.SequenceNode:
		for index, child := range node.Content {
			walkImages(file, child, append(path, fmt.Sprintf("[%d]", index)))
		}
	}
}

// isImageNode recognizes full image references and partial image overrides.
func isImageNode(node *yaml.Node) bool {
	return hasOnlyImageKeys(node) && (imageyaml.FindPath(node, "repository") != nil ||
		imageyaml.FindPath(node, "digest") != nil || imageyaml.FindPath(node, "sha") != nil)
}

// hasOnlyImageKeys reports whether a mapping contains only image properties.
// A missing or non-mapping layer contributes no properties to the image mapping.
func hasOnlyImageKeys(node *yaml.Node) bool {
	if node == nil || node.Kind != yaml.MappingNode {
		return true
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		switch node.Content[index].Value {
		case "registry", "repository", "digest", "sha", "tag":
		default:
			return false
		}
	}
	return true
}

// inheritsImageShape rejects overrides of non-image mappings: inherited keys
// survive the layer merge even if an override only sets digest or sha.
func inheritsImageShape(root *yaml.Node, path []string) bool {
	if len(path) < 4 || path[0] != "clouds" {
		return true
	}

	var start int
	switch {
	case path[2] == "defaults":
		start = 3
	case len(path) > 5 && path[2] == "environments" && path[4] == "defaults":
		start = 5
	case len(path) > 6 && path[2] == "environments" && path[4] == "regions":
		start = 6
	default:
		return true
	}

	suffix := path[start:]
	if !hasOnlyImageKeys(imageyaml.FindPath(imageyaml.FindPath(root, "defaults"), suffix...)) {
		return false
	}
	if start >= 5 && !hasOnlyImageKeys(imageyaml.FindPath(imageyaml.FindPath(root, "clouds", path[1], "defaults"), suffix...)) {
		return false
	}
	return start != 6 || hasOnlyImageKeys(imageyaml.FindPath(imageyaml.FindPath(root, "clouds", path[1], "environments", path[3], "defaults"), suffix...))
}

// committedValue returns the text of a populated scalar digest or sha field.
func committedValue(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.ScalarNode || node.Tag == "!!null" {
		return ""
	}
	return strings.TrimSpace(node.Value)
}

// checkTargets resolves each target exactly as the editor does and records the
// specific scalar that the updater writes.
func checkTargets(targets []target, images map[string]imageFile) (map[*yaml.Node]bool, []error) {
	managed := map[*yaml.Node]bool{}
	var issues []error
	for _, entry := range targets {
		file := images[entry.file]
		parent := imageyaml.FindPath(file.root, strings.Split(entry.imagePath, ".")...)
		if _, ok := file.paths[parent]; !ok {
			issues = append(issues, fmt.Errorf("component %q: target %s:%s does not point at an image object", entry.component, entry.file, entry.imagePath))
			continue
		}
		field := imageyaml.FindPath(parent, entry.field)
		if field == nil || field.Kind != yaml.ScalarNode {
			issues = append(issues, fmt.Errorf("component %q: target %s must be a scalar %s field", entry.component, entry.path, entry.field))
			continue
		}
		managed[field] = true
	}
	return managed, issues
}

// checkUnmanaged verifies that each exception names an image with populated
// fields and does not overlap a component target.
func checkUnmanaged(entries []config.UnmanagedImage, managed map[*yaml.Node]bool, images map[string]imageFile) (map[*yaml.Node]bool, []error) {
	var issues []error
	seen := map[string]bool{}
	unmanaged := map[*yaml.Node]bool{}
	for _, entry := range entries {
		file := filepath.Clean(entry.File)
		key := file + ":" + entry.Path
		if seen[key] {
			issues = append(issues, fmt.Errorf("unmanaged entry %s is listed more than once", key))
			continue
		}
		seen[key] = true

		index := images[file]
		parent := imageyaml.FindPath(index.root, strings.Split(entry.Path, ".")...)
		_, isImage := index.paths[parent]
		digest := imageyaml.FindPath(parent, "digest")
		sha := imageyaml.FindPath(parent, "sha")
		switch {
		case entry.File == "":
			issues = append(issues, fmt.Errorf("unmanaged entry %s has no file", entry.Path))
		case entry.Path == "":
			issues = append(issues, fmt.Errorf("unmanaged entry %s has no path", entry.File))
		case strings.TrimSpace(entry.Reason) == "":
			issues = append(issues, fmt.Errorf("unmanaged entry %s has no reason", key))
		case !isImage:
			issues = append(issues, fmt.Errorf("unmanaged entry %s does not point at an image object", key))
		case managed[digest] || managed[sha]:
			issues = append(issues, fmt.Errorf("unmanaged entry %s is also targeted by a component", key))
		case committedValue(digest) == "" && committedValue(sha) == "":
			issues = append(issues, fmt.Errorf("unmanaged entry %s has no populated digest or sha", key))
		default:
			unmanaged[parent] = true
		}
	}
	return unmanaged, issues
}

// sortedComponentNames returns the component names in a stable order.
func sortedComponentNames(cfg *config.Config) []string {
	names := make([]string, 0, len(cfg.Images))
	for name := range cfg.Images {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
