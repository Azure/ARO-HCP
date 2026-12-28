// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law and agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package dependabot

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/parser"
)

type nativeDockerMode uint8

const (
	nativeDockerCoverage nativeDockerMode = iota
	nativeDockerStageChanges
	nativeDockerSiblingScope
)

// NativeDockerVersions records digest-pinned base images by stage.
func nativeDockerVersions(filename, text string) (nativeVersionSet, error) {
	versions, _, err := nativeParseDocker(filename, text, nativeDockerCoverage, nil)
	return versions, err
}

// NativeParseDocker records FROM pins and rewrites only digest tokens, masking them for comparisons when no targets are supplied.
func nativeParseDocker(filename, text string, mode nativeDockerMode, targets map[string]string) (nativeVersionSet, string, error) {
	parsed, err := parser.Parse(strings.NewReader(text))
	if err != nil {
		return nil, "", nativeReject("cannot parse Dockerfile " + filename + ": " + err.Error())
	}
	mask := mode != nativeDockerCoverage
	var lines []string
	if mask {
		lines = strings.SplitAfter(text, "\n")
	}
	versions := nativeVersionSet{}
	var locations map[string]*parser.Node
	if mask && targets == nil {
		locations = make(map[string]*parser.Node)
	}
	seen := map[string]bool{}
	for _, node := range parsed.AST.Children {
		if !strings.EqualFold(node.Value, "FROM") || node.Next == nil {
			continue
		}
		image := node.Next.Value
		ref := nativeDockerRef.FindStringSubmatch(image)
		if ref == nil {
			continue
		}
		if targets != nil {
			if digest, ok := targets[image]; ok {
				if !rewriteDockerDigest(lines[node.StartLine-1:node.EndLine], image, ref[1]+"@"+digest, parsed.EscapeToken) {
					return nil, "", nativeReject("cannot replace FROM digest in " + filename)
				}
				seen[image] = true
			}
			continue
		}
		stage := "platform:"
		for _, flag := range node.Flags {
			if platform, ok := strings.CutPrefix(flag, "--platform="); ok {
				stage += platform
				break
			}
		}
		if as := node.Next.Next; as != nil && strings.EqualFold(as.Value, "AS") && as.Next != nil {
			stage = "as:" + strings.ToLower(as.Next.Value)
		}
		if mode == nativeDockerSiblingScope {
			// Scope compares two otherwise byte-identical files, not stages on main.
			stage = strconv.Itoa(node.StartLine)
		}
		key := []string{filename, stage, ref[1]}
		id := nativeKey(key)
		if _, exists := versions[id]; exists {
			// Keep ambiguous pins out of coverage and leave their bytes unmasked.
			versions[id] = nativeVersion{}
			continue
		}
		versions[id] = nativeVersion{Key: key, Package: ref[1], Version: ref[2], Direct: true}
		if mask {
			locations[id] = node
		}
	}
	if targets != nil && len(seen) != len(targets) {
		return nil, "", nativeReject("requested FROM pin missing from " + filename)
	}
	for id, version := range versions {
		if version.Key == nil {
			delete(versions, id)
			continue
		}
		if mask {
			node := locations[id]
			rewriteDockerDigest(lines[node.StartLine-1:node.EndLine], node.Next.Value, version.Package+"@sha256:<digest>", parsed.EscapeToken)
		}
	}
	return versions, strings.Join(lines, ""), nil
}

// Rewrite a FROM image token without consuming its line ending or continuation.
func rewriteDockerDigest(lines []string, image, replacement string, escape rune) bool {
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		tokens := line
		if i < len(lines)-1 {
			tokens = strings.TrimSuffix(strings.TrimRight(line, " \t\r\n"), string(escape))
		}
		for field := range strings.FieldsSeq(tokens) {
			if field == image && strings.Count(line, image) == 1 {
				lines[i] = strings.Replace(line, image, replacement, 1)
				return true
			}
		}
	}
	return false
}

// NativeDockerChanges records digest transitions and rejects every other Dockerfile edit.
func nativeDockerChanges(filename, before, after string, mode nativeDockerMode) ([]map[string]any, error) {
	old, maskedBefore, err := nativeParseDocker(filename, before, mode, nil)
	if err != nil {
		return nil, err
	}
	current, maskedAfter, err := nativeParseDocker(filename, after, mode, nil)
	if err != nil {
		return nil, err
	}
	if maskedBefore != maskedAfter || len(old) != len(current) {
		return nil, nativeReject("Dockerfile changed outside FROM digest updates")
	}
	var changed []string
	for key, left := range old {
		right, ok := current[key]
		if !ok {
			return nil, nativeReject("Docker base image stage changed")
		}
		if left.Version != right.Version {
			changed = append(changed, key)
		}
	}
	slices.Sort(changed)
	var result []map[string]any
	for _, key := range changed {
		left, right := old[key], current[key]
		result = append(result, map[string]any{"ecosystem": "docker", "package": left.Package, "old": left.Version, "target": right.Version, "manifest": filename, "direct": true, "key": left.Key})
	}
	if len(result) == 0 {
		return nil, nativeReject("no Docker base image digest upgrade")
	}
	return result, nil
}

// NativeDockerSiblingImages identifies digest-only changes without authorizing any stage updates.
func (p *NativePublisher) nativeDockerSiblingImages(ctx context.Context, snapshot nativePublicationSnapshot) (map[string]bool, error) {
	if len(snapshot.files) == 0 {
		return nil, nil
	}
	for _, file := range snapshot.files {
		if nativePublicationSiblingEcosystem(file) != "docker" {
			return nil, nil
		}
	}
	base, err := p.nativePublicationMergeBase(ctx, snapshot.pull)
	if err != nil {
		return nil, err
	}
	head := snapshot.pull.GetHead().GetSHA()
	images := map[string]bool{}
	for _, file := range snapshot.files {
		filename := file.GetFilename()
		before, err := p.nativePublicationContent(ctx, base, filename)
		if err != nil {
			return nil, err
		}
		after, err := p.nativePublicationContent(ctx, head, filename)
		if err != nil {
			return nil, err
		}
		changes, err := nativeDockerChanges(filename, before, after, nativeDockerSiblingScope)
		if err != nil {
			return nil, nil
		}
		for _, change := range changes {
			images[change["package"].(string)] = true
		}
	}
	return images, nil
}

// NativeVerifyDockerChanges allows only exact stage transitions requested by selected source PRs.
func nativeVerifyDockerChanges(changes []map[string]any, sources []any) error {
	type transition struct{ stage, old, target string }
	allowed := map[transition]bool{}
	for _, raw := range sources {
		intents, err := nativeRowsValue(raw.(map[string]any)["intents"])
		if err != nil {
			return err
		}
		for _, intent := range intents {
			allowed[transition{nativeKey(intent["key"]), intent["old"].(string), intent["target"].(string)}] = true
		}
	}
	for _, change := range changes {
		if !allowed[transition{nativeKey(change["key"]), change["old"].(string), change["target"].(string)}] {
			return nativeReject("Docker digest change does not match a source transition: " + change["manifest"].(string))
		}
	}
	return nil
}
