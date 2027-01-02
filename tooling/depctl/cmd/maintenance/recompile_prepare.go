// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/orchestration"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/semver"
)

const compilerCache = ".github/aw/actions-lock.json"
const compilerSettings = ".github/workflows/aw.json"

// Match the bootstrap's immutable action rather than resolving a second release.
var tokenStep = regexp.MustCompile(`(?m)^\s*uses: (actions/create-github-app-token@[a-f0-9]{40})(?:\s+#.*)?$`)
var mappedToken = regexp.MustCompile(`("actions/create-github-app-token@[^"\n]+"\s*:\s*")actions/create-github-app-token@[a-f0-9]{40}"`)

// Return only changed settings. Exact version mappings stop applying when the compiler moves on.
func tokenSettings(ctx context.Context, ref string) ([]byte, error) {
	settings, err := runPreparationCommand(ctx, nil, "git", "show", ref+":"+compilerSettings)
	if err != nil {
		return nil, fmt.Errorf("read compiler settings: %w", err)
	}
	if !mappedToken.Match(settings) {
		return nil, nil
	}
	source, err := runPreparationCommand(ctx, nil, "git", "show", ref+":.github/workflows/gh-aw-recompile.md")
	if err != nil {
		return nil, fmt.Errorf("read compiler bootstrap: %w", err)
	}
	pin := tokenStep.FindSubmatch(source)
	if pin == nil {
		return nil, errors.New("missing pinned token step in compiler bootstrap")
	}
	updated := mappedToken.ReplaceAll(settings, []byte(`${1}`+string(pin[1])+`"`))
	if bytes.Equal(settings, updated) {
		return nil, nil
	}
	return updated, nil
}

var recompileVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// recompilePreparation runs in the workflow checkout using the binary built from main.
type recompilePreparation struct {
	binary, ciToken string
	log             io.Writer
}

type recompileCandidate struct {
	base, ref, version, cache, artifact string
	copilot                             []byte
	commentOnly                         bool
	tokenSettings                       []byte
}

type recompileResult struct {
	artifact    string
	ready       bool
	regenerated bool
}

// Prepares and verifies a commit for publication, or reports a no-op.
func (p recompilePreparation) run(ctx context.Context, repo, base string, target orchestration.RecompileTarget, version string) (recompileResult, error) {
	if target.Existing {
		if err := checkRecompilePaths(ctx, "--cached"); err != nil {
			return recompileResult{}, fmt.Errorf("check staged files before reusing proposal: %w", err)
		}
	}
	baseSHA, err := runPreparationCommand(ctx, nil, "git", "rev-parse", base)
	if err != nil {
		return recompileResult{}, err
	}
	base = strings.TrimSpace(string(baseSHA))
	if version == "" {
		version, err = installedCompiler(ctx)
		if err != nil {
			return recompileResult{}, err
		}
	}
	ref := base
	if target.Existing {
		remote := "refs/remotes/origin/" + target.Branch
		if err := p.step(ctx, nil, "git", "fetch", "origin", "refs/heads/"+target.Branch+":"+remote); err != nil {
			return recompileResult{}, err
		}
		head, err := runPreparationCommand(ctx, nil, "git", "rev-parse", remote)
		if err != nil {
			return recompileResult{}, err
		}
		if strings.TrimSpace(string(head)) != target.Head {
			return recompileResult{}, errors.New("upgrade branch no longer matches the expected head")
		}
		ref = target.Head
		if err := checkRecompilePaths(ctx, base+"..."+ref); err != nil {
			return recompileResult{}, err
		}
	}
	current, repairComment, err := checkRecompileBaseline(ctx, base, ref, version)
	if err != nil {
		return recompileResult{}, err
	}
	candidate := recompileCandidate{base: base, ref: ref, version: version}
	inputs := ref
	if target.Existing && current.version == version {
		merged, err := runPreparationCommand(ctx, nil, "git", "merge-tree", "--write-tree", ref, base)
		if err != nil {
			return recompileResult{}, fmt.Errorf("preview compiler proposal merge: %w", err)
		}
		inputs = strings.TrimSpace(string(merged))
	}
	var settings []byte
	if current.version == version {
		settings, err = tokenSettings(ctx, inputs)
		if err != nil {
			return recompileResult{}, fmt.Errorf("resolve compiler token mapping: %w", err)
		}
		state, err := os.MkdirTemp("", "gh-aw-prepare-")
		if err != nil {
			return recompileResult{}, fmt.Errorf("create compiler preparation scratch directory: %w", err)
		}
		defer os.RemoveAll(state)
		candidate.cache = filepath.Join(state, "actions-lock.json")
		result, err := runPreparationCommand(ctx, p.readTokenEnv(), p.binary, "actions", "compiler-artifact", "--ref", ref, "--output", candidate.cache)
		if err != nil {
			return recompileResult{}, err
		}
		candidate.artifact = strings.TrimSpace(string(result))
		if candidate.artifact == "" && settings == nil && !repairComment {
			fmt.Fprintf(p.log, "Compiler %s and action pins are current; no regeneration or PR mutation. Copilot uses %s@%s with version %s.\n", version, copilotSetupAction, current.sha, version)
			return recompileResult{}, nil
		}
		candidate.commentOnly = candidate.artifact == "" && settings == nil
		candidate.tokenSettings = settings
		if candidate.artifact == "" && settings != nil {
			candidate.cache = ""
		}
	}
	regenerate := current.version != version
	if err := p.checkout(ctx, repo, base, ref, target, regenerate); err != nil {
		return recompileResult{}, err
	}
	if regenerate {
		// A conflicting upgrade restores main in the index, not HEAD.
		tree, err := runPreparationCommand(ctx, nil, "git", "write-tree")
		if err != nil {
			return recompileResult{}, fmt.Errorf("read upgrade inputs: %w", err)
		}
		inputs = strings.TrimSpace(string(tree))
		settings, err = tokenSettings(ctx, inputs)
		if err != nil {
			return recompileResult{}, fmt.Errorf("resolve upgrade token mapping: %w", err)
		}
	}
	if candidate.artifact == "" && candidate.tokenSettings == nil {
		candidate.copilot, err = runPreparationCommand(ctx, nil, "git", "show", ":"+copilotSetupWorkflow)
		if err != nil {
			return recompileResult{}, fmt.Errorf("read Copilot setup before compilation: %w", err)
		}
	}
	if settings != nil {
		if err := p.step(ctx, nil, "git", "diff", "--quiet", inputs, "--", compilerSettings); err != nil {
			return recompileResult{}, fmt.Errorf("compiler settings changed during merge: %w", err)
		}
		if err := os.WriteFile(compilerSettings, settings, 0o644); err != nil {
			return recompileResult{}, fmt.Errorf("write compiler settings: %w", err)
		}
	}
	if !candidate.commentOnly {
		if err := p.compile(ctx, ref, candidate.cache, regenerate); err != nil {
			return recompileResult{}, err
		}
	}
	ready, err := p.verifyCandidate(ctx, candidate, target)
	return recompileResult{artifact: candidate.artifact, ready: ready, regenerated: regenerate}, err
}

// Checks both revisions' executable pins and reports comment drift in the selected revision.
func checkRecompileBaseline(ctx context.Context, base, ref, version string) (compilerPin, bool, error) {
	revisions := []string{base}
	if ref != base {
		revisions = append(revisions, ref)
	}
	var current compilerPin
	var repairComment bool
	for _, revision := range revisions {
		pin, err := readCompilerPin(ctx, revision)
		if err != nil {
			return compilerPin{}, false, err
		}
		repairComment, err = verifyCopilotSetup(ctx, revision, pin)
		if err != nil {
			return compilerPin{}, false, err
		}
		order, err := semver.CompareStrings(version, pin.version)
		if err != nil {
			return compilerPin{}, false, fmt.Errorf("compare compiler version at %s: %w", revision, err)
		}
		if order < 0 {
			return compilerPin{}, false, fmt.Errorf("refusing to downgrade compiler at %s from %s to %s", revision, pin.version, version)
		}
		current = pin
	}
	return current, repairComment, nil
}

// Checks the owned proposal before checkout and keeps its ancestry through a compiler merge conflict.
func (p recompilePreparation) checkout(ctx context.Context, repo, base, ref string, target orchestration.RecompileTarget, regenerate bool) error {
	if target.Existing {
		if err := p.step(ctx, nil, p.binary, "maintenance", "verify-upgrade", "--repository", repo, "--number", strconv.Itoa(target.Number), "--head", target.Head, "--kind", "upgrade"); err != nil {
			return err
		}
	}
	if err := p.step(ctx, nil, "git", "switch", "-c", target.Branch, ref); err != nil {
		return err
	}
	if !target.Existing {
		return nil
	}
	mergeErr := p.step(ctx, nil, "git", "merge", "--no-edit", base)
	if mergeErr == nil {
		return nil
	}
	if err := p.step(ctx, nil, "git", "merge", "--abort"); err != nil {
		return errors.Join(mergeErr, err)
	}
	if !regenerate {
		return errors.New("cannot update a conflicting proposal without recompiling")
	}
	if err := p.step(ctx, nil, "git", "merge", "--no-commit", "--no-ff", "-s", "ours", base); err != nil {
		return err
	}
	return p.step(ctx, nil, "git", "restore", "--source="+base, "--staged", "--worktree", "--", ".")
}

// Runs the pinned compiler for either a compiler release or an artifact-only refresh.
func (p recompilePreparation) compile(ctx context.Context, ref, cache string, upgrade bool) error {
	if upgrade {
		if err := p.step(ctx, nil, "gh", "aw", "upgrade", "--yes"); err != nil {
			return err
		}
		if err := p.repairAgent(ctx); err != nil {
			return err
		}
		return p.step(ctx, nil, "gh", "aw", "compile", "--strict")
	}
	if cache == "" {
		return p.step(ctx, p.readTokenEnv(), "gh", "aw", "compile", "--strict")
	}
	if _, err := runPreparationCommand(ctx, nil, "git", "diff", "--quiet", ref, "--", compilerCache); err != nil {
		return fmt.Errorf("compiler cache changed on the base; refusing to overwrite it: %w", err)
	}
	data, err := os.ReadFile(cache)
	if err != nil {
		return fmt.Errorf("read prepared compiler cache: %w", err)
	}
	if err := os.WriteFile(compilerCache, data, 0o644); err != nil {
		return fmt.Errorf("write compiler cache: %w", err)
	}
	return p.step(ctx, p.readTokenEnv(), "gh", "aw", "compile", "--strict")
}

// Stages and checks the exact proposal content before handing it to publication.
func (p recompilePreparation) verifyCandidate(ctx context.Context, candidate recompileCandidate, target orchestration.RecompileTarget) (bool, error) {
	// Preserve the compiler's exact output before the repository formatter runs.
	if candidate.tokenSettings != nil {
		if err := p.step(ctx, nil, "git", "add", "--", ".github/workflows/*.lock.yml"); err != nil {
			return false, fmt.Errorf("stage compiled workflows: %w", err)
		}
	}
	if err := p.step(ctx, nil, "make", "yamlfmt"); err != nil {
		return false, err
	}
	if candidate.tokenSettings != nil {
		if err := p.step(ctx, nil, "git", "diff", "--quiet", "--", ".github/workflows/*.lock.yml"); err != nil {
			return false, fmt.Errorf("formatter changed compiler output: %w", err)
		}
	}
	if err := p.step(ctx, nil, "git", "add", "-A"); err != nil {
		return false, err
	}
	if err := checkRecompilePaths(ctx, candidate.base+"...HEAD"); err != nil {
		return false, err
	}
	staged, err := runPreparationCommand(ctx, nil, "git", "write-tree")
	if err != nil {
		return false, err
	}
	tree := strings.TrimSpace(string(staged))
	pin, err := readCompilerPin(ctx, tree)
	if err != nil {
		return false, err
	}
	if pin.version != candidate.version {
		return false, fmt.Errorf("candidate compiler is %s, expected %s", pin.version, candidate.version)
	}
	if candidate.artifact != "" {
		if _, err := runPreparationCommand(ctx, nil, "git", "diff", "--quiet", candidate.ref, tree, "--", copilotSetupWorkflow); err != nil {
			return false, fmt.Errorf("artifact refresh changed %s relative to the selected revision: %w", copilotSetupWorkflow, err)
		}
	}
	if candidate.tokenSettings != nil {
		actual, err := runPreparationCommand(ctx, nil, "git", "show", ":"+compilerSettings)
		if err != nil {
			return false, fmt.Errorf("read staged compiler settings: %w", err)
		}
		if !bytes.Equal(actual, candidate.tokenSettings) {
			return false, errors.New("staged token mapping differs from prepared settings")
		}
	}
	if candidate.artifact == "" && candidate.tokenSettings == nil {
		copilot, err := rewriteCopilotSetup(candidate.copilot, pin)
		if err != nil {
			return false, fmt.Errorf("update %s to %s: %w", copilotSetupWorkflow, pin.version, err)
		}
		info, err := os.Lstat(copilotSetupWorkflow)
		if err != nil {
			return false, fmt.Errorf("inspect Copilot setup before writing: %w", err)
		}
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("%s must be a regular file", copilotSetupWorkflow)
		}
		if err := os.WriteFile(copilotSetupWorkflow, copilot, info.Mode().Perm()); err != nil {
			return false, fmt.Errorf("write Copilot setup: %w", err)
		}
		if err := p.step(ctx, nil, "git", "add", "--", copilotSetupWorkflow); err != nil {
			return false, err
		}
	}
	if _, err := verifyCopilotSetup(ctx, "", pin); err != nil {
		return false, err
	}
	paths, err := recompileChangedPaths(ctx, "--no-renames", "--cached")
	if err != nil {
		return false, err
	}
	for _, path := range paths {
		if !strings.HasPrefix(path, ".github/") {
			return false, errors.New("upgrade changed files outside .github; refusing to publish")
		}
		if candidate.commentOnly && path != copilotSetupWorkflow {
			return false, fmt.Errorf("comment repair changed an unrelated file: %s", path)
		}
		if candidate.artifact != "" || candidate.tokenSettings != nil {
			switch {
			case candidate.artifact != "" && path == compilerCache:
			case candidate.tokenSettings != nil && path == compilerSettings:
			case strings.HasPrefix(path, ".github/workflows/") && strings.HasSuffix(path, ".lock.yml"):
			default:
				return false, fmt.Errorf("action refresh changed an unrelated file: %s", path)
			}
		}
	}
	if candidate.artifact != "" {
		if err := p.step(ctx, nil, p.binary, "actions", "compiler-artifact", "--verify-sha", candidate.artifact, "--expected-cache", candidate.cache); err != nil {
			return false, err
		}
	}
	if len(paths) == 0 {
		head, err := runPreparationCommand(ctx, nil, "git", "rev-parse", "HEAD")
		if err != nil {
			return false, err
		}
		if !target.Existing || strings.TrimSpace(string(head)) == target.Head {
			fmt.Fprintln(p.log, "No upgrade changes.")
			return false, nil
		}
	}
	if len(paths) != 0 {
		if err := p.step(ctx, nil, "git", "commit", "-m", orchestration.RecompileTitle); err != nil {
			return false, err
		}
	}
	if err := p.step(ctx, nil, "make", "verify-yamlfmt"); err != nil {
		return false, err
	}
	if err := p.step(ctx, nil, "make", "-C", "config", "detect-change"); err != nil {
		return false, err
	}
	status, err := runPreparationCommand(ctx, nil, "git", "status", "--porcelain")
	if err != nil {
		return false, err
	}
	if len(status) != 0 {
		return false, errors.New("verification left uncommitted changes; refusing to publish")
	}
	return true, nil
}

// Rejects a commit range or staged changes that touch files outside .github.
func checkRecompilePaths(ctx context.Context, revision string) error {
	paths, err := recompileChangedPaths(ctx, "--no-renames", revision)
	if err != nil {
		return err
	}
	for _, path := range paths {
		if !strings.HasPrefix(path, ".github/") {
			return errors.New("upgrade changed files outside .github; refusing to publish")
		}
	}
	return nil
}

// Reads NUL-separated paths from a commit range or the index.
func recompileChangedPaths(ctx context.Context, renames, revision string) ([]string, error) {
	out, err := runPreparationCommand(ctx, nil, "git", "diff", "--name-only", renames, "-z", revision, "--")
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
}

// Provides only the CI read credential to artifact lookup and compilation.
func (p recompilePreparation) readTokenEnv() []string {
	return append(os.Environ(), "GH_TOKEN="+p.ciToken, "GITHUB_TOKEN="+p.ciToken)
}

// Sends command output to the workflow log, not the publication result stream.
// Environment never carries an inherited Git identity, so candidate commits
// keep the identity configured in the checkout even under a CI job that
// exports its own bot author variables.
func (p recompilePreparation) step(ctx context.Context, env []string, name string, args ...string) error {
	command := exec.CommandContext(ctx, name, args...)
	command.Env, command.Stdout, command.Stderr = repository.WithoutGitIdentity(env), p.log, p.log
	if err := command.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

// Reads command output separately from stderr so the caller can parse it.
func runPreparationCommand(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.Env = repository.WithoutGitIdentity(env)
	out, err := command.Output()
	if err != nil {
		var failed *exec.ExitError
		if errors.As(err, &failed) && len(failed.Stderr) != 0 {
			return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(failed.Stderr)))
		}
		return nil, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return out, nil
}
