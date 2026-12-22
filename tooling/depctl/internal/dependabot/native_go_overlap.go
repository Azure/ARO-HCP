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
	"slices"

	"golang.org/x/mod/modfile"
)

// NativeGoSiblingTargets identifies changed families and matching pins without authorizing the source for publication.
func (p *NativePublisher) nativeGoSiblingTargets(ctx context.Context, snapshot nativePublicationSnapshot) (map[string]string, error) {
	var manifests, checksums []string
	modules := map[string]bool{}
	for _, file := range snapshot.files {
		if nativePublicationSiblingEcosystem(file) != "go" {
			return nil, nil
		}
		filename := file.GetFilename()
		switch path.Base(filename) {
		case "go.mod":
			manifests = append(manifests, filename)
			modules[path.Dir(filename)] = true
		case "go.sum":
			checksums = append(checksums, filename)
		default:
			return nil, nil
		}
	}
	if len(manifests) == 0 {
		return nil, nil
	}
	for _, filename := range checksums {
		if !modules[path.Dir(filename)] {
			return nil, nil
		}
	}
	base, err := p.nativePublicationMergeBase(ctx, snapshot.pull)
	if err != nil {
		return nil, err
	}
	head := snapshot.pull.GetHead().GetSHA()
	targets := map[string]string{}
	for _, filename := range manifests {
		before, err := p.nativePublicationContent(ctx, base, filename)
		if err != nil {
			return nil, err
		}
		after, err := p.nativePublicationContent(ctx, head, filename)
		if err != nil {
			return nil, err
		}
		if !nativeGoManifestTargets(targets, filename, before, after) {
			return nil, nil
		}
	}
	for _, filename := range checksums {
		if err := p.nativePublicationValidateChecksums(ctx, filename, base, head); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

// NativeGoManifestTargets records Go families and their agreed pins when other directives, except the Go minimum, match.
func nativeGoManifestTargets(targets map[string]string, filename, before, after string) bool {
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
			family := nativeUpgradeFamily("go", pkg)
			// A version identifies an exact package only for a single-module family.
			target := ""
			if family == pkg && previous != nil && previous.Indirect == require.Indirect {
				target = require.Mod.Version
			}
			if recorded, ok := targets[family]; ok && recorded != target {
				target = ""
			}
			targets[family] = target
		}
		delete(old, pkg)
	}
	for pkg := range old {
		targets[nativeUpgradeFamily("go", pkg)] = ""
	}
	for _, file := range [2]*modfile.File{left, right} {
		// Filter the syntax directly so modfile does not sort or deduplicate other directives.
		file.Syntax.Stmt = slices.DeleteFunc(file.Syntax.Stmt, func(expr modfile.Expr) bool {
			switch stmt := expr.(type) {
			case *modfile.Line:
				return stmt.Token[0] == "go" || stmt.Token[0] == "require"
			case *modfile.LineBlock:
				return stmt.Token[0] == "require"
			default:
				return false
			}
		})
	}
	return bytes.Equal(modfile.Format(left.Syntax), modfile.Format(right.Syntax))
}

// NativeGoSiblingCompatible accepts a disjoint family or an exact matching pin; unknown scope still blocks.
func nativeGoSiblingCompatible(targets map[string]string, family, target string) bool {
	version, overlaps := targets[family]
	return len(targets) != 0 && (!overlaps || version != "" && version == target)
}
