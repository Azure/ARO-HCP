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
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/semver"
)

// Options identifies one bounded Actions pin upgrade sweep.
type Options struct {
	Repository string
	Root       string
	WorkDir    string
	Compiler   string
	Families   []string
	Exclude    []string
	DryRun     bool
	Command    func(context.Context, string, ...string) error
}

// Record is the deterministic outcome for one action family.
type Record struct {
	Family      string    `json:"family"`
	Status      string    `json:"status"`
	Reason      string    `json:"reason,omitempty"`
	Current     string    `json:"current,omitempty"`
	CurrentSHA  string    `json:"current_sha,omitempty"`
	Latest      string    `json:"latest,omitempty"`
	Files       []string  `json:"files"`
	Base        string    `json:"base,omitempty"`
	Head        string    `json:"head,omitempty"`
	Patch       string    `json:"patch_sha256,omitempty"`
	Branch      string    `json:"branch,omitempty"`
	CompilerLag bool      `json:"compiler_lag,omitempty"`
	Title       string    `json:"title,omitempty"`
	Body        string    `json:"body,omitempty"`
	Candidate   string    `json:"candidate,omitempty"`
	Proposal    *Proposal `json:"proposal,omitempty"`
}

// actionPin is one editable uses: pin in a workflow consumer.
type actionPin struct {
	Manifest string
	Package  string
	Family   string
	Pin      string
	Line     int
}

// actionRelease is one proven official release identity.
type actionRelease struct {
	Tag string
	SHA string
}

// Upgrade prepares one isolated candidate per family once its latest stable release clears the delay.
func Upgrade(ctx context.Context, read ReadFunc, options Options) ([]Record, error) {
	if policy.ValidateRepository(options.Repository) != nil {
		return nil, errors.New("actions upgrade requires OWNER/REPO")
	}
	if read == nil {
		return nil, errors.New("actions upgrade requires an official tag reader")
	}
	if !options.DryRun && options.Command == nil {
		options.Command = actionsCommand
	}
	root, err := filepath.Abs(options.Root)
	if err != nil {
		return nil, fmt.Errorf("resolve repository root: %w", err)
	}
	compiler, err := actionsCompiler(options.Compiler)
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
	cooldownDays, err := repository.MinimumReleaseAgeDays(ctx, repo, base)
	if err != nil {
		return nil, err
	}
	pins, err := actionPins(ctx, repo, base)
	if err != nil {
		return nil, err
	}
	byFamily, err := actionFamilyPins(pins, options.Families, options.Exclude)
	if err != nil {
		return nil, err
	}
	families := make([]string, 0, len(byFamily))
	for family := range byFamily {
		families = append(families, family)
	}
	sort.Strings(families)
	records := make([]Record, 0, len(families))
	now := time.Now()
	for _, family := range families {
		pins := byFamily[family]
		record, latest, err := actionsResolveFamily(ctx, read, family, pins, now, cooldownDays)
		if err == nil && record.Status == "outdated" && !options.DryRun {
			record, err = actionsPrepare(ctx, read, repo, base, record, pins, latest, options)
		}
		if err != nil {
			if cleanup := actionsAbandon(context.WithoutCancel(ctx), repo, records); cleanup != nil {
				return nil, fmt.Errorf("%s: %w (cleanup: %v)", family, err, cleanup)
			}
			return nil, fmt.Errorf("%s: %w", family, err)
		}
		records = append(records, record)
	}
	return records, nil
}

// Discovers pins in editable sources. Compiler-injected pins belong to the compiler.
func actionPins(ctx context.Context, repo *repository.Repo, base string) ([]actionPin, error) {
	listing, err := repo.NativeGit(ctx, nil, "", "ls-tree", "-r", "--name-only", base, "--", ".github/workflows")
	if err != nil {
		return nil, err
	}
	var pins []actionPin
	for _, name := range strings.Split(strings.TrimRight(string(listing), "\n"), "\n") {
		if !actionSource(name) {
			continue
		}
		text, err := repo.NativeGit(ctx, nil, "", "show", base+":"+name)
		if err != nil {
			return nil, fmt.Errorf("read Actions consumer %s: %w", name, err)
		}
		pins = append(pins, actionPinsInText(name, string(text))...)
	}
	return pins, nil
}

// Action blocks start a literal scalar whose lines are data, not structure.
var actionBlock = regexp.MustCompile(`^\s*(?:-\s*)?[A-Za-z0-9_.-]+:\s*[|>](?:[1-9][+-]?|[+-][1-9]?)?\s*(?:#.*)?$`)

// Action pins are executable references, never fenced examples or literal block text.
func actionPinsInText(name, text string) []actionPin {
	pins := []actionPin{}
	fenced := false
	block := -1
	for index, line := range linesOf(text) {
		trimmed := strings.TrimSpace(line)
		if block >= 0 {
			if trimmed == "" || actionIndent(line) > block {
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
		if actionBlock.MatchString(line) {
			block = actionIndent(line)
			continue
		}
		match := usesLine.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		pins = append(pins, actionPin{Manifest: name, Package: match[2], Family: Family(match[2]), Pin: match[3], Line: index})
	}
	return pins
}

// Action indent counts leading whitespace in a workflow line.
func actionIndent(line string) int {
	return len(line) - len(strings.TrimLeft(line, " \t"))
}

// Action sources are editable workflow files, never compiled locks.
func actionSource(name string) bool {
	if !strings.HasPrefix(name, ".github/workflows/") || strings.HasSuffix(name, ".lock.yml") {
		return false
	}
	return strings.HasSuffix(name, ".md") || strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")
}

// Action families group pins by repository and honor selection and exclusion.
func actionFamilyPins(pins []actionPin, requested, excluded []string) (map[string][]actionPin, error) {
	byFamily := map[string][]actionPin{}
	for _, pin := range pins {
		byFamily[pin.Family] = append(byFamily[pin.Family], pin)
	}
	if len(requested) == 0 {
		for _, family := range excluded {
			delete(byFamily, family)
		}
		return byFamily, nil
	}
	selected := map[string][]actionPin{}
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

// Resolves a family to the newest eligible stable release without downgrading mixed pins.
func actionsResolveFamily(ctx context.Context, read ReadFunc, family string, pins []actionPin, now time.Time, cooldownDays uint32) (Record, actionRelease, error) {
	record := Record{Family: family, Files: actionFiles(pins)}
	resolved, err := actionResolve(ctx, read, family, pins)
	current, latest := resolved.oldest, resolved.latest
	if err != nil {
		var rejection *policy.EvidenceRejection
		if errors.As(err, &rejection) {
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
	target, eligibleAt, err := eligibleRelease(ctx, read, family, resolved.tags, current.Tag, latest.Tag, now, cooldownDays)
	if err != nil {
		var rejection *policy.EvidenceRejection
		if !errors.As(err, &rejection) {
			return record, latest, err
		}
		record.Status, record.Reason = "unverifiable", err.Error()
		return record, latest, nil
	}
	if target != latest.Tag {
		order, err := semver.CompareStrings(target, resolved.newestPin)
		if err != nil {
			return record, latest, fmt.Errorf("compare fallback release: %w", err)
		}
		if target == current.Tag || order < 0 {
			record.Status = "current"
			record.Reason = "release cooldown ends at " + eligibleAt.UTC().Format(time.RFC3339Nano)
			return record, latest, nil
		}
		latest = actionRelease{Tag: target, SHA: resolved.tags[target]}
		record.Latest = target
	}
	record.Status = "outdated"
	return record, latest, nil
}

type actionReleases struct {
	tags      map[string]string
	oldest    actionRelease
	newestPin string
	latest    actionRelease
}

// Resolves the pinned range and the latest stable release from one tag inventory.
func actionResolve(ctx context.Context, read ReadFunc, family string, pins []actionPin) (actionReleases, error) {
	tags, err := actionTags(ctx, read, family)
	if err != nil {
		return actionReleases{}, fmt.Errorf("resolve tags: %w", err)
	}
	oldest, newest, err := actionCurrent(tags, pins)
	if err != nil {
		return actionReleases{}, fmt.Errorf("resolve pins: %w", err)
	}
	latest, err := actionLatest(tags)
	if err != nil {
		return actionReleases{}, fmt.Errorf("resolve latest release: %w", err)
	}
	return actionReleases{tags: tags, oldest: oldest, newestPin: newest, latest: latest}, nil
}

// Action tags are read once per family with the bounded official tag contract.
func actionTags(ctx context.Context, read ReadFunc, family string) (map[string]string, error) {
	tags := map[string]string{}
	for page := 1; page <= 100; page++ {
		endpoint := fmt.Sprintf("repos/%s/tags?per_page=100&page=%d", family, page)
		value, err := readTagPage(ctx, read, endpoint, false, false)
		if err != nil {
			return nil, fmt.Errorf("read official tags for %s: %w", family, err)
		}
		list, ok := value.([]any)
		if !ok || len(list) > 100 {
			return nil, policy.RejectEvidence("missing or malformed official repository tags")
		}
		for _, raw := range list {
			tag, err := policy.EvidenceObject(raw)
			if err != nil {
				return nil, err
			}
			name, nameOK := tag["name"].(string)
			commit, commitOK := tag["commit"].(map[string]any)
			sha, shaOK := commit["sha"].(string)
			if !nameOK || name == "" || strings.ContainsAny(name, " \t\r\n\x00") || !commitOK || !shaOK || !shaPattern.MatchString(sha) {
				return nil, policy.RejectEvidence("malformed official repository tag")
			}
			if _, exists := tags[name]; exists {
				return nil, policy.RejectEvidence("duplicate official repository tag")
			}
			tags[name] = sha
		}
		if len(list) < 100 {
			if err := actionAmbiguousTags(tags); err != nil {
				return nil, err
			}
			return tags, nil
		}
	}
	return nil, policy.RejectEvidence("official release tag search exceeds 100 pages")
}

// Action tags with one semantic version must name one commit.
func actionAmbiguousTags(tags map[string]string) error {
	proofs := map[string]string{}
	for name, sha := range tags {
		if !isStableTag(name) {
			continue
		}
		version := strings.TrimPrefix(name, "v")
		if previous, exists := proofs[version]; exists && previous != sha {
			return policy.RejectEvidence("ambiguous official release tag: " + name)
		}
		proofs[version] = sha
	}
	return nil
}

// Finds the pinned range after verifying each pin against official tags.
func actionCurrent(tags map[string]string, pins []actionPin) (actionRelease, string, error) {
	release := actionRelease{}
	newest := ""
	for _, pin := range pins {
		tag := pin.Pin
		if shaPattern.MatchString(pin.Pin) {
			var err error
			tag, err = actionTagForSHA(tags, pin.Pin)
			if err != nil {
				return actionRelease{}, "", fmt.Errorf("resolve pinned SHA: %w", err)
			}
		}
		sha, ok := tags[tag]
		if !ok || !isStableTag(tag) {
			return actionRelease{}, "", policy.RejectEvidence("current Actions pin is not an official stable release: " + pin.Pin)
		}
		if release.Tag == "" {
			newest = tag
			release = actionRelease{Tag: tag, SHA: sha}
			continue
		}
		order, err := semver.CompareStrings(tag, release.Tag)
		if err != nil {
			return actionRelease{}, "", fmt.Errorf("compare pinned releases: %w", err)
		}
		if order > 0 {
			if higher, err := semver.CompareStrings(tag, newest); err == nil && higher > 0 {
				newest = tag
			}
		}
		if order < 0 || (order == 0 && tag < release.Tag) {
			release = actionRelease{Tag: tag, SHA: sha}
		}
	}
	return release, newest, nil
}

// Action tag identity resolves one pinned commit to its highest stable tag.
func actionTagForSHA(tags map[string]string, sha string) (string, error) {
	result := ""
	for name, candidate := range tags {
		if candidate != sha || !isStableTag(name) {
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
		return "", policy.RejectEvidence("current Actions pin has no official release tag: " + sha)
	}
	return result, nil
}

// Action latest release is the highest stable official tag.
func actionLatest(tags map[string]string) (actionRelease, error) {
	latest := ""
	for name := range tags {
		if !isStableTag(name) {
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
		return actionRelease{}, policy.RejectEvidence("no stable official release tag")
	}
	return actionRelease{Tag: latest, SHA: tags[latest]}, nil
}

// Action files are the sorted unique editable consumers of one family.
func actionFiles(pins []actionPin) []string {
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
