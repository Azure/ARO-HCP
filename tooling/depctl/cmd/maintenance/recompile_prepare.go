// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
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
)

const compilerCache = ".github/aw/actions-lock.json"

var recompileVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// recompilePreparation runs in the workflow checkout using the binary built from main.
type recompilePreparation struct {
	binary, ciToken string
	log             io.Writer
}

// Prepares and verifies a commit for publication, or reports a no-op.
func (p recompilePreparation) run(ctx context.Context, params orchestration.RecompileParams, target orchestration.RecompileTarget, version string) (string, bool, error) {
	if target.Existing {
		if err := checkRecompilePaths(ctx, "--cached"); err != nil {
			return "", false, fmt.Errorf("check staged files before reusing proposal: %w", err)
		}
	}
	var err error
	if version == "" {
		version, err = installedCompiler(ctx)
		if err != nil {
			return "", false, err
		}
	}
	base := "origin/" + params.Base
	ref := base
	if target.Existing {
		remote := "refs/remotes/origin/" + target.Branch
		if err := p.step(ctx, nil, "git", "fetch", "origin", "refs/heads/"+target.Branch+":"+remote); err != nil {
			return "", false, err
		}
		ref = remote
		head, err := runPreparationCommand(ctx, nil, "git", "rev-parse", ref)
		if err != nil {
			return "", false, err
		}
		if strings.TrimSpace(string(head)) != target.Head {
			return "", false, errors.New("upgrade branch no longer matches the expected head")
		}
		if err := checkRecompilePaths(ctx, base+"..."+ref); err != nil {
			return "", false, err
		}
	}
	versions, err := orchestration.CompilerVersions(ctx, ref, orchestration.RunGit)
	if err != nil {
		return "", false, fmt.Errorf("read compiled workflow versions: %w", err)
	}
	var artifact, cache string
	if len(versions) == 1 && versions[0] == version {
		head, err := runPreparationCommand(ctx, nil, "git", "rev-parse", ref)
		if err != nil {
			return "", false, err
		}
		state, err := os.MkdirTemp("", "gh-aw-prepare-")
		if err != nil {
			return "", false, fmt.Errorf("create compiler preparation scratch directory: %w", err)
		}
		defer os.RemoveAll(state)
		cache = filepath.Join(state, "actions-lock.json")
		result, err := runPreparationCommand(ctx, p.readTokenEnv(), p.binary, "actions", "compiler-artifact", "--ref", strings.TrimSpace(string(head)), "--output", cache)
		if err != nil {
			return "", false, err
		}
		artifact = strings.TrimSpace(string(result))
		if artifact == "" {
			fmt.Fprintf(p.log, "Compiler %s and download-artifact are current; no regeneration or PR mutation.\n", version)
			return "", false, nil
		}
	}
	if err := p.checkout(ctx, params.Repository, base, ref, target, artifact != ""); err != nil {
		return "", false, err
	}
	if err := p.compile(ctx, ref, cache); err != nil {
		return "", false, err
	}
	ready, err := p.verifyCandidate(ctx, base, cache, artifact, target)
	return artifact, ready, err
}

// Checks the owned proposal before checkout and keeps its ancestry through a compiler merge conflict.
func (p recompilePreparation) checkout(ctx context.Context, repo, base, ref string, target orchestration.RecompileTarget, artifactOnly bool) error {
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
	if artifactOnly {
		return errors.New("cannot refresh the artifact pin on a conflicting compiler proposal")
	}
	if err := p.step(ctx, nil, "git", "merge", "--no-commit", "--no-ff", "-s", "ours", base); err != nil {
		return err
	}
	return p.step(ctx, nil, "git", "restore", "--source="+base, "--staged", "--worktree", "--", ".")
}

// Runs the pinned compiler for either a compiler release or an artifact-only refresh.
func (p recompilePreparation) compile(ctx context.Context, ref, cache string) error {
	if cache == "" {
		if err := p.step(ctx, nil, "gh", "aw", "upgrade", "--yes"); err != nil {
			return err
		}
		if err := p.repairAgent(ctx); err != nil {
			return err
		}
		return p.step(ctx, nil, "gh", "aw", "compile", "--strict")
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
func (p recompilePreparation) verifyCandidate(ctx context.Context, base, cache, artifact string, target orchestration.RecompileTarget) (bool, error) {
	if err := p.step(ctx, nil, "make", "yamlfmt"); err != nil {
		return false, err
	}
	if err := p.step(ctx, nil, "git", "add", "-A"); err != nil {
		return false, err
	}
	if err := checkRecompilePaths(ctx, base+"...HEAD"); err != nil {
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
		if artifact != "" && path != compilerCache && (!strings.HasPrefix(path, ".github/workflows/") || !strings.HasSuffix(path, ".lock.yml")) {
			return false, fmt.Errorf("artifact refresh changed an unrelated file: %s", path)
		}
	}
	if artifact != "" {
		if err := p.step(ctx, nil, p.binary, "actions", "compiler-artifact", "--verify-sha", artifact, "--expected-cache", cache); err != nil {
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
func (p recompilePreparation) step(ctx context.Context, env []string, name string, args ...string) error {
	command := exec.CommandContext(ctx, name, args...)
	command.Env, command.Stdout, command.Stderr = env, p.log, p.log
	if err := command.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

// Reads command output separately from stderr so the caller can parse it.
func runPreparationCommand(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.Env = env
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
