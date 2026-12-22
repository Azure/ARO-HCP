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

package actions

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/semver"
)

var usesLine = regexp.MustCompile(`^(\s*(?:-\s*)?uses:\s*['"]?)([A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+)@([A-Za-z0-9_./-]+)(['"]?\s*(?:#.*)?)$`)
var compilerHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
var releaseTagPattern = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9_.-]+)?$`)

// Lines match Python splitlines for ordinary repository text.
func linesOf(text string) []string {
	if text == "" {
		return nil
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.TrimSuffix(text, "\n")
	return strings.Split(text, "\n")
}

// Family returns the repository name for an Actions reference, including sub-actions.
func Family(pkg string) string {
	owner, rest, found := strings.Cut(pkg, "/")
	if !found {
		return pkg
	}
	repository, _, _ := strings.Cut(rest, "/")
	return owner + "/" + repository
}

type manifestPin struct {
	Line    int
	Package string
	Version string
}

// manifestPins reads a workflow's pin occurrences in document order.
func manifestPins(text string) []manifestPin {
	pins := []manifestPin{}
	for index, line := range linesOf(text) {
		if match := usesLine.FindStringSubmatch(line); match != nil {
			pins = append(pins, manifestPin{Line: index, Package: match[2], Version: match[3]})
		}
	}
	return pins
}

// Pin pairs match by occurrence, so compiler-emitted summary growth cannot
// disguise a pin transition, an added or a removed consumer.
func pairPins(before, after []manifestPin) (map[int]manifestPin, error) {
	if len(before) != len(after) {
		return nil, policy.RejectEvidence("added/removed dependency is not a version upgrade")
	}
	pairs := map[int]manifestPin{}
	for offset, pin := range before {
		if after[offset].Package != pin.Package {
			return nil, policy.RejectEvidence("added/removed dependency is not a version upgrade")
		}
		pairs[pin.Line] = after[offset]
	}
	return pairs, nil
}

// Changes proves that a workflow diff changes only approved pin occurrences and their metadata.
func Changes(ctx context.Context, read ReadFunc, filename, before, after string, allowAgenticTags bool) ([]map[string]any, error) {
	proofs := map[string]error{}
	return changes(ctx, read, filename, before, after, func(pin manifestPin, line string) error {
		return validatePin(ctx, read, filename, pin.Package, line, pin, allowAgenticTags, proofs)
	})
}

// ChangesForClosure ignores changed pins' inline comments only when each target SHA is an official stable release.
// Callers must separately prove that a merged replacement covers the source.
func ChangesForClosure(ctx context.Context, read ReadFunc, filename, before, after string) ([]map[string]any, error) {
	byFamily := map[string]map[string]string{}
	return changes(ctx, read, filename, before, after, func(pin manifestPin, _ string) error {
		if !shaPattern.MatchString(pin.Version) {
			return policy.RejectEvidence("Actions targets must be full immutable SHAs")
		}
		family := Family(pin.Package)
		tags, ok := byFamily[family]
		if !ok {
			var err error
			tags, err = actionTags(ctx, read, family)
			if err != nil {
				return fmt.Errorf("load closure release tags: %w", err)
			}
			byFamily[family] = tags
		}
		if _, err := actionTagForSHA(tags, pin.Version); err != nil {
			return fmt.Errorf("verify closure target for %s: %w", pin.Package, err)
		}
		return nil
	})
}

// Changes pairs existing consumers and collects their validated version transitions.
func changes(ctx context.Context, read ReadFunc, filename, before, after string, validate func(manifestPin, string) error) ([]map[string]any, error) {
	old, current := manifestPins(before), manifestPins(after)
	pairs, err := pairPins(old, current)
	if err != nil {
		return nil, err
	}
	ordered := []int{}
	for offset, previous := range old {
		if previous.Version != current[offset].Version {
			ordered = append(ordered, previous.Line)
		}
	}
	sort.Ints(ordered)
	if err := validatePinChanges(ctx, read, filename, before, after, ordered, pairs, validate); err != nil {
		return nil, fmt.Errorf("validate action diff: %w", err)
	}
	result := make([]map[string]any, 0, len(ordered))
	for _, line := range ordered {
		pin := pairs[line]
		result = append(result, map[string]any{"ecosystem": "actions", "package": pin.Package, "old": pinAt(old, line).Version, "target": pin.Version, "manifest": filename, "direct": true, "key": []any{line, pin.Package}})
	}
	return result, nil
}

// pinAt finds the pin a line index belongs to.
func pinAt(pins []manifestPin, line int) manifestPin {
	for _, pin := range pins {
		if pin.Line == line {
			return pin
		}
	}
	return manifestPin{}
}

// Action changes may replace validated pins and their generated metadata without altering consumer layout.
func validatePinChanges(ctx context.Context, read ReadFunc, filename, before, after string, ordered []int, pairs map[int]manifestPin, validate func(manifestPin, string) error) error {
	left, right := linesOf(before), linesOf(after)
	compiled := strings.HasSuffix(filename, ".lock.yml")
	var originalLeft, originalRight []string
	if compiled {
		originalLeft, originalRight = append([]string{}, left...), append([]string{}, right...)
	}
	for _, line := range ordered {
		next := pairs[line]
		if err := validate(next, right[next.Line]); err != nil {
			return fmt.Errorf("validate changed action %s: %w", next.Package, err)
		}
		left[line] = strings.Replace(left[line], "@"+pinAt(manifestPins(before), line).Version, "@<PIN>", 1)
		right[next.Line] = strings.Replace(right[next.Line], "@"+next.Version, "@<PIN>", 1)
		left[line] = strings.TrimRight(strings.SplitN(left[line], "#", 2)[0], " \t")
		right[next.Line] = strings.TrimRight(strings.SplitN(right[next.Line], "#", 2)[0], " \t")
	}
	if !compiled {
		if len(left) != len(right) {
			return policy.RejectEvidence("action source layout changed")
		}
	} else {
		if err := validateCompilerHeaders(ctx, read, left, right, pairs); err != nil {
			return err
		}
		if _, err := actionSummary(originalLeft); err != nil {
			return err
		}
		if _, err := actionSummary(originalRight); err != nil {
			return err
		}
		// Removing the summary blocks from both sides restores line alignment,
		// so a summary that grew with the new pin set cannot mask layout drift.
		left, right = withoutActionSummary(left), withoutActionSummary(right)
		left, right = maskScheduleLines(left), maskScheduleLines(right)
	}
	if !reflect.DeepEqual(left, right) {
		return policy.RejectEvidence("non-pin Actions source change")
	}
	return nil
}

// Compiler-scattered schedule entries derive from the workflow body hash, so
// compiled consumers mask them instead of treating them as content changes.
func maskScheduleLines(lines []string) []string {
	masked := append([]string{}, lines...)
	for index, line := range masked {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "- cron:") {
			masked[index] = "<COMPILER>"
		}
	}
	return masked
}

// Compiler action summary entries list one pinned action per line.
var actionSummaryLine = regexp.MustCompile(`^#\s+- (\S+@[0-9a-f]{40})(?:\s+#.*)?$`)

// Action summary entries must equal pins the same compiled consumer uses.
func actionSummary(lines []string) ([]string, error) {
	entries := []string{}
	for index, line := range lines {
		if strings.TrimSpace(line) != "# Custom actions used:" {
			continue
		}
		for _, candidate := range lines[index+1:] {
			match := actionSummaryLine.FindStringSubmatch(candidate)
			if match == nil {
				break
			}
			entries = append(entries, match[1])
		}
	}
	pins := map[string]bool{}
	for _, line := range lines {
		if match := usesLine.FindStringSubmatch(line); match != nil {
			pins[match[2]+"@"+match[3]] = true
		}
	}
	for _, entry := range entries {
		if !pins[entry] {
			return nil, policy.RejectEvidence("compiler action summary references an unpinned action: " + entry)
		}
	}
	return entries, nil
}

// Action summaries are derived from validated pins, so their block masks out of the comparison.
func withoutActionSummary(lines []string) []string {
	masked := make([]string, 0, len(lines))
	for index := 0; index < len(lines); index++ {
		line := lines[index]
		masked = append(masked, line)
		if strings.TrimSpace(line) != "# Custom actions used:" {
			continue
		}
		for index+1 < len(lines) && actionSummaryLine.MatchString(lines[index+1]) {
			index++
		}
	}
	return masked
}

// Action pins stay immutable SHAs except in editable agentic sources.
//
// An editable source may pin a stable official tag instead of a commit; the
// compiled consumer coverage proves that tag resolves to the intended commit.
// Only a caller that proves coverage for every changed source may accept it.
// A descriptive version comment must describe the exact pinned release.
func validatePin(ctx context.Context, read ReadFunc, filename, pkg, line string, next manifestPin, allowAgenticTags bool, proofs map[string]error) error {
	if shaPattern.MatchString(next.Version) {
		return verifyVersionComment(ctx, read, Family(pkg), line, next.Version, proofs)
	}
	if !allowAgenticTags || !strings.HasSuffix(filename, ".md") || !isStableTag(next.Version) {
		return policy.RejectEvidence("Actions targets must be full immutable SHAs")
	}
	return validateTagComment(line, next.Version)
}

// Action tags are stable official semantic versions.
func isStableTag(value string) bool {
	return IsReleaseTag(value) && semver.IsStable(value)
}

// Action tag comments must name the tag the source pins.
func validateTagComment(line, version string) error {
	_, comment, found := strings.Cut(line, "#")
	if !found {
		return nil
	}
	if strings.TrimSpace(comment) != version {
		return policy.RejectEvidence("Actions pin comment does not describe the pinned tag")
	}
	return nil
}

// Action version comments must describe the exact official release pin.
//
// Successful proofs are memoized for one validation pass, keyed by repository,
// tag and commit, because a dependency bump repeats the same release on every
// consumer line.
func verifyVersionComment(ctx context.Context, read ReadFunc, family, line, sha string, proofs map[string]error) error {
	_, comment, found := strings.Cut(line, "#")
	if !found {
		return nil
	}
	tag, _, _ := strings.Cut(strings.TrimSpace(comment), " ")
	if !isStableTag(tag) {
		return policy.RejectEvidence("Actions pin comment is not a stable official release tag")
	}
	if proofs == nil {
		proofs = map[string]error{}
	}
	key := family + "@" + tag + "@" + sha
	if err, proven := proofs[key]; proven {
		return err
	}
	err := VerifyOfficialRelease(ctx, read, family, tag, sha)
	proofs[key] = err
	return err
}

// Compiler headers permit only hashes and official intended action descriptions.
func validateCompilerHeaders(ctx context.Context, read ReadFunc, leftLines, rightLines []string, pins map[int]manifestPin) error {
	for _, prefix := range []string{"# gh-aw-metadata: ", "# gh-aw-manifest: "} {
		leftIndexes, rightIndexes := []int{}, []int{}
		for index := range leftLines {
			if strings.HasPrefix(leftLines[index], prefix) {
				leftIndexes = append(leftIndexes, index)
			}
			if strings.HasPrefix(rightLines[index], prefix) {
				rightIndexes = append(rightIndexes, index)
			}
		}
		if len(leftIndexes) > 1 || !reflect.DeepEqual(leftIndexes, rightIndexes) {
			return policy.RejectEvidence("compiler header layout changed")
		}
		for _, index := range leftIndexes {
			leftValue, err := policy.DecodeEvidence([]byte(strings.TrimPrefix(leftLines[index], prefix)))
			if err != nil {
				return err
			}
			rightValue, err := policy.DecodeEvidence([]byte(strings.TrimPrefix(rightLines[index], prefix)))
			if err != nil {
				return err
			}
			left, err := policy.EvidenceObject(leftValue)
			if err != nil {
				return err
			}
			right, err := policy.EvidenceObject(rightValue)
			if err != nil {
				return err
			}
			if prefix == "# gh-aw-metadata: " {
				for _, key := range []string{"frontmatter_hash", "body_hash"} {
					for _, document := range []map[string]any{left, right} {
						hash, ok := document[key].(string)
						if !ok || !compilerHash.MatchString(hash) {
							return policy.RejectEvidence("invalid compiler source hash")
						}
						document[key] = "<HASH>"
					}
				}
			} else if err := validateCompilerActions(ctx, read, left, right, pins); err != nil {
				return err
			}
			if !reflect.DeepEqual(left, right) {
				return policy.RejectEvidence("compiler metadata changes executable provenance or secrets")
			}
			leftLines[index] = prefix + "<VALIDATED>"
			rightLines[index] = leftLines[index]
		}
	}
	return nil
}

// Compiler action inventories may describe only the intended official pins.
func validateCompilerActions(ctx context.Context, read ReadFunc, left, right map[string]any, pins map[int]manifestPin) error {
	previous, previousOK := left["actions"].([]any)
	current, currentOK := right["actions"].([]any)
	if !previousOK || !currentOK || len(current) < len(previous) {
		return policy.RejectEvidence("compiler action inventory changed")
	}
	// The inventory is a multiset: unchanged entries consume their before side,
	// a newly pinned release may add entries, and nothing may vanish. The
	// compiler sorts entries, so alignment is by identity, never by offset.
	consumed := make([]bool, len(previous))
	for _, raw := range current {
		after, err := policy.EvidenceObject(raw)
		if err != nil {
			return err
		}
		before, match := inventoryMatch(previous, consumed, after)
		if match >= 0 {
			consumed[match] = true
		}
		if reflect.DeepEqual(before, after) {
			continue
		}
		repository, repoOK := after["repo"].(string)
		sha, shaOK := after["sha"].(string)
		version, versionOK := after["version"].(string)
		if !repoOK || !shaOK || !versionOK || len(after) != 3 || (before != nil && (len(before) != 3 || before["sha"] == nil || before["version"] == nil)) {
			return policy.RejectEvidence("unrelated compiler manifest pin")
		}
		allowed := false
		for _, pin := range pins {
			allowed = allowed || pin.Package == repository && (pin.Version == sha || (before != nil && pin.Version == before["sha"]))
		}
		if !allowed {
			return policy.RejectEvidence("unrelated compiler manifest pin")
		}
		if err := VerifyOfficialRelease(ctx, read, Family(repository), version, sha); err != nil {
			return err
		}
	}
	for _, done := range consumed {
		if !done {
			return policy.RejectEvidence("compiler action inventory changed")
		}
	}
	// Every after entry proved itself, so the caller's equality comparison
	// compares the validated inventory against itself.
	left["actions"] = append([]any{}, current...)
	return nil
}

// inventoryMatch finds the unconsumed before entry that best proves an after
// entry: an identical entry first, then one of the same repository.
func inventoryMatch(previous []any, consumed []bool, after map[string]any) (map[string]any, int) {
	repository, _ := after["repo"].(string)
	firstRepo := -1
	for index, candidate := range previous {
		if consumed[index] {
			continue
		}
		before, err := policy.EvidenceObject(candidate)
		if err != nil {
			continue
		}
		if reflect.DeepEqual(before, after) {
			return before, index
		}
		if name, _ := before["repo"].(string); name == repository && firstRepo < 0 {
			firstRepo = index
		}
	}
	if firstRepo < 0 {
		return nil, -1
	}
	before, _ := policy.EvidenceObject(previous[firstRepo])
	return before, firstRepo
}

// IsReleaseTag reports whether a tag has an explicit release version.
func IsReleaseTag(value string) bool { return releaseTagPattern.MatchString(value) }
