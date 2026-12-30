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
	Repo    *Repo
	Remote  string
	BaseRef string // Defaults to main.
	// AllowFileTransport is a test-only escape hatch for CI pods that do not ship git-daemon; scope it narrowly, never for production.
	AllowFileTransport bool
	// AllowBaseAdvance accepts a remote base tip that contains the prepared base, so an unrelated merge does not block the write.
	AllowBaseAdvance bool
}

// Run preserves NativeGit's config, hook, filter and environment safeguards; only the fixed compiled helper sees inherited GH_TOKEN.
func (g PublicationGit) Run(ctx context.Context, input []byte, args ...string) (string, error) {
	transport := "never"
	if g.AllowFileTransport {
		transport = "always"
	}
	fixed := []string{"-c", "credential.https://github.com.helper=!gh auth git-credential", "-c", "protocol.ext.allow=never", "-c", "protocol.file.allow=" + transport, "-c", "fetch.fsckObjects=true", "-c", "transfer.fsckObjects=true"}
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

// baseMatches accepts the exact prepared base or, when base advancement is
// allowed, any remote tip that contains it.
func (g PublicationGit) baseMatches(ctx context.Context, base, tip string) bool {
	if tip == base {
		return true
	}
	if !g.AllowBaseAdvance {
		return false
	}
	contains, err := g.contains(ctx, base, tip)
	return err == nil && contains
}

// contains reports whether commit is an ancestor of tip using the private object database.
func (g PublicationGit) contains(ctx context.Context, commit, tip string) (bool, error) {
	if commit == tip {
		return true, nil
	}
	baseRef := g.BaseRef
	if baseRef == "" {
		baseRef = "main"
	}
	if err := g.Fetch(ctx, baseRef); err != nil {
		return false, fmt.Errorf("fetch remote base %s for ancestry: %w", baseRef, err)
	}
	ancestor, err := g.Run(ctx, nil, "merge-base", commit, tip)
	return err == nil && ancestor == commit, nil
}

// Replace force-updates a stale proposal branch only when the remote base contains the candidate base.
func (g PublicationGit) Replace(ctx context.Context, base, branch, expectedHead, head string) error {
	baseRef := g.BaseRef
	if baseRef == "" {
		baseRef = "main"
	}
	tip, err := g.RemoteHead(ctx, baseRef)
	if err != nil {
		return fmt.Errorf("read remote base %s before replacement: %w", baseRef, err)
	}
	if tip != base && !g.baseMatches(ctx, base, tip) {
		return ErrPublicationBaseMoved
	}
	current, err := g.RemoteHead(ctx, branch)
	if err != nil {
		return err
	}
	if current == "" || current != expectedHead {
		return errors.New("remote replacement branch moved before replacement")
	}
	lease := "--force-with-lease=" + branch + ":" + expectedHead
	if _, err := g.Run(ctx, nil, "push", lease, g.Remote, head+":refs/heads/"+branch); err != nil {
		return fmt.Errorf("replace stale proposal branch: %w", err)
	}
	current, err = g.RemoteHead(ctx, branch)
	if err != nil || current != head {
		return fmt.Errorf("replaced branch could not be verified: %w", githublib.ErrIndeterminate)
	}
	return nil
}

// Push uses a normal fast-forward push only after exact base and branch advertisements are reread.
func (g PublicationGit) Push(ctx context.Context, base, branch, old, head string, unchanged bool) error {
	baseRef := g.BaseRef
	if baseRef == "" {
		baseRef = "main"
	}
	tip, err := g.RemoteHead(ctx, baseRef)
	if err != nil {
		return fmt.Errorf("read remote base %s before publication: %w", baseRef, err)
	}
	if tip == "" {
		if baseRef == "main" {
			return errors.New("remote main is missing before publication")
		}
		return fmt.Errorf("remote base %s is missing before publication", baseRef)
	}
	if tip != base && !g.baseMatches(ctx, base, tip) {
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
