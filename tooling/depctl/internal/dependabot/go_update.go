// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/model"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/schema"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// GoUpdateRequest identifies two local Git trees prepared in the trusted maintenance job.
// The publisher never accepts a patch or command from the agent.
type GoUpdateRequest struct {
	schema.Envelope
	Base     string                     `json:"base"`
	Metadata string                     `json:"metadata"`
	Tree     string                     `json:"tree"`
	Updates  []discovery.GoModuleUpdate `json:"updates"`
}

// Group related direct updates only. Go resolves companion requirements outside the group.
func goFamily(name string) string {
	switch {
	case strings.HasPrefix(name, "k8s.io/"), strings.HasPrefix(name, "sigs.k8s.io/"):
		return "kubernetes"
	case strings.HasPrefix(name, "go.opentelemetry.io/"):
		return "opentelemetry"
	case strings.HasPrefix(name, "github.com/Azure/ARO-Tools/"):
		return "github.com/Azure/ARO-Tools"
	default:
		return nativeUpgradeFamily("go", name)
	}
}

// Use a stable family prefix even when individual module targets advance.
func goBranchPrefix(family string) string {
	digest := sha256.Sum256([]byte(family))
	return fmt.Sprintf("depctl-go-%x-", digest[:12])
}

// Leave existing robot branches, including held and legacy proposals, untouched.
func openGoUpdate(open []githublib.PullRequest, updates []discovery.GoModuleUpdate) int {
	prefix := goBranchPrefix(goFamily(updates[0].Module))
	for _, pr := range open {
		if pr.Author != policy.Robot || pr.BaseRef != "main" || pr.HeadRepo != pr.BaseRepo {
			continue
		}
		if strings.HasPrefix(pr.HeadRef, prefix) {
			return pr.Number
		}
		if !strings.HasPrefix(pr.HeadRef, "native-dependabot-") {
			continue
		}
		for _, row := range updates {
			legacy := sha256.Sum256([]byte("go:" + nativeUpgradeFamily("go", row.Module)))
			if strings.HasPrefix(pr.HeadRef, fmt.Sprintf("native-dependabot-%x", legacy[:12])) {
				return pr.Number
			}
		}
	}
	return 0
}

// PrepareGoUpdate tries each available family in isolation and emits at most one proposal.
func PrepareGoUpdate(ctx context.Context, repo *repository.Repo, plan discovery.GoUpdatePlan, workDir string, open []githublib.PullRequest, diagnostics io.Writer) (*GoUpdateRequest, error) {
	base, err := repo.Head(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve update base: %w", err)
	}
	if base != plan.BaseSHA {
		return nil, errors.New("checkout revision does not match the Go plan")
	}
	groups := map[string][]discovery.GoModuleUpdate{}
	var failures []error
	for _, row := range plan.Modules {
		switch row.Status {
		case model.VersionOutdated:
			family := goFamily(row.Module)
			groups[family] = append(groups[family], row)
		case model.VersionError:
			failures = append(failures, fmt.Errorf("resolve %s: %s", row.Module, row.Reason))
		}
	}
	for _, family := range slices.Sorted(maps.Keys(groups)) {
		updates := groups[family]
		if number := openGoUpdate(open, updates); number != 0 {
			fmt.Fprintf(diagnostics, "%s: already tracked by PR #%d\n", family, number)
			continue
		}
		request, err := prepareGoFamily(ctx, repo, base, workDir, updates)
		if err == nil {
			return request, nil
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("prepare %s: %w", family, ctx.Err())
		}
		failure := fmt.Errorf("prepare %s: %w", family, err)
		fmt.Fprintln(diagnostics, failure)
		failures = append(failures, failure)
	}
	return nil, errors.Join(failures...)
}

// Prepare from the pinned commit, never the user's checkout or an incoming PR branch.
func prepareGoFamily(ctx context.Context, repo *repository.Repo, base, workDir string, updates []discovery.GoModuleUpdate) (_ *GoUpdateRequest, err error) {
	byDir := map[string][]string{}
	for _, row := range updates {
		if err := module.Check(row.Module, row.Target); err != nil || semver.Prerelease(row.Target) != "" {
			return nil, fmt.Errorf("invalid stable Go target %s@%s", row.Module, row.Target)
		}
		for _, pin := range row.Consumers {
			if pin.Indirect || semver.Compare(pin.Current, row.Target) >= 0 {
				continue
			}
			if !policy.SafeRepositoryPath(pin.Manifest) || path.Base(pin.Manifest) != "go.mod" || nativeVendorPath(pin.Manifest) {
				return nil, fmt.Errorf("invalid Go consumer %q", pin.Manifest)
			}
			if err := checkDirectPin(ctx, repo, base, pin.Manifest, row.Module, pin.Current); err != nil {
				return nil, fmt.Errorf("Go plan does not match base: %w", err)
			}
			dir := path.Dir(pin.Manifest)
			byDir[dir] = append(byDir[dir], row.Module+"@"+row.Target)
		}
	}
	if len(byDir) == 0 {
		return nil, errors.New("no direct requirements to upgrade")
	}
	attempt, err := os.MkdirTemp(workDir, "go-update-*")
	if err != nil {
		return nil, fmt.Errorf("create Go update directory: %w", err)
	}
	root := filepath.Join(attempt, "candidate")
	if err := repo.AddWorktree(ctx, root, base); err != nil {
		return nil, fmt.Errorf("check out Go update base: %w", err)
	}
	defer func() { err = errors.Join(err, repo.RemoveWorktree(context.WithoutCancel(ctx), root)) }()
	v, err := newNativeCandidate(root, filepath.Join(attempt, "logs"), nil)
	if err != nil {
		return nil, fmt.Errorf("initialize Go candidate: %w", err)
	}
	env := []string{"GH_TOKEN=", "GITHUB_TOKEN=", "CI_TOKEN=", "GOTOOLCHAIN=local"}
	for _, dir := range slices.Sorted(maps.Keys(byDir)) {
		command := nativeCandidateCommand{name: "go-get", directory: dir, argv: append([]string{"go", "get"}, byDir[dir]...), environment: append(env, "GOWORK=off")}
		if _, err := v.run(ctx, command, ""); err != nil {
			return nil, fmt.Errorf("update %s: %w", dir, err)
		}
	}
	for _, target := range []string{"vendor", "verify-vendor"} {
		command := nativeCandidateCommand{name: target, directory: ".", argv: []string{"make", target}, environment: append(env, "GOWORK="+filepath.Join(root, "go.work"))}
		if _, err := v.run(ctx, command, ""); err != nil {
			return nil, fmt.Errorf("regenerate Go workspace: %w", err)
		}
	}
	if err := v.stage(ctx, base, ""); err != nil {
		return nil, fmt.Errorf("stage Go update: %w", err)
	}
	if err := v.updateHelmFixtures(ctx, base, env); err != nil {
		return nil, fmt.Errorf("regenerate Helm fixtures: %w", err)
	}
	tree, err := v.git(ctx, "", "write-tree")
	if err != nil {
		return nil, fmt.Errorf("record generated tree: %w", err)
	}
	// Derive the first commit from the same index, excluding both generated vendor trees.
	if _, err := v.git(ctx, "", append([]string{"reset", "-q", base, "--"}, nativeVendors...)...); err != nil {
		return nil, fmt.Errorf("separate generated vendor files: %w", err)
	}
	metadata, err := v.git(ctx, "", "write-tree")
	if err != nil {
		return nil, fmt.Errorf("record Go metadata: %w", err)
	}
	request := &GoUpdateRequest{Envelope: schema.Envelope{SchemaVersion: schema.Version, Kind: "GoUpdateRequest"}, Base: base, Metadata: metadata, Tree: tree, Updates: updates}
	if _, err := request.Validate(ctx, repo); err != nil {
		return nil, fmt.Errorf("validate generated Go update: %w", err)
	}
	v.results["status"], v.results["candidate_tree"] = "passed", tree
	return request, v.save()
}

// UpdateHelmFixtures refreshes tracked template snapshots when the renderer's dependencies change.
// Only fixture files are staged after running the test, never edits to the resolved graph.
func (v *nativeCandidate) updateHelmFixtures(ctx context.Context, base string, env []string) error {
	const directory = "tooling/helmtest"
	changed, err := v.git(ctx, "", "diff", "--cached", "--name-only", base, "--", directory+"/go.mod")
	if err != nil || changed == "" {
		return err
	}
	binary := filepath.Join(v.attempt, "helmtest")
	build := nativeCandidateCommand{
		name: "compile-helmtest", directory: directory,
		argv:        []string{"go", "test", "-mod=vendor", "-c", "-o", binary, "."},
		environment: append(env, "GOWORK="+filepath.Join(v.root, "go.work"), "CGO_ENABLED=0"),
	}
	if _, err := v.run(ctx, build, ""); err != nil {
		return fmt.Errorf("compile renderer: %w", err)
	}
	args := []string{binary, "-test.run=^TestHelmTemplate$"}
	if image := os.Getenv("DEPCTL_HELM_TEST_IMAGE"); image != "" {
		// The hosted test cannot access the runner, the Git object database or the publisher.
		args = []string{"docker", "run", "--rm", "--network=none", "--cap-drop=ALL", "--security-opt=no-new-privileges",
			"--user", strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()),
			"--volume", v.root + ":/repo", "--volume", binary + ":/helmtest:ro", "--workdir", "/repo/" + directory,
			"--env", "UPDATE=true", image, "/helmtest", "-test.run=^TestHelmTemplate$"}
	}
	if _, err := v.run(ctx, nativeCandidateCommand{name: "render-helm", directory: directory, argv: args, environment: append(env, "UPDATE=true")}, ""); err != nil {
		return fmt.Errorf("render templates: %w", err)
	}
	_, err = v.git(ctx, "", "add", "-u", "--", ":(glob)**/zz_fixture_TestHelmTemplate_*.yaml")
	return err
}

// CheckInputs validates the local object names and family before Git or GitHub access.
func (r GoUpdateRequest) CheckInputs() error {
	if len(r.Updates) == 0 || !repository.IsCommit(r.Base) || !repository.IsCommit(r.Metadata) || !repository.IsCommit(r.Tree) {
		return errors.New("missing Go update or invalid Git object ID")
	}
	family := goFamily(r.Updates[0].Module)
	for _, row := range r.Updates {
		if row.Status != model.VersionOutdated || goFamily(row.Module) != family || module.Check(row.Module, row.Target) != nil || semver.Prerelease(row.Target) != "" {
			return fmt.Errorf("invalid Go update for %s", row.Module)
		}
	}
	return nil
}

// Check the exact direct requirement in a committed manifest, never the working copy.
func checkDirectPin(ctx context.Context, repo *repository.Repo, revision, manifest, name, version string) error {
	data, err := repo.NativeGit(ctx, nil, "", "show", revision+":"+manifest)
	if err != nil {
		return fmt.Errorf("read %s: %w", manifest, err)
	}
	file, err := modfile.Parse(manifest, data, nil)
	if err != nil {
		return fmt.Errorf("parse %s: %w", manifest, err)
	}
	for _, req := range file.Require {
		if !req.Indirect && req.Mod.Path == name && req.Mod.Version == version {
			return nil
		}
	}
	return fmt.Errorf("%s does not directly require %s@%s", manifest, name, version)
}

// Validate checks the commit split and every requested direct pin after Go resolves the graph.
func (r GoUpdateRequest) Validate(ctx context.Context, repo *repository.Repo) ([]string, error) {
	if err := r.CheckInputs(); err != nil {
		return nil, err
	}
	metadata, err := repo.ChangedPathsBetween(ctx, r.Base, r.Metadata)
	if err != nil {
		return nil, fmt.Errorf("read Go metadata paths: %w", err)
	}
	vendor, err := repo.ChangedPathsBetween(ctx, r.Metadata, r.Tree)
	if err != nil {
		return nil, fmt.Errorf("read vendor paths: %w", err)
	}
	if len(metadata) == 0 {
		return nil, errors.New("empty Go publication")
	}
	rendered := slices.Contains(metadata, "tooling/helmtest/go.mod")
	for _, file := range metadata {
		if nativeVendorPath(file) {
			return nil, fmt.Errorf("vendoring in metadata commit: %s", file)
		}
		if rendered && strings.HasPrefix(path.Base(file), "zz_fixture_TestHelmTemplate_") && strings.HasSuffix(file, ".yaml") {
			continue
		}
		if err := nativeValidateReplacementPaths([]string{file}, nativeInventoryGroup{Ecosystem: "go"}); err != nil {
			return nil, fmt.Errorf("validate Go metadata: %w", err)
		}
	}
	for _, file := range vendor {
		if !nativeVendorPath(file) {
			return nil, fmt.Errorf("non-vendor file in vendor commit: %s", file)
		}
	}
	for _, row := range r.Updates {
		changed := false
		for _, pin := range row.Consumers {
			if pin.Indirect || semver.Compare(pin.Current, row.Target) >= 0 {
				continue
			}
			if !slices.Contains(metadata, pin.Manifest) {
				return nil, fmt.Errorf("unchanged Go manifest: %s", pin.Manifest)
			}
			if err := checkDirectPin(ctx, repo, r.Tree, pin.Manifest, row.Module, row.Target); err != nil {
				return nil, fmt.Errorf("verify Go update: %w", err)
			}
			changed = true
		}
		if !changed {
			return nil, fmt.Errorf("no direct upgrade for %s", row.Module)
		}
	}
	// Scope checks above cover both sides of a rename. GitHub reports only the new filename.
	paths, err := repo.NativeGit(ctx, nil, "", "diff", "--name-only", "--find-renames", "-z", r.Base, r.Tree, "--")
	if err != nil {
		return nil, fmt.Errorf("list Go proposal files: %w", err)
	}
	names := nativeCandidateNames(string(paths))
	if len(names) >= githublib.MaxPublicationFiles {
		return nil, fmt.Errorf("Go publication must contain fewer than %d files", githublib.MaxPublicationFiles)
	}
	return names, nil
}
