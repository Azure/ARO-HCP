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
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/workspace"
)

// upgradeMarker names the marker that owns one family upgrade proposal.
const upgradeMarker = "actions-upgrade"

// upgradeBranch prefixes branches created for upgrade proposals.
const upgradeBranch = "agentic-actions-upgrade-"

// Prepares a candidate worktree for an outdated family and proves its update before committing.
func actionsPrepare(ctx context.Context, read ReadFunc, repo *repository.Repo, base string, record Record, pins []actionPin, latest actionRelease, options Options) (Record, error) {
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
	sources, err := actionWrite(candidate.Path(), pins, latest)
	if err != nil {
		return record, err
	}
	changed, err := actionsGenerate(ctx, candidate, base, sources, options)
	if err != nil {
		return record, err
	}
	lagging, err := actionsValidate(ctx, read, candidate, base, family, latest, changed)
	if err != nil {
		return record, err
	}
	record.CompilerLag = lagging
	if err := actionsCommit(ctx, candidate.Root, family, latest, changed); err != nil {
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
	record.Branch = upgradeBranch + strings.ReplaceAll(family, "/", "-") + "-" + latest.Tag + "-" + base[:12]
	record.Title = "chore(actions): bump " + family + " to " + latest.Tag
	record.Body = actionsUpgradeBody(family, actionRelease{Tag: record.Current, SHA: record.CurrentSHA}, latest)
	if lagging {
		record.Body += "\n\nCompiler-injected pins stay at the revision emitted by the pinned gh-aw compiler. The compiler reconciliation workflow owns those pins."
	}
	record.Body += "\n\n" + actionsUpgradeMarkerLine(family)
	record.Candidate = candidate.Path()
	return record, nil
}

// Action abandonment removes candidates prepared before a later family failed.
func actionsAbandon(ctx context.Context, repo *repository.Repo, records []Record) error {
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

// Action rewrite pins every consumer of one family to the selected release.
func actionWrite(root string, pins []actionPin, latest actionRelease) ([]string, error) {
	byManifest := map[string][]actionPin{}
	for _, pin := range pins {
		byManifest[pin.Manifest] = append(byManifest[pin.Manifest], pin)
	}
	manifests := make([]string, 0, len(byManifest))
	for name := range byManifest {
		manifests = append(manifests, name)
	}
	sort.Strings(manifests)
	for _, name := range manifests {
		if !policy.SafeRepositoryPath(name) {
			return nil, policy.RejectEvidence("unsafe Actions consumer path: " + name)
		}
		filename := filepath.Join(root, name)
		content, err := os.ReadFile(filename)
		if err != nil {
			return nil, err
		}
		updated, err := actionRewrite(string(content), name, byManifest[name], latest)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filename, []byte(updated), 0o644); err != nil {
			return nil, err
		}
	}
	return manifests, nil
}

// Action rewrite changes only the pin and its descriptive version comment.
func actionRewrite(text, filename string, pins []actionPin, latest actionRelease) (string, error) {
	lines := linesOf(text)
	for _, pin := range pins {
		if pin.Line < 0 || pin.Line >= len(lines) {
			return "", policy.RejectEvidence("Actions pin line moved: " + pin.Manifest)
		}
		line := lines[pin.Line]
		match := usesLine.FindStringSubmatch(line)
		if match == nil || match[2] != pin.Package || match[3] != pin.Pin {
			return "", policy.RejectEvidence("Actions pin line changed during rewrite: " + pin.Manifest)
		}
		next := latest.SHA
		if strings.HasSuffix(filename, ".md") && !shaPattern.MatchString(pin.Pin) {
			next = latest.Tag
		}
		if pin.Pin == next {
			continue
		}
		updated := strings.Replace(line, "@"+pin.Pin, "@"+next, 1)
		if strings.Contains(line, "#") {
			updated = actionReleaseComment(updated, latest.Tag)
		} else if !strings.HasSuffix(filename, ".md") {
			updated = strings.TrimRight(updated, " \t") + " # " + latest.Tag
		}
		lines[pin.Line] = updated
	}
	updated := strings.Join(lines, "\n")
	if strings.HasSuffix(text, "\n") {
		updated += "\n"
	}
	return updated, nil
}

// Replaces only the release tag, preserving the comment's spacing and rationale.
func actionReleaseComment(line, tag string) string {
	head, comment, _ := strings.Cut(line, "#")
	text := strings.TrimLeft(comment, " \t")
	end := strings.IndexAny(text, " \t\r")
	if end == -1 {
		end = len(text)
	}
	if !isStableTag(text[:end]) {
		return line
	}
	return head + "#" + comment[:len(comment)-len(text)] + tag + text[end:]
}

// Action compiler resolves the trusted compiler outside any candidate worktree.
func actionsCompiler(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		return "", fmt.Errorf("resolve compiler path: %w", err)
	}
	return absolute, nil
}

// Regenerates compiled consumers and checks lint and formatting for changed workflows.
func actionsGenerate(ctx context.Context, candidate *workspace.Candidate, base string, sources []string, options Options) ([]string, error) {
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
	argv = append([]string{"yamlfmt", "-conf", ".yamlfmt.yaml", "-lint"}, yaml...)
	if err := options.Command(ctx, candidate.Path(), argv...); err != nil {
		return nil, fmt.Errorf("check candidate workflow formatting: %w", err)
	}
	return changed, nil
}

// Action commit records the validated candidate revision.
func actionsCommit(ctx context.Context, repo *repository.Repo, family string, latest actionRelease, changed []string) error {
	if _, err := repo.NativeGit(ctx, nil, "", append([]string{"add", "-A", "--"}, changed...)...); err != nil {
		return err
	}
	if _, err := repo.NativeGit(ctx, nil, "", "commit", "-m", "chore(actions): bump "+family+" to "+latest.Tag); err != nil {
		return err
	}
	return nil
}

// Action validation proves scope, pin transitions, coverage and official identity.
// It reports whether compiled consumers kept same-family pins below the target release.
func actionsValidate(ctx context.Context, read ReadFunc, candidate *workspace.Candidate, base, family string, latest actionRelease, changed []string) (bool, error) {
	if err := actionsScope(changed); err != nil {
		return false, err
	}
	lagging := false
	intents := []map[string]any{}
	lockChanged := false
	for _, name := range changed {
		before, err := candidate.Root.NativeGit(ctx, nil, "", "show", base+":"+name)
		if err != nil {
			return false, fmt.Errorf("read base consumer %s: %w", name, err)
		}
		after, err := os.ReadFile(filepath.Join(candidate.Path(), name))
		if err != nil {
			return false, err
		}
		if name == ".github/aw/actions-lock.json" {
			lockChanged = true
			continue
		}
		entries, err := Changes(ctx, read, name, string(before), string(after), true)
		if err != nil {
			return false, err
		}
		for _, entry := range entries {
			if Family(entry["package"].(string)) != family {
				return false, policy.RejectEvidence("replacement changes an unrelated action family: " + name)
			}
			if entry["target"] != latest.SHA && entry["target"] != latest.Tag {
				return false, policy.RejectEvidence("replacement target does not match the selected release: " + name)
			}
			intents = append(intents, map[string]any{
				"ecosystem": "actions", "package": entry["package"], "old": entry["old"],
				"target": latest.SHA, "manifest": entry["manifest"], "key": entry["key"], "direct": true,
			})
		}
	}
	if len(intents) == 0 {
		return false, errors.New("candidate has no Actions pin changes")
	}
	if lockChanged {
		before, err := candidate.Root.NativeGit(ctx, nil, "", "show", base+":.github/aw/actions-lock.json")
		if err != nil {
			return false, fmt.Errorf("read base compiler actions lock: %w", err)
		}
		after, err := os.ReadFile(filepath.Join(candidate.Path(), ".github/aw/actions-lock.json"))
		if err != nil {
			return false, err
		}
		if err := ValidateLockChanges(ctx, read, string(before), string(after), family, intents); err != nil {
			return false, err
		}
	}
	available, err := actionAvailable(ctx, candidate.Root)
	if err != nil {
		return false, err
	}
	reader := func(name string) (string, error) {
		content, err := os.ReadFile(filepath.Join(candidate.Path(), name))
		return string(content), err
	}
	for _, intent := range intents {
		if err := VerifyCoverage(ctx, read, intent["manifest"].(string), intent["package"].(string), latest.SHA, reader, available); err != nil {
			return false, err
		}
	}
	consumers := slices.Clone(changed)
	for name := range available {
		if strings.HasPrefix(name, ".github/workflows/") && strings.HasSuffix(name, ".lock.yml") &&
			available[Stem(name)+".md"] && !slices.Contains(changed, name) {
			consumers = append(consumers, name)
		}
	}
	sort.Strings(consumers)
	for _, name := range consumers {
		lags, err := actionsSameRelease(reader, name, family, latest, available)
		if err != nil {
			return false, err
		}
		lagging = lagging || lags
	}
	if err := VerifyOfficialRelease(ctx, read, family, latest.Tag, latest.SHA); err != nil {
		return false, err
	}
	return lagging, nil
}

// Action consumers must move every source-backed member of the family to the
// selected release. A compiled consumer may lag on a package only by its
// compiler-injected surplus: pins beyond the count its live source carries,
// which the compiler owns until a newer compiler release replaces them.
// Reports whether any such pins remain.
func actionsSameRelease(reader func(string) (string, error), name, family string, latest actionRelease, available map[string]bool) (bool, error) {
	text, err := reader(name)
	if err != nil {
		return false, err
	}
	compiled := strings.HasSuffix(name, ".lock.yml")
	pins := actionPinsInText(name, text)
	lagging := map[string]int{}
	for _, pin := range pins {
		if pin.Family != family {
			continue
		}
		if pin.Pin == latest.SHA || pin.Pin == latest.Tag {
			continue
		}
		if !compiled {
			return false, policy.RejectEvidence("consumer keeps another member of the family on a different release: " + name)
		}
		lagging[pin.Package]++
	}
	if len(lagging) == 0 {
		return false, nil
	}
	sourceCounts := map[string]int{}
	source := Stem(name) + ".md"
	if available[source] {
		text, err := reader(source)
		if err != nil {
			return false, fmt.Errorf("read source for compiler pin inventory %s: %w", name, err)
		}
		for _, pin := range actionPinsInText(source, text) {
			if pin.Family == family {
				sourceCounts[pin.Package]++
			}
		}
	}
	for pkg, count := range lagging {
		total := 0
		for _, pin := range pins {
			if pin.Package == pkg {
				total++
			}
		}
		if count > total-sourceCounts[pkg] {
			return false, policy.RejectEvidence("consumer keeps another member of the family on a different release: " + name)
		}
	}
	return true, nil
}

// Action scope allows only editable workflows and the compiler actions lock.
func actionsScope(paths []string) error {
	for _, name := range paths {
		if name == ".github/aw/actions-lock.json" {
			continue
		}
		if strings.HasPrefix(name, ".github/workflows/") && (strings.HasSuffix(name, ".md") || strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
			continue
		}
		return policy.RejectEvidence("unsupported Actions upgrade path: " + name)
	}
	return nil
}

// Action availability set is the complete consumer tree of the candidate.
func actionAvailable(ctx context.Context, repo *repository.Repo) (map[string]bool, error) {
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

// Action body describes the owned upgrade before its marker.
func actionsUpgradeBody(family string, current, latest actionRelease) string {
	return "Bumps `" + family + "` to `" + latest.Tag + "` (`" + latest.SHA + "`).\n\n" +
		"The oldest pin in this family is `" + current.Tag + "` (`" + current.SHA + "`)."
}

// Action marker owns one family upgrade proposal.
func actionsUpgradeMarkerLine(family string) string {
	return "<!-- " + upgradeMarker + ":" + family + " -->"
}

// Actions command runs one fixed consumer outside the candidate code path.
func actionsCommand(ctx context.Context, directory string, argv ...string) error {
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
