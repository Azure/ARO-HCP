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
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/semver"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/workspace"
)

// NativeActionsUpgradeMarker names the marker that owns one family upgrade proposal.
const NativeActionsUpgradeMarker = "actions-upgrade"

// NativeActionsUpgradeBranch prefixes branches created for upgrade proposals.
const NativeActionsUpgradeBranch = "agentic-actions-upgrade-"

// Prepares a candidate worktree for an outdated family and proves its update before committing.
func nativeActionsPrepare(ctx context.Context, read NativeReadFunc, repo *repository.Repo, base string, record NativeActionsUpgradeRecord, pins []nativeActionPin, latest nativeActionRelease, options NativeActionsUpgradeOptions) (NativeActionsUpgradeRecord, error) {
	family := record.Family
	candidate, err := workspace.Prepare(ctx, repo, filepath.Join(options.WorkDir, strings.ReplaceAll(family, "/", "-")), base)
	if err != nil {
		return record, err
	}
	kept := false
	defer func() {
		if !kept {
			_ = candidate.Close(context.WithoutCancel(ctx), repo)
		}
	}()
	sources, err := nativeActionWrite(candidate.Path(), pins, latest)
	if err != nil {
		return record, err
	}
	changed, err := nativeActionsGenerate(ctx, candidate, base, sources, options)
	if err != nil {
		return record, err
	}
	if err := nativeActionsValidate(ctx, read, candidate, base, family, latest, changed); err != nil {
		return record, err
	}
	if err := nativeActionsCommit(ctx, candidate.Root, family, latest, changed); err != nil {
		return record, err
	}
	head, err := candidate.Root.Head(ctx)
	if err != nil {
		return record, err
	}
	patch, err := candidate.Root.NativeRequestPatch(ctx, base)
	if err != nil {
		return record, err
	}
	kept = true
	record.Status = "updated"
	record.Files = changed
	record.Base = base
	record.Head = head
	record.Patch = fmt.Sprintf("%x", sha256.Sum256(patch))
	record.Branch = NativeActionsUpgradeBranch + strings.ReplaceAll(family, "/", "-") + "-" + latest.Tag + "-" + base[:12]
	record.Title = "chore(actions): bump " + family + " to " + latest.Tag
	record.Body = nativeActionsUpgradeBody(family, nativeActionRelease{Tag: record.Current, SHA: record.CurrentSHA}, latest) + "\n\n" + nativeActionsUpgradeMarkerLine(family)
	record.Candidate = candidate.Path()
	return record, nil
}

// Native action abandonment removes candidates prepared before a later family failed.
func nativeActionsAbandon(ctx context.Context, repo *repository.Repo, records []NativeActionsUpgradeRecord) error {
	failures := []string{}
	for _, record := range records {
		if record.Candidate == "" {
			continue
		}
		if _, err := repo.NativeGit(ctx, nil, "", "worktree", "remove", "--force", record.Candidate); err != nil {
			failures = append(failures, record.Candidate)
		}
	}
	if _, err := repo.NativeGit(ctx, nil, "", "worktree", "prune"); err != nil {
		failures = append(failures, "prune")
	}
	if len(failures) != 0 {
		return errors.New("removing candidate worktrees failed: " + strings.Join(failures, ", "))
	}
	return nil
}

// Native action rewrite pins every consumer of one family to the selected release.
func nativeActionWrite(root string, pins []nativeActionPin, latest nativeActionRelease) ([]string, error) {
	byManifest := map[string][]nativeActionPin{}
	for _, pin := range pins {
		byManifest[pin.Manifest] = append(byManifest[pin.Manifest], pin)
	}
	manifests := make([]string, 0, len(byManifest))
	for name := range byManifest {
		manifests = append(manifests, name)
	}
	sort.Strings(manifests)
	for _, name := range manifests {
		if !safeNativePath(name) {
			return nil, nativeReject("unsafe Actions consumer path: " + name)
		}
		filename := filepath.Join(root, name)
		content, err := os.ReadFile(filename)
		if err != nil {
			return nil, err
		}
		updated, err := nativeActionRewrite(string(content), name, byManifest[name], latest)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filename, []byte(updated), 0o644); err != nil {
			return nil, err
		}
	}
	return manifests, nil
}

// Native action rewrite changes only the pin and its descriptive version comment.
func nativeActionRewrite(text, filename string, pins []nativeActionPin, latest nativeActionRelease) (string, error) {
	lines := nativeLines(text)
	for _, pin := range pins {
		if pin.Line < 0 || pin.Line >= len(lines) {
			return "", nativeReject("Actions pin line moved: " + pin.Manifest)
		}
		line := lines[pin.Line]
		match := nativeActionLine.FindStringSubmatch(line)
		if match == nil || match[2] != pin.Package || match[3] != pin.Pin {
			return "", nativeReject("Actions pin line changed during rewrite: " + pin.Manifest)
		}
		next := latest.SHA
		if strings.HasSuffix(filename, ".md") && !nativeSHA.MatchString(pin.Pin) {
			next = latest.Tag
		}
		if pin.Pin == next {
			continue
		}
		updated := strings.Replace(line, "@"+pin.Pin, "@"+next, 1)
		if strings.Contains(line, "#") {
			updated = nativeActionReleaseComment(updated, latest.Tag)
		} else if !strings.HasSuffix(filename, ".md") {
			updated = strings.TrimRight(updated, " \t") + "  # " + latest.Tag
		}
		lines[pin.Line] = updated
	}
	updated := strings.Join(lines, "\n")
	if strings.HasSuffix(text, "\n") {
		updated += "\n"
	}
	return updated, nil
}

// Native action version comments replace only the release annotation and keep the rest.
func nativeActionReleaseComment(line, tag string) string {
	head, comment, _ := strings.Cut(line, "#")
	token, tail, _ := strings.Cut(strings.TrimSpace(comment), " ")
	if !nativePublicationReleaseTag.MatchString(token) || !semver.IsStable(token) {
		return line
	}
	updated := strings.TrimRight(head, " \t") + "  # " + tag
	if tail != "" {
		updated += " " + tail
	}
	return updated
}

// Native action compiler resolves the trusted compiler outside any candidate worktree.
func nativeActionsCompiler(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		return "", fmt.Errorf("resolve compiler path: %w", err)
	}
	return absolute, nil
}

// Native action generation regenerates compiled consumers and lints every changed workflow.
func nativeActionsGenerate(ctx context.Context, candidate *workspace.Candidate, base string, sources []string, options NativeActionsUpgradeOptions) ([]string, error) {
	stems := []string{}
	for _, name := range sources {
		if strings.HasSuffix(name, ".md") {
			stems = append(stems, strings.TrimSuffix(path.Base(name), ".md"))
		}
	}
	sort.Strings(stems)
	if len(stems) != 0 && options.Compiler == "" {
		return nil, errors.New("upgrading agentic Actions sources requires --compiler")
	}
	for _, stem := range stems {
		if err := options.Command(ctx, candidate.Path(), options.Compiler, "compile", stem, "--strict"); err != nil {
			return nil, err
		}
	}
	changed, err := candidate.Root.ChangedPaths(ctx, base)
	if err != nil {
		return nil, err
	}
	yaml := []string{}
	for _, name := range changed {
		if strings.HasPrefix(name, ".github/workflows/") && (strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
			yaml = append(yaml, name)
		}
	}
	if len(yaml) == 0 {
		return changed, nil
	}
	argv := append([]string{"yamllint", "-c", ".yamllint.yml"}, yaml...)
	if err := options.Command(ctx, candidate.Path(), argv...); err != nil {
		return nil, err
	}
	return changed, nil
}

// Native action commit records the validated candidate revision.
func nativeActionsCommit(ctx context.Context, repo *repository.Repo, family string, latest nativeActionRelease, changed []string) error {
	if _, err := repo.NativeGit(ctx, nil, "", append([]string{"add", "-A", "--"}, changed...)...); err != nil {
		return err
	}
	if _, err := repo.NativeGit(ctx, nil, "", "commit", "-m", "chore(actions): bump "+family+" to "+latest.Tag); err != nil {
		return err
	}
	return nil
}

// Native action validation proves scope, pin transitions, coverage and official identity.
func nativeActionsValidate(ctx context.Context, read NativeReadFunc, candidate *workspace.Candidate, base, family string, latest nativeActionRelease, changed []string) error {
	if err := nativeActionsScope(changed); err != nil {
		return err
	}
	intents := []map[string]any{}
	lockChanged := false
	for _, name := range changed {
		before, err := candidate.Root.NativeGit(ctx, nil, "", "show", base+":"+name)
		if err != nil {
			return fmt.Errorf("read base consumer %s: %w", name, err)
		}
		after, err := os.ReadFile(filepath.Join(candidate.Path(), name))
		if err != nil {
			return err
		}
		if name == ".github/aw/actions-lock.json" {
			lockChanged = true
			continue
		}
		entries, err := nativeChanges(ctx, read, name, string(before), string(after), true)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if nativeUpgradeFamily("actions", entry["package"].(string)) != family {
				return nativeReject("replacement changes an unrelated action family: " + name)
			}
			if entry["target"] != latest.SHA && entry["target"] != latest.Tag {
				return nativeReject("replacement target does not match the selected release: " + name)
			}
			intents = append(intents, map[string]any{
				"ecosystem": "actions", "package": entry["package"], "old": entry["old"],
				"target": latest.SHA, "manifest": entry["manifest"], "key": entry["key"], "direct": true,
			})
		}
	}
	if len(intents) == 0 {
		return errors.New("candidate has no Actions pin changes")
	}
	if lockChanged {
		before, err := candidate.Root.NativeGit(ctx, nil, "", "show", base+":.github/aw/actions-lock.json")
		if err != nil {
			return fmt.Errorf("read base compiler actions lock: %w", err)
		}
		after, err := os.ReadFile(filepath.Join(candidate.Path(), ".github/aw/actions-lock.json"))
		if err != nil {
			return err
		}
		group := map[string]any{"family": family, "sources": []any{map[string]any{"intents": intents}}}
		if err := nativeActionLockChanges(ctx, read, string(before), string(after), group); err != nil {
			return err
		}
	}
	available, err := nativeActionAvailable(ctx, candidate.Root)
	if err != nil {
		return err
	}
	reader := func(name string) (string, error) {
		content, err := os.ReadFile(filepath.Join(candidate.Path(), name))
		return string(content), err
	}
	if err := NativeVerifyCoverage(ctx, read, intents, reader, available); err != nil {
		return err
	}
	for _, name := range changed {
		if err := nativeActionsSameRelease(reader, name, family, latest); err != nil {
			return err
		}
	}
	return NativeVerifyOfficialRelease(ctx, read, family, latest.Tag, latest.SHA)
}

// Native action consumers must move every member of the family to the selected release.
func nativeActionsSameRelease(reader func(string) (string, error), name, family string, latest nativeActionRelease) error {
	text, err := reader(name)
	if err != nil {
		return err
	}
	for _, pin := range nativeActionPinsInText(name, text) {
		if pin.Family != family {
			continue
		}
		if pin.Pin == latest.SHA || pin.Pin == latest.Tag {
			continue
		}
		return nativeReject("consumer keeps another member of the family on a different release: " + name)
	}
	return nil
}

// Native action scope allows only editable workflows and the compiler actions lock.
func nativeActionsScope(paths []string) error {
	for _, name := range paths {
		if name == ".github/aw/actions-lock.json" {
			continue
		}
		if strings.HasPrefix(name, ".github/workflows/") && (strings.HasSuffix(name, ".md") || strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
			continue
		}
		return nativeReject("unsupported Actions upgrade path: " + name)
	}
	return nil
}

// Native action availability set is the complete consumer tree of the candidate.
func nativeActionAvailable(ctx context.Context, repo *repository.Repo) (map[string]bool, error) {
	listing, err := repo.NativeGit(ctx, nil, "", "ls-tree", "-r", "--name-only", "HEAD")
	if err != nil {
		return nil, err
	}
	available := map[string]bool{}
	for _, name := range strings.Split(strings.TrimRight(string(listing), "\n"), "\n") {
		if name != "" {
			available[name] = true
		}
	}
	return available, nil
}

// Native action body describes the owned upgrade before its marker.
func nativeActionsUpgradeBody(family string, current, latest nativeActionRelease) string {
	return "Bumps `" + family + "` to `" + latest.Tag + "` (`" + latest.SHA + "`).\n\n" +
		"The oldest pin in this family is `" + current.Tag + "` (`" + current.SHA + "`)."
}

// Native action marker owns one family upgrade proposal.
func nativeActionsUpgradeMarkerLine(family string) string {
	return "<!-- " + NativeActionsUpgradeMarker + ":" + family + " -->"
}

// Native actions command runs one fixed consumer outside the candidate code path.
func nativeActionsCommand(ctx context.Context, directory string, argv ...string) error {
	if len(argv) == 0 || argv[0] == "" {
		return errors.New("empty Actions consumer command")
	}
	command := exec.CommandContext(ctx, argv[0], argv[1:]...)
	command.Dir = directory
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s failed: %w: %s", strings.Join(argv, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}
