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
	"sort"
	"strconv"
	"strings"
)

// NativeDockerVersions records only digest-pinned image bases from FROM instructions.
func nativeDockerVersions(filename, text string) (nativeVersionSet, error) {
	result := nativeVersionSet{}
	for index, raw := range nativeLines(text) {
		line := strings.TrimSpace(strings.SplitN(raw, "#", 2)[0])
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "FROM") {
			continue
		}
		image := ""
		for _, field := range fields[1:] {
			if strings.HasPrefix(field, "--") {
				continue
			}
			image = field
			break
		}
		ref := nativeDockerRef.FindStringSubmatch(image)
		if ref == nil {
			continue
		}
		key := []string{filename, strconv.Itoa(index), ref[1]}
		result[nativeKey(key)] = nativeVersion{Key: key, Package: ref[1], Version: ref[2], Direct: true}
	}
	return result, nil
}

// NativeDockerMask replaces digest pins with a fixed placeholder, preserving every other byte.
func nativeDockerMask(text string) string {
	const placeholder = "sha256:<digest>"
	lines := strings.Split(text, "\n")
	for index, raw := range lines {
		fields := strings.Fields(strings.SplitN(raw, "#", 2)[0])
		if len(fields) < 2 || !strings.EqualFold(fields[0], "FROM") {
			continue
		}
		image := ""
		for _, field := range fields[1:] {
			if strings.HasPrefix(field, "--") {
				continue
			}
			image = field
			break
		}
		if ref := nativeDockerRef.FindStringSubmatch(image); ref != nil {
			lines[index] = strings.Replace(raw, ref[1]+"@sha256:"+ref[2], ref[1]+"@"+placeholder, 1)
		}
	}
	return strings.Join(lines, "\n")
}

// NativeDockerChanges validates FROM digest edits and records image transitions.
func nativeDockerChanges(filename, before, after string) ([]map[string]any, error) {
	old, err := nativeDockerVersions(filename, before)
	if err != nil {
		return nil, err
	}
	current, err := nativeDockerVersions(filename, after)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for key := range old {
		keys[key] = true
	}
	for key := range current {
		keys[key] = true
	}
	ordered := []string{}
	for key := range keys {
		left, leftOK := old[key]
		right, rightOK := current[key]
		if leftOK != rightOK || left.Version != right.Version {
			ordered = append(ordered, key)
		}
	}
	sort.Strings(ordered)
	result := []map[string]any{}
	for _, key := range ordered {
		left, leftOK := old[key]
		right, rightOK := current[key]
		if !leftOK || !rightOK {
			return nil, nativeReject("added/removed Docker base image is not a digest upgrade")
		}
		if left.Package != right.Package {
			return nil, nativeReject("Docker base image package changed in a digest upgrade")
		}
		result = append(result, map[string]any{"ecosystem": "docker", "package": left.Package, "old": left.Version, "target": right.Version, "manifest": filename, "direct": true, "key": left.Key})
	}
	if len(result) == 0 {
		return nil, nativeReject("no Docker base image digest upgrade")
	}
	if nativeDockerMask(before) != nativeDockerMask(after) {
		return nil, nativeReject("Dockerfile changed outside FROM digest updates")
	}
	return result, nil
}

// NativePublicationDockerIntent identifies Docker edits that stay inside supported digest scope.
func nativePublicationDockerIntent(changes []map[string]any) bool {
	for _, change := range changes {
		if change["ecosystem"] != "docker" {
			return false
		}
	}
	return len(changes) != 0
}
