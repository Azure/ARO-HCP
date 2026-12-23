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
	"context"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/actions"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
)

var nativeNPMVersionPattern = regexp.MustCompile(`^([~^]?)(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// Native version coverage requires valid complete Go semantic versions.
func nativeVersionCovers(actual, target any) bool {
	if actual == nil || target == nil {
		return actual == nil && target == nil
	}
	left, lok := actual.(string)
	right, rok := target.(string)
	return lok && rok && semver.IsValid(left) && semver.IsValid(right) && strings.Count(strings.SplitN(strings.SplitN(left, "-", 2)[0], "+", 2)[0], ".") == 2 && strings.Count(strings.SplitN(strings.SplitN(right, "-", 2)[0], "+", 2)[0], ".") == 2 && semver.Compare(left, right) >= 0
}

// Native npm versions retain the exact supported compatibility operator.
func nativeNPMVersion(value any) (string, [3]int, bool) {
	text, ok := value.(string)
	if !ok {
		return "", [3]int{}, false
	}
	match := nativeNPMVersionPattern.FindStringSubmatch(text)
	if match == nil {
		return "", [3]int{}, false
	}
	var version [3]int
	for i := range version {
		number, err := strconv.Atoi(match[i+2])
		if err != nil {
			return "", version, false
		}
		version[i] = number
	}
	return match[1], version, true
}

// Native version ordering compares numeric release components.
func nativeReleaseCompare(left, right [3]int) int {
	for i := range left {
		if left[i] < right[i] {
			return -1
		}
		if left[i] > right[i] {
			return 1
		}
	}
	return 0
}

// Native npm coverage preserves major, zero-minor and tilde compatibility.
func nativeNPMCovers(actual, target any, resolved bool) bool {
	op, left, lok := nativeNPMVersion(actual)
	targetOp, right, rok := nativeNPMVersion(target)
	if !lok || !rok || left[0] != right[0] || nativeReleaseCompare(left, right) < 0 || right[0] == 0 && left[1] != right[1] || targetOp == "~" && left[1] != right[1] {
		return false
	}
	if resolved {
		return op == ""
	}
	return op == targetOp || op == "" || targetOp == "^" && op == "~"
}

// NativeCoveragePaths returns the immutable evidence paths needed for coverage.
func NativeCoveragePaths(intents []map[string]any) map[string]bool {
	result := map[string]bool{}
	for _, item := range intents {
		filename, _ := item["manifest"].(string)
		result[filename] = true
		for _, lock := range nativeStringList(item["lock_manifests"]) {
			result[lock] = true
		}
		if item["ecosystem"] == "npm" && path.Base(filename) == "package.json" {
			for _, name := range []string{"package-lock.json", "npm-shrinkwrap.json"} {
				result[path.Join(path.Dir(filename), name)] = true
			}
		}
		if item["ecosystem"] == "actions" {
			stem := actions.Stem(filename)
			result[stem+".md"], result[stem+".lock.yml"], result[".github/aw/actions-lock.json"] = true, true, true
		}
	}
	return result
}

// Native string lists accept both decoded JSON and internally constructed lists.
func nativeStringList(value any) []string {
	if list, ok := value.([]string); ok {
		return list
	}
	result := []string{}
	if list, ok := value.([]any); ok {
		for _, value := range list {
			if text, ok := value.(string); ok {
				result = append(result, text)
			}
		}
	}
	return result
}

// NativeVerifyCoverage proves every source intent against live consumer contents using the selected Actions checks.
func NativeVerifyCoverage(ctx context.Context, read NativeReadFunc, intents []map[string]any, reader func(string) (string, error), available map[string]bool, actionOptions ...actions.CoverageOption) error {
	if len(intents) == 0 {
		return nativeReject("missing coverage intent")
	}
	for _, item := range intents {
		if err := nativeValidateCoverageIntent(item); err != nil {
			return err
		}
		filename, _ := item["manifest"].(string)
		if item["ecosystem"] == "actions" {
			if err := actions.VerifyCoverage(ctx, read, filename, item["package"].(string), item["target"].(string), reader, available, actionOptions...); err != nil {
				return err
			}
			continue
		}
		text, err := reader(filename)
		if err != nil {
			return err
		}
		versions, err := nativeManifestVersions(filename, text)
		if err != nil {
			return err
		}
		actual, exists := versions[nativeKey(item["key"])]
		var version any
		if exists {
			version = actual.Version
		}
		covered := nativeVersionCovers(version, item["target"])
		if item["ecosystem"] == "docker" {
			covered = fmt.Sprint(version) == fmt.Sprint(item["target"])
		}
		if item["ecosystem"] == "npm" {
			covered = nativeNPMCovers(version, item["target"], path.Base(filename) != "package.json")
		}
		if !covered {
			return nativeReject("upgrade intent is not covered: " + filename)
		}
		if item["ecosystem"] == "npm" && path.Base(filename) == "package.json" {
			locks := map[string]bool{}
			for _, lock := range nativeStringList(item["lock_manifests"]) {
				locks[lock] = true
			}
			for _, name := range []string{"package-lock.json", "npm-shrinkwrap.json"} {
				lock := path.Join(path.Dir(filename), name)
				if available != nil && available[lock] {
					locks[lock] = true
				}
			}
			for lock := range locks {
				text, err := reader(lock)
				if err != nil {
					return err
				}
				resolutions, err := nativeReadLock(text)
				if err != nil {
					return err
				}
				resolution, ok := resolutions["node_modules/"+item["package"].(string)]
				if !ok || !nativeNPMCovers(resolution.Version, item["target"], true) {
					return nativeReject("npm primary family lacks compatible lock resolution: " + lock)
				}
			}
		}
	}
	return nil
}

// Native lock reading reuses the canonical resolved graph parser.
func nativeReadLock(text string) (map[string]nativeResolved, error) {
	value, err := policy.DecodeEvidence([]byte(text))
	if err != nil {
		return nil, err
	}
	document, err := policy.EvidenceObject(value)
	if err != nil {
		return nil, err
	}
	return nativeLockVersions(document)
}
