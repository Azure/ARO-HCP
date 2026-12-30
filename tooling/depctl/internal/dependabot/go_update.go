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

// UpdateRequest identifies two local Git trees prepared in the trusted maintenance job.
// The publisher never accepts a patch or command from the agent.
type UpdateRequest struct {
	schema.Envelope
	Ecosystem string             `json:"ecosystem"`
	Base      string             `json:"base"`
	Metadata  string             `json:"metadata"`
	Tree      string             `json:"tree"`
	Updates   []discovery.Update `json:"updates"`
	Replace   *Replacement       `json:"replace,omitempty"`
}

// Replacement identifies a stale direct proposal to rebuild on the current base.
// The branch and PR stay the same, but their head and base advance together.
type Replacement struct {
	Number int    `json:"number"`
	Head   string `json:"head"`
	Branch string `json:"branch"`
}

var errNotPublished = errors.New("branch is not a depctl-published update")

// Group related direct updates only. Go resolves companion requirements outside the group.
func updateFamily(ecosystem, name string) string {
	if ecosystem != "go" {
		return nativeUpgradeFamily(ecosystem, name)
	}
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
func updateBranchPrefix(ecosystem, family string) string {
	digest := sha256.Sum256([]byte(family))
	return fmt.Sprintf("depctl-%s-%x-", ecosystem, digest[:12])
}

// Distinguish a matching family from a busy routine slot. Security fixes can use independent families.
func openUpdate(open []githublib.PullRequest, ecosystem string, covered map[int]bool, updates []discovery.Update) (match, busy int) {
	prefix := "depctl-" + ecosystem + "-"
	family := updateBranchPrefix(ecosystem, updateFamily(ecosystem, updates[0].Package))
	for _, pr := range open {
		if pr.Author != policy.Robot || pr.BaseRef != "main" || pr.HeadRepo != pr.BaseRepo {
			continue
		}
		if strings.HasPrefix(pr.HeadRef, family) {
			return pr.Number, 0
		}
		if len(updates[0].Alerts) == 0 && strings.HasPrefix(pr.HeadRef, prefix) {
			if ecosystem == "docker" || !covered[pr.Number] && !slices.Contains(pr.Labels, policy.HoldLabel) {
				busy = pr.Number
			}
		}
		if !strings.HasPrefix(pr.HeadRef, "native-dependabot-") {
			continue
		}
		for _, row := range updates {
			legacy := sha256.Sum256([]byte(ecosystem + ":" + nativeUpgradeFamily(ecosystem, row.Package)))
			if strings.HasPrefix(pr.HeadRef, fmt.Sprintf("native-dependabot-%x", legacy[:12])) {
				return pr.Number, 0
			}
		}
	}
	return 0, busy
}

type proposalEvidence struct {
	pull  githublib.PullRequest
	files []map[string]any
}

// Load changed manifests once for both requested and resolver-selected dependencies.
func proposalFiles(ctx context.Context, repo string, open []githublib.PullRequest, ecosystem string, raw RawAPI) ([]proposalEvidence, error) {
	var proposals []proposalEvidence
	if ecosystem == "docker" {
		return nil, nil
	}
	for _, pr := range open {
		if pr.Author != policy.Robot || pr.BaseRef != "main" || pr.HeadRepo != repo || pr.BaseRepo != repo {
			continue
		}
		if !strings.HasPrefix(pr.HeadRef, "depctl-"+ecosystem+"-") && !policy.IsSecurityProposal(policy.PullRequest{Title: pr.Title, Body: pr.Body, Labels: pr.Labels}) {
			continue
		}
		files, err := pullRequestFiles(ctx, repo, pr.Number, raw)
		if err != nil {
			return nil, fmt.Errorf("read proposal #%d: %w", pr.Number, err)
		}
		if ecosystem == "npm" {
			if err := loadNPMFiles(ctx, repo, pr.Number, files, raw); err != nil {
				return nil, fmt.Errorf("read npm pins #%d: %w", pr.Number, err)
			}
		}
		// Avoid rescanning vendored files for every planned dependency.
		files = slices.DeleteFunc(files, func(file map[string]any) bool {
			for _, key := range []string{"filename", "previous_filename"} {
				name := baseName(stringField(file, key))
				m := name == "go.mod" || name == "package.json" || lockfileNames[name]
				if m {
					return false
				}
			}
			return true
		})
		proposals = append(proposals, proposalEvidence{pull: pr, files: files})
	}
	return proposals, nil
}

// Reserve the whole family if a requested or companion pin overlaps an open proposal.
func reservations(proposals []proposalEvidence, ecosystem string, updates []discovery.Update) map[string]int {
	reserved := map[string]int{}
	for _, proposal := range proposals {
		for _, row := range updates {
			if row.Status != model.VersionOutdated {
				continue
			}
			candidate := Candidate{Ecosystem: ecosystem, Family: row.Package, Manifests: map[string]bool{}}
			for _, pin := range row.Consumers {
				candidate.Manifests[pin.Manifest] = true
			}
			family := updateFamily(ecosystem, row.Package)
			if strings.HasPrefix(proposal.pull.HeadRef, updateBranchPrefix(ecosystem, family)) || overlaps(candidate, proposal.files) != "" {
				reserved[family] = proposal.pull.Number
			}
		}
	}
	return reserved
}

// compareContains reports whether descendant contains ancestor.
func compareContains(ctx context.Context, raw RawAPI, repository, ancestor, descendant string) (bool, error) {
	comparison, err := jsonObject(ctx, raw, fmt.Sprintf("repos/%s/compare/%s...%s", repository, ancestor, descendant))
	if err != nil {
		return false, err
	}
	switch status := stringField(comparison, "status"); status {
	case "ahead", "identical":
		return true, nil
	case "behind", "diverged":
		return false, nil
	default:
		return false, fmt.Errorf("unexpected compare status %q", status)
	}
}

func commitParents(record map[string]any) []string {
	parents, _ := record["parents"].([]any)
	shas := make([]string, 0, len(parents))
	for _, parent := range parents {
		if object, ok := parent.(map[string]any); ok {
			if sha := stringField(object, "sha"); sha != "" {
				shas = append(shas, sha)
			}
		}
	}
	return shas
}

func publishedCommit(record map[string]any) bool {
	return nestedString(record, "author", "login") == nativePublicationRobot && nestedString(record, "author", "type") == "Bot"
}

func commitTree(record map[string]any) string {
	return nestedString(record, "commit", "tree", "sha")
}

// verifyRobotChain accepts only a short robot-authored chain ending at an ancestor of base.
func verifyRobotChain(ctx context.Context, raw RawAPI, repository, base, head string) error {
	current := head
	for range 2 {
		record, err := jsonObject(ctx, raw, fmt.Sprintf("repos/%s/commits/%s", repository, current))
		if err != nil {
			return err
		}
		parents := commitParents(record)
		if !publishedCommit(record) || len(parents) != 1 {
			return errNotPublished
		}
		contains, err := compareContains(ctx, raw, repository, parents[0], base)
		if err != nil {
			return err
		}
		if contains {
			return nil
		}
		current = parents[0]
	}
	return errNotPublished
}

// verifyRequestHead accepts only the exact robot chain planned for this update.
func verifyRequestHead(ctx context.Context, raw RawAPI, repository string, request *UpdateRequest, head string) error {
	trees := []string{request.Tree}
	if request.Tree != request.Metadata {
		trees = append(trees, request.Metadata)
	}
	current := head
	for _, tree := range trees {
		record, err := jsonObject(ctx, raw, fmt.Sprintf("repos/%s/commits/%s", repository, current))
		if err != nil {
			return err
		}
		parents := commitParents(record)
		if !publishedCommit(record) || len(parents) != 1 || commitTree(record) != tree {
			return errNotPublished
		}
		current = parents[0]
	}
	if current != request.Base {
		return errNotPublished
	}
	return nil
}

// staleUpdate identifies the exact robot PR to rebuild when its head does not contain current main. Held, approved, or still-current PRs stay untouched.
func staleUpdate(ctx context.Context, open []githublib.PullRequest, number int, ecosystem, family, base, repository string, raw RawAPI) (*Replacement, error) {
	if number == 0 {
		return nil, nil
	}
	if raw == nil {
		return nil, errors.New("stale verification requires a reader")
	}
	prefix := updateBranchPrefix(ecosystem, family)
	for _, pr := range open {
		if pr.Number != number {
			continue
		}
		if pr.Author != policy.Robot || pr.BaseRef != "main" || pr.HeadRepo != pr.BaseRepo {
			return nil, nil
		}
		if !strings.HasPrefix(pr.HeadRef, prefix) {
			return nil, nil
		}
		for _, label := range pr.Labels {
			if label == policy.HoldLabel || label == "lgtm" {
				return nil, nil
			}
		}
		current, err := compareContains(ctx, raw, repository, base, pr.HeadSHA)
		if err != nil {
			return nil, err
		}
		if current {
			return nil, nil
		}
		if err := verifyRobotChain(ctx, raw, repository, base, pr.HeadSHA); err != nil {
			if errors.Is(err, errNotPublished) {
				return nil, nil
			}
			return nil, err
		}
		return &Replacement{Number: pr.Number, Head: pr.HeadSHA, Branch: pr.HeadRef}, nil
	}
	return nil, nil
}

// PrepareUpdate tries each available family in isolation and emits at most one proposal.
func PrepareUpdate(ctx context.Context, repo *repository.Repo, plan discovery.UpdatePlan, workDir string, open []githublib.PullRequest, slug string, raw RawAPI, diagnostics io.Writer) (*UpdateRequest, error) {
	base, err := repo.Head(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve update base: %w", err)
	}
	if base != plan.BaseSHA {
		return nil, errors.New("checkout revision does not match the update plan")
	}
	groups := map[string][]discovery.Update{}
	security := map[string][]discovery.Update{}
	var failures []error
	for _, row := range plan.Updates {
		switch row.Status {
		case model.VersionOutdated:
			family := updateFamily(plan.Ecosystem, row.Package)
			if len(row.Alerts) > 0 {
				security[family] = append(security[family], row)
				continue
			}
			groups[family] = append(groups[family], row)
		case model.VersionBlocked:
			if len(row.Alerts) > 0 {
				fmt.Fprintf(diagnostics, "%s: alerts %v blocked: %s\n", row.Package, row.Alerts, row.Reason)
			}
		case model.VersionError:
			failures = append(failures, fmt.Errorf("resolve %s: %s", row.Package, row.Reason))
		}
	}
	for family := range security {
		delete(groups, family)
	}
	families := append(slices.Sorted(maps.Keys(security)), slices.Sorted(maps.Keys(groups))...)
	maps.Copy(groups, security)
	if len(families) == 0 {
		return nil, errors.Join(failures...)
	}
	proposals, err := proposalFiles(ctx, slug, open, plan.Ecosystem, raw)
	if err != nil {
		return nil, fmt.Errorf("inspect open proposals: %w", err)
	}
	covered := coveredProposals(ctx, repo, base, plan.Ecosystem, proposals, raw)
	reserved := reservations(proposals, plan.Ecosystem, plan.Updates)
	for _, family := range families {
		updates := groups[family]
		match, busy := openUpdate(open, plan.Ecosystem, covered, updates)
		stale, err := staleUpdate(ctx, open, match, plan.Ecosystem, family, base, slug, raw)
		if err != nil {
			failure := fmt.Errorf("check stale %s proposal: %w", family, err)
			fmt.Fprintln(diagnostics, failure)
			failures = append(failures, failure)
			continue
		}
		familyProposals := proposals
		if stale != nil {
			match = 0
			familyProposals = slices.DeleteFunc(slices.Clone(proposals), func(proposal proposalEvidence) bool {
				return proposal.pull.Number == stale.Number
			})
		} else if match == 0 {
			match = reserved[family]
		}
		if match != 0 {
			for _, row := range updates {
				if len(row.Alerts) > 0 {
					reportCoverage(ctx, diagnostics, open, match, plan.Ecosystem, row, raw)
				}
			}
			fmt.Fprintf(diagnostics, "%s: existing family PR #%d; waiting for holds, CI and review\n", family, match)
			continue
		}
		if stale != nil {
			for _, row := range updates {
				if len(row.Alerts) > 0 {
					reportCoverage(ctx, diagnostics, open, stale.Number, plan.Ecosystem, row, raw)
				}
			}
		}
		if busy != 0 {
			fmt.Fprintf(diagnostics, "%s: routine %s slot occupied by PR #%d\n", family, plan.Ecosystem, busy)
			continue
		}
		request, err := prepareFamily(ctx, repo, base, workDir, plan.Ecosystem, updates, familyProposals)
		if err == nil {
			if stale != nil {
				request.Replace = stale
				fmt.Fprintf(diagnostics, "%s: rebuilding stale PR #%d on current main\n", family, stale.Number)
			}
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
func prepareFamily(ctx context.Context, repo *repository.Repo, base, workDir, ecosystem string, updates []discovery.Update, proposals []proposalEvidence) (_ *UpdateRequest, err error) {
	attempt, err := os.MkdirTemp(workDir, "go-update-*")
	if err != nil {
		return nil, fmt.Errorf("create update directory: %w", err)
	}
	root := filepath.Join(attempt, "candidate")
	if err := repo.AddWorktree(ctx, root, base); err != nil {
		return nil, fmt.Errorf("check out update base: %w", err)
	}
	defer func() { err = errors.Join(err, repo.RemoveWorktree(context.WithoutCancel(ctx), root)) }()
	v, err := newNativeCandidate(root, filepath.Join(attempt, "logs"), nil)
	if err != nil {
		return nil, fmt.Errorf("initialize candidate: %w", err)
	}
	env := []string{"GH_TOKEN=", "GITHUB_TOKEN=", "CI_TOKEN=", "GOTOOLCHAIN=local"}
	switch ecosystem {
	case "go":
		err = v.applyGo(ctx, repo, base, updates, env)
	case "npm":
		err = v.applyNPM(ctx, updates, env)
	case "docker":
		err = v.applyDocker(ctx, updates)
	default:
		return nil, fmt.Errorf("unsupported ecosystem %q", ecosystem)
	}
	if err != nil {
		return nil, fmt.Errorf("apply %s update: %w", ecosystem, err)
	}
	if err := v.stage(ctx, base, ""); err != nil {
		v.results["status"] = "failed"
		return nil, fmt.Errorf("stage update: %w", err)
	}
	if ecosystem == "go" {
		if err := v.updateHelmFixtures(ctx, base, env); err != nil {
			return nil, fmt.Errorf("regenerate Helm fixtures: %w", err)
		}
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
		return nil, fmt.Errorf("record metadata: %w", err)
	}
	request := &UpdateRequest{Envelope: schema.Envelope{SchemaVersion: schema.Version, Kind: "UpdateRequest"}, Ecosystem: ecosystem, Base: base, Metadata: metadata, Tree: tree, Updates: updates}
	paths, err := request.Validate(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("validate generated update: %w", err)
	}
	number, err := request.resolvedOverlap(ctx, repo, paths, proposals)
	if err != nil {
		return nil, fmt.Errorf("inspect resolved dependencies: %w", err)
	}
	if number != 0 {
		return nil, fmt.Errorf("resolved dependency blocked by open PR #%d", number)
	}
	v.results["status"], v.results["candidate_tree"] = "passed", tree
	return request, v.save()
}

// Apply direct module pins and regenerate companion requirements and vendoring.
func (v *nativeCandidate) applyGo(ctx context.Context, repo *repository.Repo, base string, updates []discovery.Update, env []string) error {
	byDir := map[string][]string{}
	for _, row := range updates {
		if err := module.Check(row.Package, row.Target); err != nil || semver.Prerelease(row.Target) != "" {
			return fmt.Errorf("invalid stable Go target %s@%s", row.Package, row.Target)
		}
		for _, pin := range row.Consumers {
			if (pin.Indirect && len(row.Alerts) == 0) || semver.Compare(pin.Current, row.Target) >= 0 {
				continue
			}
			if !policy.SafeRepositoryPath(pin.Manifest) || path.Base(pin.Manifest) != "go.mod" || nativeVendorPath(pin.Manifest) {
				return fmt.Errorf("invalid Go consumer %q", pin.Manifest)
			}
			if err := checkGoPin(ctx, repo, base, pin.Manifest, row.Package, pin.Current, pin.Indirect, false); err != nil {
				return fmt.Errorf("go plan does not match base: %w", err)
			}
			dir := path.Dir(pin.Manifest)
			byDir[dir] = append(byDir[dir], row.Package+"@"+row.Target)
		}
	}
	if len(byDir) == 0 {
		return errors.New("no eligible requirements to upgrade")
	}
	for _, dir := range slices.Sorted(maps.Keys(byDir)) {
		command := nativeCandidateCommand{name: "go-get", directory: dir, argv: append([]string{"go", "get"}, byDir[dir]...), environment: append(env, "GOWORK=off")}
		if _, err := v.run(ctx, command, ""); err != nil {
			return fmt.Errorf("update %s: %w", dir, err)
		}
	}
	for _, target := range []string{"vendor", "verify-vendor"} {
		command := nativeCandidateCommand{name: target, directory: ".", argv: []string{"make", target}, environment: append(env, "GOWORK="+filepath.Join(v.root, "go.work"))}
		if _, err := v.run(ctx, command, ""); err != nil {
			return fmt.Errorf("regenerate Go workspace: %w", err)
		}
	}

	return nil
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
func (r UpdateRequest) CheckInputs() error {
	if len(r.Updates) == 0 || !repository.IsCommit(r.Base) || !repository.IsCommit(r.Metadata) || !repository.IsCommit(r.Tree) {
		return errors.New("missing update or invalid Git object ID")
	}
	family := updateFamily(r.Ecosystem, r.Updates[0].Package)
	if r.Replace != nil {
		replacement := r.Replace
		if replacement.Number <= 0 || !repository.IsCommit(replacement.Head) {
			return errors.New("invalid stale proposal replacement")
		}
		if !strings.HasPrefix(replacement.Branch, updateBranchPrefix(r.Ecosystem, family)) {
			return errors.New("stale proposal replacement does not match this update")
		}
	}
	for _, row := range r.Updates {
		if row.Status != model.VersionOutdated || updateFamily(r.Ecosystem, row.Package) != family || len(row.Consumers) == 0 {
			return fmt.Errorf("invalid update for %q", row.Package)
		}
		switch r.Ecosystem {
		case "go":
			if module.Check(row.Package, row.Target) != nil || semver.Prerelease(row.Target) != "" {
				return fmt.Errorf("invalid Go update for %s", row.Package)
			}
		case "npm":
			if !nativeNPMVersionPattern.MatchString(row.Target) || strings.TrimLeft(row.Target, "^~") != row.Target {
				return fmt.Errorf("invalid npm target %q", row.Target)
			}
		case "docker":
			if !nativeDockerRef.MatchString(row.Package + "@" + row.Target) {
				return fmt.Errorf("invalid Docker target %q", row.Target)
			}
		default:
			return fmt.Errorf("unsupported ecosystem %q", r.Ecosystem)
		}
	}
	return nil
}

// Check the exact requirement in a committed manifest, never the working copy.
func checkGoPin(ctx context.Context, repo *repository.Repo, revision, manifest, name, version string, indirect, minimum bool) error {
	data, err := repo.NativeGit(ctx, nil, "", "show", revision+":"+manifest)
	if err != nil {
		return fmt.Errorf("read %s: %w", manifest, err)
	}
	file, err := modfile.Parse(manifest, data, nil)
	if err != nil {
		return fmt.Errorf("parse %s: %w", manifest, err)
	}
	for _, req := range file.Require {
		if req.Indirect == indirect && req.Mod.Path == name && (req.Mod.Version == version || minimum && patchedVersion(req.Mod.Version, version)) {
			return nil
		}
	}
	if indirect {
		return fmt.Errorf("%s does not indirectly require %s@%s", manifest, name, version)
	}
	return fmt.Errorf("%s does not directly require %s@%s", manifest, name, version)
}

// Validate checks the commit split and the requested ecosystem pins.
func (r UpdateRequest) Validate(ctx context.Context, repo *repository.Repo) ([]string, error) {
	if err := r.CheckInputs(); err != nil {
		return nil, err
	}
	metadata, err := repo.ChangedPathsBetween(ctx, r.Base, r.Metadata)
	if err != nil {
		return nil, fmt.Errorf("read metadata paths: %w", err)
	}
	vendor, err := repo.ChangedPathsBetween(ctx, r.Metadata, r.Tree)
	if err != nil {
		return nil, fmt.Errorf("read vendor paths: %w", err)
	}
	if len(metadata) == 0 {
		return nil, errors.New("empty publication")
	}
	for _, file := range vendor {
		if !nativeVendorPath(file) {
			return nil, fmt.Errorf("non-vendor file in vendor commit: %s", file)
		}
	}
	switch r.Ecosystem {
	case "go":
		err = r.validateGo(ctx, repo, metadata)
	case "npm":
		err = validateNPMUpdate(ctx, repo, r, metadata)
	case "docker":
		err = validateDockerUpdate(ctx, repo, r, metadata)
	}
	if err != nil {
		return nil, fmt.Errorf("validate %s update: %w", r.Ecosystem, err)
	}
	// Scope checks above cover both sides of a rename. GitHub reports only the new filename.
	paths, err := repo.NativeGit(ctx, nil, "", "diff", "--name-only", "--find-renames", "-z", r.Base, r.Tree, "--")
	if err != nil {
		return nil, fmt.Errorf("list proposal files: %w", err)
	}
	names := nativeCandidateNames(string(paths))
	if len(names) >= githublib.MaxPublicationFiles {
		return nil, fmt.Errorf("publication must contain fewer than %d files", githublib.MaxPublicationFiles)
	}
	return names, nil
}

// Verify the Go manifest scope and each resolved direct pin.
func (r UpdateRequest) validateGo(ctx context.Context, repo *repository.Repo, metadata []string) error {
	rendered := slices.Contains(metadata, "tooling/helmtest/go.mod")
	for _, file := range metadata {
		if nativeVendorPath(file) {
			return fmt.Errorf("vendoring in metadata commit: %s", file)
		}
		if rendered && strings.HasPrefix(path.Base(file), "zz_fixture_TestHelmTemplate_") && strings.HasSuffix(file, ".yaml") {
			continue
		}
		if err := nativeValidateReplacementPaths([]string{file}, nativeInventoryGroup{Ecosystem: "go"}); err != nil {
			return fmt.Errorf("validate Go metadata: %w", err)
		}
	}
	for _, row := range r.Updates {
		changed := false
		for _, pin := range row.Consumers {
			if (pin.Indirect && len(row.Alerts) == 0) || semver.Compare(pin.Current, row.Target) >= 0 {
				continue
			}
			if !slices.Contains(metadata, pin.Manifest) {
				return fmt.Errorf("unchanged Go manifest: %s", pin.Manifest)
			}
			if err := checkGoPin(ctx, repo, r.Tree, pin.Manifest, row.Package, row.Target, pin.Indirect, len(row.Alerts) != 0); err != nil {
				return fmt.Errorf("verify Go update: %w", err)
			}
			changed = true
		}
		if !changed {
			return fmt.Errorf("no eligible upgrade for %s", row.Package)
		}
	}
	return nil
}
