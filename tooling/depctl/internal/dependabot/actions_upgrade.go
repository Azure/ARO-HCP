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
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/semver"
)

// NativeActionsUpgradeOptions identifies one bounded Actions pin upgrade sweep.
type NativeActionsUpgradeOptions struct {
	Repository string
	Root       string
	WorkDir    string
	Compiler   string
	Families   []string
	Exclude    []string
	DryRun     bool
	Command    func(context.Context, string, ...string) error
}

// NativeActionsUpgradeRecord is the deterministic outcome for one action family.
type NativeActionsUpgradeRecord struct {
	Family     string                        `json:"family"`
	Status     string                        `json:"status"`
	Reason     string                        `json:"reason,omitempty"`
	Current    string                        `json:"current,omitempty"`
	CurrentSHA string                        `json:"current_sha,omitempty"`
	Latest     string                        `json:"latest,omitempty"`
	Files      []string                      `json:"files"`
	Base       string                        `json:"base,omitempty"`
	Head       string                        `json:"head,omitempty"`
	Patch      string                        `json:"patch_sha256,omitempty"`
	Branch     string                        `json:"branch,omitempty"`
	Title      string                        `json:"title,omitempty"`
	Body       string                        `json:"body,omitempty"`
	Candidate  string                        `json:"candidate,omitempty"`
	Proposal   *NativeActionsUpgradeProposal `json:"proposal,omitempty"`
}

// nativeActionPin is one editable uses: pin in a workflow consumer.
type nativeActionPin struct {
	Manifest string
	Package  string
	Family   string
	Pin      string
	Line     int
}

// nativeActionRelease is one proven official release identity.
type nativeActionRelease struct {
	Tag string
	SHA string
}

// NativeActionsUpgrade resolves the latest stable release per family and prepares one isolated candidate.
func NativeActionsUpgrade(ctx context.Context, read NativeReadFunc, options NativeActionsUpgradeOptions) ([]NativeActionsUpgradeRecord, error) {
	if !nativePublicationRepository.MatchString(options.Repository) {
		return nil, errors.New("actions upgrade requires OWNER/REPO")
	}
	if read == nil {
		return nil, errors.New("actions upgrade requires an official tag reader")
	}
	if !options.DryRun && options.Command == nil {
		options.Command = nativeActionsCommand
	}
	root, err := filepath.Abs(options.Root)
	if err != nil {
		return nil, fmt.Errorf("resolve repository root: %w", err)
	}
	compiler, err := nativeActionsCompiler(options.Compiler)
	if err != nil {
		return nil, err
	}
	options.Compiler = compiler
	repo, err := repository.Open(root)
	if err != nil {
		return nil, err
	}
	base, err := repo.Head(ctx)
	if err != nil {
		return nil, err
	}
	dirty, err := repo.DirtyPaths(ctx)
	if err != nil {
		return nil, err
	}
	if len(dirty) != 0 {
		return nil, fmt.Errorf("actions upgrade requires clean tracked files: %s", strings.Join(dirty, ", "))
	}
	pins, err := nativeActionPins(ctx, repo, base)
	if err != nil {
		return nil, err
	}
	byFamily, err := nativeActionFamilyPins(pins, options.Families, options.Exclude)
	if err != nil {
		return nil, err
	}
	families := make([]string, 0, len(byFamily))
	for family := range byFamily {
		families = append(families, family)
	}
	sort.Strings(families)
	records := make([]NativeActionsUpgradeRecord, 0, len(families))
	for _, family := range families {
		pins := byFamily[family]
		record, latest, err := nativeActionsResolveFamily(ctx, read, family, pins)
		if err == nil && record.Status == "outdated" && !options.DryRun {
			record, err = nativeActionsPrepare(ctx, read, repo, base, record, pins, latest, options)
		}
		if err != nil {
			if cleanup := nativeActionsAbandon(context.WithoutCancel(ctx), repo, records); cleanup != nil {
				return nil, fmt.Errorf("%s: %w (cleanup: %v)", family, err, cleanup)
			}
			return nil, fmt.Errorf("%s: %w", family, err)
		}
		records = append(records, record)
	}
	return records, nil
}

// Discovers pins in editable sources. Compiler-injected pins belong to the compiler.
func nativeActionPins(ctx context.Context, repo *repository.Repo, base string) ([]nativeActionPin, error) {
	listing, err := repo.NativeGit(ctx, nil, "", "ls-tree", "-r", "--name-only", base, "--", ".github/workflows")
	if err != nil {
		return nil, err
	}
	var pins []nativeActionPin
	for _, name := range strings.Split(strings.TrimRight(string(listing), "\n"), "\n") {
		if !nativeActionSource(name) {
			continue
		}
		text, err := repo.NativeGit(ctx, nil, "", "show", base+":"+name)
		if err != nil {
			return nil, fmt.Errorf("read Actions consumer %s: %w", name, err)
		}
		pins = append(pins, nativeActionPinsInText(name, string(text))...)
	}
	return pins, nil
}

// Native action blocks start a literal scalar whose lines are data, not structure.
var nativeActionBlock = regexp.MustCompile(`^\s*(?:-\s*)?[A-Za-z0-9_.-]+:\s*[|>](?:[1-9][+-]?|[+-][1-9]?)?\s*(?:#.*)?$`)

// Native action pins are executable references, never fenced examples or literal block text.
func nativeActionPinsInText(name, text string) []nativeActionPin {
	pins := []nativeActionPin{}
	fenced := false
	block := -1
	for index, line := range nativeLines(text) {
		trimmed := strings.TrimSpace(line)
		if block >= 0 {
			if trimmed == "" || nativeActionIndent(line) > block {
				continue
			}
			block = -1
		}
		if strings.HasPrefix(trimmed, "```") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		if nativeActionBlock.MatchString(line) {
			block = nativeActionIndent(line)
			continue
		}
		match := nativeActionLine.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		pins = append(pins, nativeActionPin{Manifest: name, Package: match[2], Family: nativeUpgradeFamily("actions", match[2]), Pin: match[3], Line: index})
	}
	return pins
}

// Native action indent counts leading whitespace in a workflow line.
func nativeActionIndent(line string) int {
	return len(line) - len(strings.TrimLeft(line, " \t"))
}

// Native action sources are editable workflow files, never compiled locks.
func nativeActionSource(name string) bool {
	if !strings.HasPrefix(name, ".github/workflows/") || strings.HasSuffix(name, ".lock.yml") {
		return false
	}
	return strings.HasSuffix(name, ".md") || strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")
}

// Native action families group pins by repository and honor selection and exclusion.
func nativeActionFamilyPins(pins []nativeActionPin, requested, excluded []string) (map[string][]nativeActionPin, error) {
	byFamily := map[string][]nativeActionPin{}
	for _, pin := range pins {
		byFamily[pin.Family] = append(byFamily[pin.Family], pin)
	}
	if len(requested) == 0 {
		for _, family := range excluded {
			delete(byFamily, family)
		}
		return byFamily, nil
	}
	selected := map[string][]nativeActionPin{}
	for _, family := range requested {
		known, ok := byFamily[family]
		if !ok {
			return nil, fmt.Errorf("no editable Actions pin for family %q", family)
		}
		selected[family] = known
	}
	for _, family := range excluded {
		delete(selected, family)
	}
	return selected, nil
}

// Resolves a family and reports whether any editable pin is outdated.
func nativeActionsResolveFamily(ctx context.Context, read NativeReadFunc, family string, pins []nativeActionPin) (NativeActionsUpgradeRecord, nativeActionRelease, error) {
	record := NativeActionsUpgradeRecord{Family: family, Files: nativeActionFiles(pins)}
	current, latest, err := nativeActionResolve(ctx, read, family, pins)
	if err != nil {
		var policy *NativePolicyError
		if errors.As(err, &policy) {
			record.Status, record.Reason = "unverifiable", err.Error()
			return record, latest, nil
		}
		return record, latest, err
	}
	record.Current, record.CurrentSHA = current.Tag, current.SHA
	record.Latest = latest.Tag
	order, err := semver.CompareStrings(current.Tag, latest.Tag)
	if err != nil {
		return record, latest, err
	}
	if order == 0 {
		record.Status = "current"
		return record, latest, nil
	}
	record.Status = "outdated"
	return record, latest, nil
}

// Resolves the oldest pinned release and the latest available stable release.
func nativeActionResolve(ctx context.Context, read NativeReadFunc, family string, pins []nativeActionPin) (nativeActionRelease, nativeActionRelease, error) {
	tags, err := nativeActionTags(ctx, read, family)
	if err != nil {
		return nativeActionRelease{}, nativeActionRelease{}, err
	}
	current, err := nativeActionCurrent(tags, pins)
	if err != nil {
		return nativeActionRelease{}, nativeActionRelease{}, err
	}
	latest, err := nativeActionLatest(tags)
	if err != nil {
		return nativeActionRelease{}, nativeActionRelease{}, err
	}
	return current, latest, nil
}

// Native action tags are read once per family with the bounded official tag contract.
func nativeActionTags(ctx context.Context, read NativeReadFunc, family string) (map[string]string, error) {
	tags := map[string]string{}
	for page := 1; page <= 100; page++ {
		endpoint := fmt.Sprintf("repos/%s/tags?per_page=100&page=%d", family, page)
		value, err := nativeRead(ctx, read, endpoint, false, false)
		if err != nil {
			return nil, fmt.Errorf("read official tags for %s: %w", family, err)
		}
		list, ok := value.([]any)
		if !ok || len(list) > 100 {
			return nil, nativeReject("missing or malformed official repository tags")
		}
		for _, raw := range list {
			tag, err := nativeObject(raw)
			if err != nil {
				return nil, err
			}
			name, nameOK := tag["name"].(string)
			commit, commitOK := tag["commit"].(map[string]any)
			sha, shaOK := commit["sha"].(string)
			if !nameOK || name == "" || strings.ContainsAny(name, " \t\r\n\x00") || !commitOK || !shaOK || !nativeSHA.MatchString(sha) {
				return nil, nativeReject("malformed official repository tag")
			}
			if _, exists := tags[name]; exists {
				return nil, nativeReject("duplicate official repository tag")
			}
			tags[name] = sha
		}
		if len(list) < 100 {
			if err := nativeActionAmbiguousTags(tags); err != nil {
				return nil, err
			}
			return tags, nil
		}
	}
	return nil, nativeReject("official release tag search exceeds 100 pages")
}

// Native action tags with one semantic version must name one commit.
func nativeActionAmbiguousTags(tags map[string]string) error {
	proofs := map[string]string{}
	for name, sha := range tags {
		if !nativeActionTag(name) {
			continue
		}
		version := strings.TrimPrefix(name, "v")
		if previous, exists := proofs[version]; exists && previous != sha {
			return nativeReject("ambiguous official release tag: " + name)
		}
		proofs[version] = sha
	}
	return nil
}

// Finds the oldest pinned release after verifying each pin against official tags.
func nativeActionCurrent(tags map[string]string, pins []nativeActionPin) (nativeActionRelease, error) {
	release := nativeActionRelease{}
	for _, pin := range pins {
		tag := pin.Pin
		if nativeSHA.MatchString(pin.Pin) {
			var err error
			tag, err = nativeActionTagForSHA(tags, pin.Pin)
			if err != nil {
				return nativeActionRelease{}, err
			}
		}
		sha, ok := tags[tag]
		if !ok || !nativeActionTag(tag) {
			return nativeActionRelease{}, nativeReject("current Actions pin is not an official stable release: " + pin.Pin)
		}
		if release.Tag == "" {
			release = nativeActionRelease{Tag: tag, SHA: sha}
			continue
		}
		order, err := semver.CompareStrings(tag, release.Tag)
		if err != nil {
			return nativeActionRelease{}, err
		}
		if order < 0 || (order == 0 && tag < release.Tag) {
			release = nativeActionRelease{Tag: tag, SHA: sha}
		}
	}
	return release, nil
}

// Native action tag identity resolves one pinned commit to its highest stable tag.
func nativeActionTagForSHA(tags map[string]string, sha string) (string, error) {
	result := ""
	for name, candidate := range tags {
		if candidate != sha || !nativeActionTag(name) {
			continue
		}
		if result == "" {
			result = name
			continue
		}
		order, err := semver.CompareStrings(name, result)
		if err == nil && (order > 0 || (order == 0 && name < result)) {
			result = name
		}
	}
	if result == "" {
		return "", nativeReject("current Actions pin has no official release tag: " + sha)
	}
	return result, nil
}

// Native action latest release is the highest stable official tag.
func nativeActionLatest(tags map[string]string) (nativeActionRelease, error) {
	latest := ""
	for name := range tags {
		if !nativeActionTag(name) {
			continue
		}
		if latest == "" {
			latest = name
			continue
		}
		order, err := semver.CompareStrings(name, latest)
		if err == nil && (order > 0 || (order == 0 && name < latest)) {
			latest = name
		}
	}
	if latest == "" {
		return nativeActionRelease{}, nativeReject("no stable official release tag")
	}
	return nativeActionRelease{Tag: latest, SHA: tags[latest]}, nil
}

// Native action files are the sorted unique editable consumers of one family.
func nativeActionFiles(pins []nativeActionPin) []string {
	set := map[string]bool{}
	for _, pin := range pins {
		set[pin.Manifest] = true
	}
	files := make([]string, 0, len(set))
	for name := range set {
		files = append(files, name)
	}
	sort.Strings(files)
	return files
}
