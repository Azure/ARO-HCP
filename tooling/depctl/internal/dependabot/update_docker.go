// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

// ApplyDocker renders every committed manifest before writing the candidate.
func (v *nativeCandidate) applyDocker(ctx context.Context, updates []discovery.Update) error {
	files, err := dockerUpdateFiles(ctx, v.repo, "HEAD", updates)
	if err != nil {
		return fmt.Errorf("prepare Docker updates: %w", err)
	}
	root, err := os.OpenRoot(v.root)
	if err != nil {
		return fmt.Errorf("open candidate: %w", err)
	}
	defer root.Close()
	for name, text := range files {
		if err := root.WriteFile(name, []byte(text), 0644); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}

// DockerUpdateFiles groups exact references so repeated FROM instructions change together.
func dockerUpdateFiles(ctx context.Context, repo *repository.Repo, base string, updates []discovery.Update) (map[string]string, error) {
	byFile := make(map[string]map[string]string)
	for _, update := range updates {
		if len(update.Consumers) == 0 || !nativeDockerRef.MatchString(update.Package+"@"+update.Target) {
			return nil, fmt.Errorf("invalid Docker update for %q", update.Package)
		}
		for _, pin := range update.Consumers {
			name := pin.Manifest
			if !fs.ValidPath(name) || strings.Contains("/"+name, "/vendor/") || nativeEcosystem(name) != "docker" {
				return nil, fmt.Errorf("invalid Docker manifest %q", name)
			}
			ref := update.Package + "@" + pin.Current
			if !nativeDockerRef.MatchString(ref) || pin.Current == update.Target || pin.Indirect {
				return nil, fmt.Errorf("invalid Docker pin %q", ref)
			}
			if byFile[name] == nil {
				byFile[name] = make(map[string]string)
			}
			if target, ok := byFile[name][ref]; ok && target != update.Target {
				return nil, fmt.Errorf("conflicting targets for %s in %s", ref, name)
			}
			byFile[name][ref] = update.Target
		}
	}
	files := make(map[string]string, len(byFile))
	for name, targets := range byFile {
		before, err := dockerFileAt(ctx, repo, base, name)
		if err != nil {
			return nil, err
		}
		_, files[name], err = nativeParseDocker(name, before, nativeDockerSiblingScope, targets)
		if err != nil {
			return nil, fmt.Errorf("render %s: %w", name, err)
		}
	}
	return files, nil
}

// DockerFileAt accepts only regular blobs, never symlink targets or untracked files.
func dockerFileAt(ctx context.Context, repo *repository.Repo, revision, name string) (string, error) {
	entry, err := repo.NativeGit(ctx, nil, "", "ls-tree", revision, "--", ":(literal)"+name)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", name, err)
	}
	if !strings.HasPrefix(string(entry), "100644 blob ") && !strings.HasPrefix(string(entry), "100755 blob ") {
		return "", fmt.Errorf("expected committed Dockerfile at %s", name)
	}
	data, err := repo.NativeGit(ctx, nil, "", "show", revision+":"+name)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", name, err)
	}
	return string(data), nil
}

// ValidateDockerUpdate reconstructs the expected files from the base, including unchanged bytes.
func validateDockerUpdate(ctx context.Context, repo *repository.Repo, r UpdateRequest, metadata []string) error {
	files, err := dockerUpdateFiles(ctx, repo, r.Base, r.Updates)
	if err != nil {
		return fmt.Errorf("reconstruct Docker updates: %w", err)
	}
	if r.Tree != r.Metadata || len(files) != len(metadata) {
		return fmt.Errorf("unexpected Docker update paths")
	}
	summary, err := repo.NativeGit(ctx, nil, "", "diff", "--summary", r.Base, r.Tree, "--")
	if err != nil {
		return fmt.Errorf("inspect Dockerfile modes: %w", err)
	}
	if len(summary) != 0 {
		return fmt.Errorf("Docker updates must preserve file paths and modes")
	}
	for _, name := range metadata {
		want, ok := files[name]
		if !ok {
			return fmt.Errorf("unexpected Docker update path %s", name)
		}
		got, err := dockerFileAt(ctx, repo, r.Tree, name)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("unexpected Dockerfile changes in %s", name)
		}
	}
	return nil
}
