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

package dependabot

import (
	"bytes"
	"context"
	"path"

	"golang.org/x/mod/modfile"
)

// NativeGoSiblingFamilies identifies a rejected Go source's scope without authorizing it for publication.
func (p *NativePublisher) nativeGoSiblingFamilies(ctx context.Context, snapshot nativePublicationSnapshot) map[string]bool {
	var manifests []string
	modules := map[string]bool{}
	var checksumDirs []string
	for _, file := range snapshot.files {
		if nativePublicationSiblingEcosystem(file) != "go" {
			return nil
		}
		filename := file.GetFilename()
		switch path.Base(filename) {
		case "go.mod":
			manifests = append(manifests, filename)
			modules[path.Dir(filename)] = true
		case "go.sum":
			checksumDirs = append(checksumDirs, path.Dir(filename))
		default:
			return nil
		}
	}
	if len(manifests) == 0 {
		return nil
	}
	for _, dir := range checksumDirs {
		if !modules[dir] {
			return nil
		}
	}
	base, err := p.nativePublicationMergeBase(ctx, snapshot.pull)
	if err != nil {
		return nil
	}
	families := map[string]bool{}
	for _, filename := range manifests {
		before, err := p.nativePublicationContent(ctx, base, filename)
		if err != nil {
			return nil
		}
		after, err := p.nativePublicationContent(ctx, snapshot.pull.GetHead().GetSHA(), filename)
		if err != nil || !nativeGoManifestFamilies(families, filename, before, after) {
			return nil
		}
	}
	return families
}

// NativeGoManifestFamilies records changed requirements only when other directives, except the Go minimum, match.
func nativeGoManifestFamilies(families map[string]bool, filename, before, after string) bool {
	left, err := modfile.Parse(filename, []byte(before), nil)
	if err != nil {
		return false
	}
	right, err := modfile.Parse(filename, []byte(after), nil)
	if err != nil || left.Module == nil || right.Module == nil {
		return false
	}
	old := make(map[string]*modfile.Require, len(left.Require))
	for _, require := range left.Require {
		if old[require.Mod.Path] != nil {
			return false
		}
		old[require.Mod.Path] = require
	}
	seen := make(map[string]bool, len(right.Require))
	for _, require := range right.Require {
		pkg := require.Mod.Path
		if seen[pkg] {
			return false
		}
		seen[pkg] = true
		previous := old[pkg]
		if previous == nil || previous.Mod.Version != require.Mod.Version || previous.Indirect != require.Indirect {
			families[nativeUpgradeFamily("go", pkg)] = true
		}
		delete(old, pkg)
	}
	for pkg := range old {
		families[nativeUpgradeFamily("go", pkg)] = true
	}
	for _, file := range []*modfile.File{left, right} {
		file.DropGoStmt()
		file.SetRequire(nil)
		file.Cleanup()
	}
	return bytes.Equal(modfile.Format(left.Syntax), modfile.Format(right.Syntax))
}

// NativeGoSiblingDisjoint requires positive, complete family evidence; unknown scope still blocks.
func nativeGoSiblingDisjoint(families map[string]bool, family string) bool {
	return len(families) != 0 && !families[family]
}
