// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/gitops"
)

// ErrPublicationBaseMoved means the default branch no longer matches the candidate base.
var ErrPublicationBaseMoved = errors.New("main moved; rebuild and validate against the new base")

// PublicationGit uses only a private repository and a caller-validated remote.
type PublicationGit struct {
	Repo   *Repo
	Remote string
}

// Run preserves NativeGit's config, hook, filter and environment safeguards; only the fixed compiled helper sees inherited GH_TOKEN.
func (g PublicationGit) Run(ctx context.Context, input []byte, args ...string) (string, error) {
	fixed := []string{"-c", "credential.https://github.com.helper=!gh auth git-credential", "-c", "protocol.ext.allow=never", "-c", "protocol.file.allow=never", "-c", "fetch.fsckObjects=true", "-c", "transfer.fsckObjects=true"}
	output, err := g.Repo.NativeGit(ctx, input, "", append(fixed, args...)...)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(output), "\n"), nil
}

// RemoteHead rejects missing, duplicate, malformed or mismatched advertised refs without displaying remote diagnostics.
func (g PublicationGit) RemoteHead(ctx context.Context, branch string) (string, error) {
	tip, err := gitops.RemoteTip(ctx, g.Run, g.Remote, branch)
	if err != nil {
		return "", fmt.Errorf("read remote publication branch failed")
	}
	return tip, nil
}

// Fetch downloads exact refs into the private object database without hooks or local configuration.
func (g PublicationGit) Fetch(ctx context.Context, ref string) error {
	if _, err := g.Run(ctx, nil, "fetch", "--no-tags", "--no-recurse-submodules", g.Remote, "refs/heads/"+ref); err != nil {
		return fmt.Errorf("fetch authorized publication branch failed")
	}
	return nil
}

// Push uses a normal fast-forward push only after exact main and branch advertisements are reread.
func (g PublicationGit) Push(ctx context.Context, base, branch, old, head string, unchanged bool) error {
	main, err := g.RemoteHead(ctx, "main")
	if err != nil {
		return fmt.Errorf("read remote main before publication: %w", err)
	}
	if main == "" {
		return fmt.Errorf("remote main is missing before publication")
	}
	if main != base {
		return ErrPublicationBaseMoved
	}
	current, err := g.RemoteHead(ctx, branch)
	if err != nil {
		return err
	}
	if current != old {
		return fmt.Errorf("remote replacement branch moved before publication")
	}
	if unchanged {
		return nil
	}
	if _, err := g.Run(ctx, nil, "push", "--porcelain", g.Remote, head+":refs/heads/"+branch); err != nil {
		return fmt.Errorf("push replacement failed; inspect remote before retry: %w", githublib.ErrIndeterminate)
	}
	current, err = g.RemoteHead(ctx, branch)
	if err != nil || current != head {
		return fmt.Errorf("pushed branch could not be verified: %w", githublib.ErrIndeterminate)
	}
	return nil
}
