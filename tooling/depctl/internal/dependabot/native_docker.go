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
	"slices"
	"strconv"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/parser"
)

// NativeDockerVersions records digest-pinned base images by stage.
func nativeDockerVersions(filename, text string) (nativeVersionSet, error) {
	versions, _, err := nativeParseDocker(filename, text, false)
	return versions, err
}

// NativeParseDocker finds actual FROM instructions and optionally masks their digest bytes.
func nativeParseDocker(filename, text string, mask bool) (nativeVersionSet, string, error) {
	parsed, err := parser.Parse(strings.NewReader(text))
	if err != nil {
		return nil, "", nativeReject("cannot parse Dockerfile " + filename + ": " + err.Error())
	}
	var lines []string
	if mask {
		lines = strings.SplitAfter(text, "\n")
	}
	versions := nativeVersionSet{}
	ordinal := 0
	for _, node := range parsed.AST.Children {
		if !strings.EqualFold(node.Value, "FROM") {
			continue
		}
		stage := strconv.Itoa(ordinal)
		ordinal++
		if node.Next == nil {
			continue
		}
		image := node.Next.Value
		ref := nativeDockerRef.FindStringSubmatch(image)
		if ref == nil {
			continue
		}
		if as := node.Next.Next; as != nil && strings.EqualFold(as.Value, "AS") && as.Next != nil {
			stage = "as:" + strings.ToLower(as.Next.Value)
		}
		key := []string{filename, stage, ref[1]}
		id := nativeKey(key)
		if _, exists := versions[id]; exists {
			return nil, "", nativeReject("duplicate Docker base image stage: " + stage)
		}
		versions[id] = nativeVersion{Key: key, Package: ref[1], Version: ref[2], Direct: true}
		if mask {
			nativeMaskDockerDigest(lines[node.StartLine-1:node.EndLine], image, ref[1])
		}
	}
	return versions, strings.Join(lines, ""), nil
}

// NativeMaskDockerDigest masks a literal image token in a parsed FROM, never in comments.
func nativeMaskDockerDigest(lines []string, image, name string) {
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for field := range strings.FieldsSeq(line) {
			if field == image && strings.Count(line, image) == 1 {
				lines[i] = strings.Replace(line, image, name+"@sha256:<digest>", 1)
				return
			}
		}
	}
}

// NativeDockerChanges records digest transitions and rejects every other Dockerfile edit.
func nativeDockerChanges(filename, before, after string) ([]map[string]any, error) {
	old, maskedBefore, err := nativeParseDocker(filename, before, true)
	if err != nil {
		return nil, err
	}
	current, maskedAfter, err := nativeParseDocker(filename, after, true)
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
