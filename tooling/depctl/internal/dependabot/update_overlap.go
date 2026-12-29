// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// Inspect the actual generated tree, including upgrades selected by the resolver.
func (r UpdateRequest) resolvedOverlap(ctx context.Context, repo *repository.Repo, paths []string, proposals []proposalEvidence) (int, error) {
	if len(proposals) == 0 {
		return 0, nil
	}
	changes, err := r.changedPins(ctx, repo, paths)
	if err != nil {
		return 0, fmt.Errorf("compare generated pins: %w", err)
	}
	reserved := reservations(proposals, r.Ecosystem, changes)
	for _, change := range changes {
		if number := reserved[updateFamily(r.Ecosystem, change.Package)]; number != 0 {
			return number, nil
		}
	}
	return 0, nil
}

// Read immutable head evidence rather than trusting the PR title or branch family.
func headPins(ctx context.Context, raw RawAPI, repo, sha, name string) (map[string]nativeResolved, error) {
	if !repository.IsCommit(sha) {
		return nil, fmt.Errorf("missing PR head for %s", name)
	}
	content, err := jsonObject(ctx, raw, fmt.Sprintf("repos/%s/contents/%s?ref=%s", repo, url.PathEscape(name), sha))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if stringField(content, "encoding") != "base64" {
		return nil, fmt.Errorf("missing contents for %s", name)
	}
	data, err := base64.StdEncoding.DecodeString(stringField(content, "content"))
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", name, err)
	}
	return manifestPins(name, data)
}

// Report uncovered consumers even though their family cannot safely be proposed twice.
func reportCoverage(ctx context.Context, diagnostics io.Writer, open []githublib.PullRequest, number int, ecosystem string, row discovery.Update, raw RawAPI) {
	for _, pr := range open {
		if pr.Number != number {
			continue
		}
		for _, consumer := range row.Consumers {
			pins, err := headPins(ctx, raw, pr.BaseRepo, pr.HeadSHA, consumer.Manifest)
			if err != nil || !pinsCover(ecosystem, row, pins) {
				fmt.Fprintf(diagnostics, "%s: alerts %v blocked by PR #%d: %s uncovered at target %s\n", row.Package, row.Alerts, number, consumer.Manifest, row.Target)
			}
		}
	}
}

// Release a routine slot only when main contains all changed pins at or above the PR head.
func coveredProposals(ctx context.Context, repo *repository.Repo, base, ecosystem string, proposals []proposalEvidence, raw RawAPI) map[int]bool {
	covered := map[int]bool{}
	for _, proposal := range proposals {
		pr := proposal.pull
		if !strings.HasPrefix(pr.HeadRef, "depctl-"+ecosystem+"-") || strings.Contains(pr.HeadRef, "-"+base[:12]+"-") {
			continue
		}
		found := false
		for _, file := range proposal.files {
			name := stringField(file, "filename")
			if ecosystem == "go" && path.Base(name) != "go.mod" || ecosystem == "npm" && name != npmLock {
				continue
			}
			packages, err := changedDependencies(Candidate{Ecosystem: ecosystem}, file, name == npmLock)
			if err != nil || !mainCovers(ctx, repo, base, pr, name, packages, raw) {
				found = false
				break
			}
			found = found || len(packages) > 0
		}
		if found {
			covered[pr.Number] = true
		}
	}
	return covered
}

// Compare each changed installation path independently, including nested npm copies.
func mainCovers(ctx context.Context, repo *repository.Repo, base string, pr githublib.PullRequest, name string, packages map[string]bool, raw RawAPI) bool {
	head, err := headPins(ctx, raw, pr.BaseRepo, pr.HeadSHA, name)
	if err != nil {
		return false
	}
	data, err := repo.NativeGit(ctx, nil, "", "show", base+":"+name)
	if err != nil {
		return false
	}
	main, err := manifestPins(name, data)
	if err != nil {
		return false
	}
	for location, pin := range head {
		if _, changed := packages[pin.Package]; !changed {
			continue
		}
		actual := main[location]
		if actual.Package != pin.Package || !patchedVersion("v"+strings.TrimPrefix(actual.Version, "v"), "v"+strings.TrimPrefix(pin.Version, "v")) {
			return false
		}
		packages[pin.Package] = false
	}
	for _, missing := range packages {
		if missing {
			return false
		}
	}
	return true
}
