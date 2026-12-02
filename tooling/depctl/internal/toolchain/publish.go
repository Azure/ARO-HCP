// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package toolchain

import (
	"context"
	"encoding/json"
	"fmt"
	"go/version"
	"os"
	"regexp"
	"time"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

var publicationSHA = regexp.MustCompile(`^[a-f0-9]{40}$`)

// ReadPublicationPlan binds a candidate to the single trusted workflow's readiness artifact.
func ReadPublicationPlan(path string) (Plan, error) {
	var plan Plan
	data, err := os.ReadFile(path)
	if err != nil {
		return plan, fmt.Errorf("read readiness evidence: %w", err)
	}
	if err := json.Unmarshal(data, &plan); err != nil {
		return plan, fmt.Errorf("decode readiness evidence: %w", err)
	}
	maintenance := plan.Status == "blocked" && len(plan.OverlappingPRs) == 1
	if plan.Schema != 1 || plan.Repo != Repository || !publicationSHA.MatchString(plan.BaseSHA) || !patchVersion.MatchString("go"+plan.Target) ||
		plan.Status != "ready" && !maintenance {
		return plan, fmt.Errorf("invalid publication readiness evidence")
	}
	if plan.Builder == nil || !builderBuildID.MatchString(plan.Builder.BuildID) ||
		!patchVersion.MatchString(plan.Builder.Version) || version.Compare(plan.Builder.Version, "go"+plan.Target) < 0 ||
		plan.Builder.FinishedAt.After(time.Now()) || time.Since(plan.Builder.FinishedAt) > builderMaxAge {
		return plan, fmt.Errorf("publication requires fresh evidence of the promoted Prow compiler")
	}
	return plan, nil
}

// RecheckPublication verifies the candidate and whether it is still needed and safe to publish.
func RecheckPublication(ctx context.Context, root string, plan Plan) error {
	if _, _, err := PublicationCandidate(ctx, root, plan); err != nil {
		return fmt.Errorf("recheck Go upgrade candidate: %w", err)
	}
	_, err := checkPublicationReadiness(ctx, plan)
	return err
}

// Checks the live target version and duplicate inventory, returning the checked base SHA.
func checkPublicationReadiness(ctx context.Context, plan Plan) (string, error) {
	base, err := defaultHead(ctx, plan.Repo)
	if err != nil {
		return "", fmt.Errorf("resolve current publication base: %w", err)
	}
	if err := checkPublicationBase(ctx, plan, base); err != nil {
		return "", err
	}
	open, err := openUpgrades(ctx, plan.Repo)
	if err != nil {
		return "", fmt.Errorf("recheck automated Go upgrade proposals: %w", err)
	}
	if len(open) > 0 {
		return "", blockedf("automated Go upgrade PR #%d is already open", open[0].Number)
	}
	return base, nil
}

// Checks the workspace compiler requirement at an immutable base not already trusted by the plan.
func checkPublicationBase(ctx context.Context, plan Plan, base string) error {
	if base == plan.BaseSHA {
		return nil
	}
	body, err := readGitHubFile(ctx, plan.Repo, "go.work", base)
	if err != nil {
		return fmt.Errorf("read workspace compiler directives at %s: %w", base, err)
	}
	return checkPublicationTarget(body, plan.Target)
}

// Blocks a candidate when main already requires its target Go version or newer.
func checkPublicationTarget(body, target string) error {
	workspace, err := parseWorkspaceVersion([]byte(body))
	if err != nil {
		return fmt.Errorf("inspect current workspace version: %w", err)
	}
	current := "go" + stableDirectiveVersion(workspace.Go)
	if !version.IsValid(current) {
		return fmt.Errorf("missing or invalid Go version in current go.work")
	}
	if version.Compare(current, "go"+target) >= 0 {
		return blockedf("main already requires Go %s", workspace.Go)
	}
	if version.Compare(workspace.Toolchain, "go"+target) > 0 {
		return blockedf("main already requests newer toolchain %s", workspace.Toolchain)
	}
	return nil
}

// PublicationCandidate checks the candidate is one clean commit on the exact trusted base.
func PublicationCandidate(ctx context.Context, root string, plan Plan) (string, []string, error) {
	repo, err := repository.Open(root)
	if err != nil {
		return "", nil, fmt.Errorf("open publication checkout: %w", err)
	}
	if err := requireCleanCandidate(ctx, repo); err != nil {
		return "", nil, err
	}
	parent, err := repo.Resolve(ctx, "HEAD^1")
	if err != nil {
		return "", nil, fmt.Errorf("resolve candidate parent: %w", err)
	}
	if parent != plan.BaseSHA {
		return "", nil, blockedf("candidate is not based on the planned default branch")
	}
	head, err := repo.Head(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("read candidate HEAD: %w", err)
	}
	paths, err := repo.ChangedPathsBetween(ctx, plan.BaseSHA, head)
	if err != nil {
		return "", nil, fmt.Errorf("inspect candidate changes: %w", err)
	}
	if len(paths) == 0 {
		return "", nil, fmt.Errorf("empty toolchain upgrade")
	}
	for _, path := range paths {
		if !allowedCandidatePath(path) {
			return "", nil, fmt.Errorf("candidate contains unexpected path %s", path)
		}
	}
	return head, paths, nil
}
