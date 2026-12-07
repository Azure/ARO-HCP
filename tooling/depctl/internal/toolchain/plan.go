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

package toolchain

import (
	"context"
	"errors"
	"fmt"
	"go/version"
	"net/http"
	"os"
	"strings"

	"golang.org/x/mod/modfile"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

// Repository is the only repository supported by the readiness plan.
const Repository = "Azure/ARO-HCP"

// ErrBlocked distinguishes a normal readiness blocker from an unexpected verification error.
var ErrBlocked = errors.New("go toolchain upgrade blocked")

// Plan binds an official stable patch to the exact base and its readiness evidence.
type Plan struct {
	Schema         int              `json:"schema"`
	Status         string           `json:"status"`
	Repo           string           `json:"repo"`
	Current        string           `json:"current"`
	Target         string           `json:"target"`
	BaseSHA        string           `json:"base_sha"`
	Reason         string           `json:"reason"`
	OverlappingPRs []Upgrade        `json:"overlapping_prs"`
	Builder        *BuilderEvidence `json:"builder,omitempty"`
}

// MakePlan discovers toolchain readiness without changing the checkout or remote state.
func MakePlan(ctx context.Context, root, repo string, client *http.Client) (Plan, error) {
	plan := Plan{Schema: 1, Repo: repo, Status: "blocked", OverlappingPRs: []Upgrade{}}
	if repo != Repository || client == nil {
		return plan, fmt.Errorf("toolchain planning requires %s and a release HTTP client", Repository)
	}
	if err := populatePlan(ctx, root, client, &plan, verifyDefaultHead, openUpgrades); err != nil {
		if errors.Is(err, ErrBlocked) {
			plan.Reason = err.Error()
			return plan, nil
		}
		return plan, fmt.Errorf("determine Go toolchain readiness: %w", err)
	}
	return plan, nil
}

// PopulatePlan stops at the first unverified prerequisite.
func populatePlan(ctx context.Context, root string, client *http.Client, plan *Plan,
	verifyBase func(context.Context, string, string) error, listUpgrades func(context.Context, string) ([]Upgrade, error)) error {
	repo, err := repository.Open(root)
	if err != nil {
		return fmt.Errorf("open checkout: %w", err)
	}
	status, err := repo.NativeGit(ctx, nil, "", "--no-optional-locks", "status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none")
	if err != nil {
		return fmt.Errorf("inspect tracked checkout: %w", err)
	}
	if len(status) != 0 {
		return fmt.Errorf("plan requires a clean tracked checkout")
	}
	head, err := repo.NativeGit(ctx, nil, "", "rev-parse", "--show-toplevel", "HEAD")
	if err != nil {
		return fmt.Errorf("resolve checkout revision: %w", err)
	}
	top, sha, _ := strings.Cut(strings.TrimSuffix(string(head), "\n"), "\n")
	if top != root || !repository.IsCommit(sha) {
		return fmt.Errorf("--root must name the top-level Git checkout")
	}
	plan.BaseSHA = sha
	if err := verifyBase(ctx, plan.Repo, plan.BaseSHA); err != nil {
		return fmt.Errorf("verify checkout revision: %w", err)
	}
	checkout, err := os.OpenRoot(root)
	if err != nil {
		return fmt.Errorf("open checkout files: %w", err)
	}
	defer checkout.Close()
	workspace, err := readWorkspaceVersion(checkout)
	if err != nil {
		return err
	}
	plan.Current = stableDirectiveVersion(workspace.Go)
	releases, err := fetchReleases(ctx, client)
	if err != nil {
		return fmt.Errorf("select official Go patch: %w", err)
	}
	latest, err := latestPatch(plan.Current, releases)
	if err != nil {
		return fmt.Errorf("select official Go patch: %w", err)
	}
	if version.Compare(workspace.Toolchain, "go"+latest) > 0 {
		return blockedf("go.work already requests newer toolchain %s", workspace.Toolchain)
	}
	plan.Target = latest
	if workspace.Go == latest && (workspace.Toolchain == "" || workspace.Toolchain == "go"+latest) {
		plan.Status, plan.Reason = "current", fmt.Sprintf("workspace already requests Go %s", latest)
		return nil
	}
	builder, err := readBuilderEvidence(ctx, client)
	if err != nil {
		return fmt.Errorf("verify Prow builder readiness: %w", err)
	}
	plan.Builder = &builder
	plan.Target, err = supportedPatch(plan.Current, builder.Version, releases)
	if err != nil {
		return fmt.Errorf("select builder-supported Go patch: %w", err)
	}
	if version.Compare(workspace.Toolchain, "go"+plan.Target) > 0 {
		return blockedf("go.work requests toolchain %s newer than builder-supported Go %s", workspace.Toolchain, plan.Target)
	}
	if plan.Target == plan.Current && (workspace.Toolchain == "" || workspace.Toolchain == "go"+plan.Target) {
		plan.Status, plan.Reason = "current", fmt.Sprintf("Prow builder supports only Go %s; latest official is %s", plan.Target, latest)
		return nil
	}
	plan.OverlappingPRs, err = listUpgrades(ctx, plan.Repo)
	if err != nil {
		return fmt.Errorf("inspect existing upgrades: %w", err)
	}
	if len(plan.OverlappingPRs) != 0 {
		return blockedf("automated Go upgrade PR #%d is already open", plan.OverlappingPRs[0].Number)
	}
	plan.Status, plan.Reason = "ready", fmt.Sprintf("builder-supported Go %s is ready for candidate preparation (latest official %s)", plan.Target, latest)
	return nil
}

type workspaceVersion struct {
	Go        string
	Toolchain string
}

// ReadWorkspaceVersion reads the declared Go and toolchain versions without normalizing them to the running compiler.
func readWorkspaceVersion(checkout *os.Root) (workspaceVersion, error) {
	var result workspaceVersion
	info, err := checkout.Lstat("go.work")
	if err != nil {
		return result, fmt.Errorf("inspect go.work: %w", err)
	}
	if !info.Mode().IsRegular() {
		return result, fmt.Errorf("go.work must be a regular file")
	}
	data, err := checkout.ReadFile("go.work")
	if err != nil {
		return result, fmt.Errorf("read go.work: %w", err)
	}
	return parseWorkspaceVersion(data)
}

// Parses the declared Go and toolchain versions without applying compiler defaults.
func parseWorkspaceVersion(data []byte) (workspaceVersion, error) {
	var result workspaceVersion
	file, err := modfile.ParseWork("go.work", data, nil)
	if err != nil {
		return result, fmt.Errorf("parse workspace compiler directives: %w", err)
	}
	if file.Go != nil {
		result.Go = file.Go.Version
	}
	if file.Toolchain != nil {
		result.Toolchain = file.Toolchain.Name
	}
	return result, nil
}
