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
)

// Report summarizes the image fields found in the target files.
type Report struct {
	// Files is the number of distinct target files that were checked.
	Files int
	// Digests is the number of image objects with a digest or sha value.
	Digests int
	// Managed is the number of digests written by a component.
	Managed int
	// Unmanaged is the number of digests declared in the unmanaged list.
	Unmanaged int
}

// Check loads every file referenced by a component target and verifies that
// each image object with a committed digest or sha value is either written by a
// target or listed in the unmanaged allowlist. Relative target paths resolve
// from baseDir, the directory that holds the image-updater configuration.
func Check(cfg *config.Config) (Report, error) {
	targets, files, err := collectTargets(cfg)
	if err != nil {
		return Report{}, err
	}

	images, err := loadImages(files)
	if err != nil {
		return Report{}, err
	}

	issues := checkTargets(targets, images)
	issues = append(issues, checkUnmanaged(cfg.Unmanaged, targets, images)...)

	report := Report{Files: len(files)}
	for _, file := range files {
		for _, image := range images[file] {
			if image.Digest == "" {
				continue
			}
			report.Digests++
			switch {
			case targets.hasImage(file, image.Path):
				report.Managed++
			case unmanagedContains(cfg.Unmanaged, file, image.Path):
				report.Unmanaged++
			default:
				issues = append(issues, fmt.Errorf("%s: image %s has digest %s but no component targets it and it is not listed as unmanaged", file, image.Path, image.Digest))
			}
		}
	}

	if len(issues) > 0 {
		return Report{}, errors.Join(issues...)
	}

	return report, nil
}

// image is one registry/repository object found in a target file.
type image struct {
	File       string
	Path       string
	Digest     string
	HasDigest  bool
	DigestText bool
	HasSHA     bool
	SHAText    bool
}

// target is one file and jsonPath pair a component writes.
type target struct {
	File     string
	JsonPath string
	Image    string
	Field    string
}

// targetSet indexes targets by file and full jsonPath, plus a separate
// image-level index used for coverage.
type targetSet struct {
	byPath  map[string]map[string]target
	byImage map[string]map[string]struct{}
}

// hasImage reports whether a component writes any field of the image.
func (t targetSet) hasImage(file, imagePath string) bool {
	byImage, ok := t.byImage[file]
	if !ok {
		return false
	}
	_, ok = byImage[imagePath]
	return ok
}

// add records a target under its file and full jsonPath, and its image path.
func (t targetSet) add(file, imagePath string, entry target) {
	byPath, ok := t.byPath[file]
	if !ok {
		byPath = map[string]target{}
		t.byPath[file] = byPath
	}
	byPath[entry.JsonPath] = entry

	byImage, ok := t.byImage[file]
	if !ok {
		byImage = map[string]struct{}{}
		t.byImage[file] = byImage
	}
	byImage[imagePath] = struct{}{}
}

// collectTargets validates the component targets and returns them indexed by
// file, together with the distinct files that must be loaded.
func collectTargets(cfg *config.Config) (targetSet, []string, error) {
	targets := targetSet{byPath: map[string]map[string]target{}, byImage: map[string]map[string]struct{}{}}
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
			targets.add(file, imagePath, target{File: file, JsonPath: entry.JsonPath, Image: name, Field: field})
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
		info, err := os.Stat(resolveFile(file))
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

// resolveFile resolves a target file next to baseDir, preserving absolute paths.
// resolveFile returns the path the updater opens: absolute paths as-is and
// relative paths against the working directory.
func resolveFile(file string) string {
	return file
}

// splitTargetPath splits a jsonPath into the image object path and the field it
// writes.
func splitTargetPath(jsonPath string) (imagePath, field string, ok bool) {
	for _, suffix := range []string{".digest", ".sha"} {
		if !strings.HasSuffix(jsonPath, suffix) {
			continue
		}
		imagePath = strings.TrimSuffix(jsonPath, suffix)
		if imagePath == "" {
			return "", "", false
		}
		return imagePath, strings.TrimPrefix(suffix, "."), true
	}
	return "", "", false
}

// loadImages parses every target file and returns its image objects indexed by
// file and dotted path.
func loadImages(files []string) (map[string]map[string]image, error) {
	images := make(map[string]map[string]image, len(files))
	for _, file := range files {
		data, err := os.ReadFile(resolveFile(file))
		if err != nil {
			return nil, fmt.Errorf("read target file %s: %w", file, err)
		}

		var document yaml.Node
		if err := yaml.Unmarshal(data, &document); err != nil {
			return nil, fmt.Errorf("parse target file %s: %w", file, err)
		}

		fileImages := map[string]image{}
		walkImages(&document, "", file, fileImages)
		images[file] = fileImages
	}

	return images, nil
}

// walkImages records every mapping that carries a registry and a repository.
func walkImages(node *yaml.Node, path, file string, images map[string]image) {
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			walkImages(child, path, file, images)
		}
	case yaml.MappingNode:
		if isImageNode(node) {
			digest, digestText, hasDigest := scalarValue(node, "digest")
			sha, shaText, hasSHA := scalarValue(node, "sha")
			if digest == "" {
				digest = sha
			}
			images[path] = image{
				File:       file,
				Path:       path,
				Digest:     digest,
				HasDigest:  hasDigest,
				DigestText: digestText,
				HasSHA:     hasSHA,
				SHAText:    shaText,
			}
			return
		}
		for index := 0; index+1 < len(node.Content); index += 2 {
			walkImages(node.Content[index+1], joinPath(path, node.Content[index].Value), file, images)
		}
	case yaml.SequenceNode:
		for index, child := range node.Content {
			walkImages(child, fmt.Sprintf("%s[%d]", path, index), file, images)
		}
	}
}

// imageKeys are the only keys a container image mapping carries.
var imageKeys = map[string]struct{}{
	"registry":   {},
	"repository": {},
	"digest":     {},
	"sha":        {},
	"tag":        {},
}

// isImageNode reports whether a mapping is an image reference. A full image
// carries a repository with a digest or sha, and every image shape in the
// schema is limited to the image keys. A partial override carries only a digest
// or sha, inheriting the rest from a broader layer.
func isImageNode(node *yaml.Node) bool {
	hasReference := false
	for index := 0; index+1 < len(node.Content); index += 2 {
		key := node.Content[index].Value
		if _, ok := imageKeys[key]; !ok {
			return false
		}
		if key == "repository" || key == "digest" || key == "sha" {
			hasReference = true
		}
	}
	return hasReference
}

// scalarValue returns a field's text when it is a non-empty scalar, and whether
// the field exists and is scalar.
func scalarValue(node *yaml.Node, key string) (value string, text, exists bool) {
	found, ok := mappingValue(node, key)
	if !ok {
		return "", false, false
	}
	if found.Kind != yaml.ScalarNode {
		return "", false, true
	}
	trimmed := strings.TrimSpace(found.Value)
	if trimmed == "" {
		return "", true, true
	}
	return trimmed, true, true
}

// mappingValue returns the value stored under a mapping key.
func mappingValue(node *yaml.Node, key string) (*yaml.Node, bool) {
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			return node.Content[index+1], true
		}
	}
	return nil, false
}

// joinPath appends a mapping key to a dotted path.
func joinPath(parent, key string) string {
	if parent == "" {
		return key
	}
	return parent + "." + key
}

// checkTargets verifies that each target points at an existing, scalar digest
// or sha field of an image object.
func checkTargets(targets targetSet, images map[string]map[string]image) []error {
	var issues []error
	for file, byPath := range targets.byPath {
		for _, entry := range byPath {
			imagePath, _, _ := splitTargetPath(entry.JsonPath)
			found, ok := images[file][imagePath]
			if !ok {
				issues = append(issues, fmt.Errorf("component %q: target %s:%s does not point at an image object", entry.Image, file, imagePath))
				continue
			}
			if !found.hasText(entry.Field) {
				issues = append(issues, fmt.Errorf("component %q: target %s must be a scalar %s field", entry.Image, entry.JsonPath, entry.Field))
			}
		}
	}
	return issues
}

// hasText reports whether the image carries a scalar digest or sha field.
func (i image) hasText(field string) bool {
	switch field {
	case "digest":
		return i.HasDigest && i.DigestText
	case "sha":
		return i.HasSHA && i.SHAText
	default:
		return false
	}
}

// checkUnmanaged validates the unmanaged allowlist entries.
func checkUnmanaged(entries []config.UnmanagedImage, targets targetSet, images map[string]map[string]image) []error {
	var issues []error
	seen := map[string]struct{}{}
	for _, entry := range entries {
		file := filepath.Clean(entry.File)
		key := file + ":" + entry.Path
		if _, duplicate := seen[key]; duplicate {
			issues = append(issues, fmt.Errorf("unmanaged entry %s is listed more than once", key))
			continue
		}
		seen[key] = struct{}{}

		switch {
		case entry.File == "":
			issues = append(issues, fmt.Errorf("unmanaged entry %s has no file", entry.Path))
		case entry.Path == "":
			issues = append(issues, fmt.Errorf("unmanaged entry %s has no path", entry.File))
		case strings.TrimSpace(entry.Reason) == "":
			issues = append(issues, fmt.Errorf("unmanaged entry %s has no reason", key))
		case targets.hasImage(file, entry.Path):
			issues = append(issues, fmt.Errorf("unmanaged entry %s is also targeted by a component", key))
		case images[file][entry.Path].File == "":
			issues = append(issues, fmt.Errorf("unmanaged entry %s does not point at an image object", key))
		}
	}
	return issues
}

// unmanagedContains reports whether the allowlist covers the image.
func unmanagedContains(entries []config.UnmanagedImage, file, path string) bool {
	for _, entry := range entries {
		if filepath.Clean(entry.File) == file && entry.Path == path {
			return true
		}
	}
	return false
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
