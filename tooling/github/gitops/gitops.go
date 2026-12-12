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

// Package gitops holds the git read and comparison operations shared by the
// automation CLIs. Commit and push stay with each tool because their identities,
// credential helpers and lease semantics differ.
package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// Runner runs git with optional standard input and returns its trimmed stdout.
type Runner func(ctx context.Context, input []byte, args ...string) (string, error)

// TokenSource returns the installation token used to push.
type TokenSource func(ctx context.Context) (string, error)

var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Ops exposes the git operations one publication needs.
type Ops struct {
	run           Runner
	remoteURL     string
	token         TokenSource
	stagedPaths   func(ctx context.Context) ([]string, error)
	commit        func(ctx context.Context, message, name, email string, paths []string) ([]string, error)
	head          func(ctx context.Context) (string, error)
	revParse      func(ctx context.Context, rev string) (string, error)
	changedFiles  func(ctx context.Context, from string) ([]string, error)
	sameChanges   func(ctx context.Context, base, tip, headBase, head string) (bool, error)
	mergesCleanly func(ctx context.Context, base, tip string) (bool, error)
	fetch         func(ctx context.Context, rev string) error
	remoteTip     func(ctx context.Context, ref string) (string, error)
	push          func(ctx context.Context, branch, expectedTip string) error
}

// New runs git in repository and pushes to remoteURL with token authentication.
func New(repository, remoteURL string, token TokenSource) Ops {
	run := func(ctx context.Context, input []byte, args ...string) (string, error) {
		command := exec.CommandContext(ctx, "git", append([]string{"-C", repository}, args...)...)
		if len(input) > 0 {
			command.Stdin = strings.NewReader(string(input))
		}
		var stderr strings.Builder
		command.Stderr = &stderr
		out, err := command.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return strings.TrimSpace(string(out)), nil
	}
	ops := Ops{run: run, remoteURL: remoteURL, token: token}
	ops.stagedPaths = func(ctx context.Context) ([]string, error) {
		out, err := run(ctx, nil, "diff", "--cached", "--name-only")
		if err != nil {
			return nil, err
		}
		return SplitLines(out), nil
	}
	ops.commit = func(ctx context.Context, message, name, email string, paths []string) ([]string, error) {
		if len(paths) == 0 {
			return nil, fmt.Errorf("no publishable paths were provided")
		}
		staged, err := ops.stagedPaths(ctx)
		if err != nil {
			return nil, err
		}
		if len(staged) > 0 {
			return nil, fmt.Errorf("the index already has staged changes: %s", strings.Join(staged, ", "))
		}
		if _, err := run(ctx, nil, append([]string{"add", "-A", "--"}, paths...)...); err != nil {
			return nil, err
		}
		committed, err := ops.stagedPaths(ctx)
		if err != nil {
			return nil, err
		}
		if err := OnlyIntended(committed, paths); err != nil {
			return nil, err
		}
		if len(committed) == 0 {
			return nil, nil
		}
		if _, err := run(ctx, nil, "-c", "user.name="+name, "-c", "user.email="+email, "commit", "--quiet", "--message", message); err != nil {
			return nil, err
		}
		return committed, nil
	}
	ops.head = func(ctx context.Context) (string, error) {
		return run(ctx, nil, "rev-parse", "HEAD")
	}
	ops.revParse = func(ctx context.Context, rev string) (string, error) {
		return run(ctx, nil, "rev-parse", rev+"^{commit}")
	}
	ops.changedFiles = func(ctx context.Context, from string) ([]string, error) {
		out, err := run(ctx, nil, "diff", "--name-only", from, "HEAD")
		if err != nil {
			return nil, err
		}
		return SplitLines(out), nil
	}
	// resolveMergeBase finds the merge base of base and tip, deepening the shallow fetch until the histories meet.
	resolveMergeBase := func(ctx context.Context, base, tip string) (string, error) {
		value, err := run(ctx, nil, "merge-base", base, tip)
		if err == nil {
			return value, nil
		}
		for depth := 4; depth <= 1024; depth *= 2 {
			size := strconv.Itoa(depth)
			_, _ = run(ctx, nil, "fetch", "--quiet", "--depth="+size, remoteURL, base)
			_, _ = run(ctx, nil, "fetch", "--quiet", "--depth="+size, remoteURL, tip)
			if value, err = run(ctx, nil, "merge-base", base, tip); err == nil {
				return value, nil
			}
		}
		return "", fmt.Errorf("resolve merge base for %s and %s: %w", base, tip, err)
	}
	// mergedTree merges other onto base from mergeBase without touching the work tree. It returns
	// the merged tree and whether the merge was clean.
	mergedTree := func(ctx context.Context, base, mergeBase, other string) (string, bool, error) {
		command := exec.CommandContext(ctx, "git", "-C", repository, "merge-tree", "--write-tree", "--no-messages", "--merge-base="+mergeBase, base, other)
		var stdout, stderr strings.Builder
		command.Stdout = &stdout
		command.Stderr = &stderr
		err := command.Run()
		if err == nil {
			tree, _, _ := strings.Cut(stdout.String(), "\n")
			return strings.TrimSpace(tree), true, nil
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("git merge-tree %s %s: %w: %s", base, other, err, strings.TrimSpace(stderr.String()))
	}
	ops.mergesCleanly = func(ctx context.Context, base, tip string) (bool, error) {
		mergeBase, err := resolveMergeBase(ctx, base, tip)
		if err != nil {
			return false, err
		}
		_, clean, err := mergedTree(ctx, base, mergeBase, tip)
		return clean, err
	}
	ops.sameChanges = func(ctx context.Context, base, tip, headBase, head string) (bool, error) {
		tipBase, err := resolveMergeBase(ctx, base, tip)
		if err != nil {
			return false, err
		}
		tipTree, clean, err := mergedTree(ctx, base, tipBase, tip)
		if err != nil || !clean {
			return false, err
		}
		headTree, clean, err := mergedTree(ctx, base, headBase, head)
		if err != nil || !clean {
			return false, err
		}
		out, err := run(ctx, nil, "diff", "--name-only", tipTree, headTree)
		if err != nil {
			return false, err
		}
		return out == "", nil
	}
	ops.fetch = func(ctx context.Context, rev string) error {
		_, err := run(ctx, nil, "fetch", "--quiet", "--depth=2", remoteURL, rev)
		return err
	}
	ops.remoteTip = func(ctx context.Context, ref string) (string, error) {
		return RemoteTip(ctx, run, remoteURL, ref)
	}
	ops.push = func(ctx context.Context, branch, expectedTip string) error {
		value, err := token(ctx)
		if err != nil {
			return err
		}
		askpass, err := createAskpass(value)
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(askpass) }()
		args := []string{
			"-c", "credential.helper=",
			"push", "--force-with-lease=refs/heads/" + branch + ":" + expectedTip,
			remoteURL, "HEAD:refs/heads/" + branch,
		}
		command := exec.CommandContext(ctx, "git", append([]string{"-C", repository}, args...)...)
		command.Env = append(os.Environ(), "GIT_ASKPASS="+askpass, "GITHUB_TOKEN="+value, "GIT_TERMINAL_PROMPT=0")
		if out, err := command.CombinedOutput(); err != nil {
			return fmt.Errorf("push %s: %w: %s", branch, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	return ops
}

// Commit stages only paths, refuses unrelated staged content, and reports what it committed.
func (o Ops) Commit(ctx context.Context, message, name, email string, paths []string) ([]string, error) {
	return o.commit(ctx, message, name, email, paths)
}

// Head returns the commit that will be published.
func (o Ops) Head(ctx context.Context) (string, error) { return o.head(ctx) }

// RevParse resolves a revision that must exist in the checkout.
func (o Ops) RevParse(ctx context.Context, rev string) (string, error) { return o.revParse(ctx, rev) }

// ChangedFiles lists the files that differ between from and HEAD.
func (o Ops) ChangedFiles(ctx context.Context, from string) ([]string, error) {
	return o.changedFiles(ctx, from)
}

// MergesCleanly reports whether tip merges into base without conflicts.
func (o Ops) MergesCleanly(ctx context.Context, base, tip string) (bool, error) {
	return o.mergesCleanly(ctx, base, tip)
}

// SameChanges reports whether merging tip onto base, from its merge base, and merging head onto
// base, from headBase, leave identical trees. Edits other pull requests made to the same files
// after tip was cut do not count as a difference, and neither does a file renamed on base when
// both sides carry the same edit at the new name. A difference at any path, including a renamed
// one, the same change at another position in a file, or a merge that is not clean makes the
// answer false, so it fails closed.
func (o Ops) SameChanges(ctx context.Context, base, tip, headBase, head string) (bool, error) {
	return o.sameChanges(ctx, base, tip, headBase, head)
}

// Fetch downloads one revision so its files can be compared locally.
func (o Ops) Fetch(ctx context.Context, rev string) error { return o.fetch(ctx, rev) }

// RemoteTip returns the current tip of ref on the remote, or "" when absent.
func (o Ops) RemoteTip(ctx context.Context, ref string) (string, error) { return o.remoteTip(ctx, ref) }

// Push publishes HEAD to branch while pinning the expected remote tip.
func (o Ops) Push(ctx context.Context, branch, expectedTip string) error {
	return o.push(ctx, branch, expectedTip)
}

// RemoteTip reads one advertised branch tip and rejects ambiguous output.
func RemoteTip(ctx context.Context, run Runner, remote, branch string) (string, error) {
	out, err := run(ctx, nil, "ls-remote", "--heads", remote, "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	lines := SplitLines(out)
	if len(lines) == 0 {
		return "", nil
	}
	fields := strings.Split(lines[0], "\t")
	if len(lines) != 1 || len(fields) != 2 || !shaPattern.MatchString(fields[0]) || fields[1] != "refs/heads/"+branch {
		return "", fmt.Errorf("ambiguous remote branch %s", branch)
	}
	return fields[0], nil
}

// OnlyIntended rejects a staged set that includes a path outside the intended list.
func OnlyIntended(committed, intended []string) error {
	allowed := make(map[string]struct{}, len(intended))
	for _, path := range intended {
		allowed[path] = struct{}{}
	}
	for _, path := range committed {
		if _, ok := allowed[path]; !ok {
			return fmt.Errorf("%s is outside the publishable paths", path)
		}
	}
	return nil
}

// SplitLines drops blank entries from git output.
func SplitLines(out string) []string {
	lines := make([]string, 0, strings.Count(out, "\n")+1)
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// createAskpass writes the helper that feeds the installation token to git.
func createAskpass(token string) (string, error) {
	file, err := os.CreateTemp("", "askpass-*.sh")
	if err != nil {
		return "", fmt.Errorf("create the askpass helper: %w", err)
	}
	if _, err := file.WriteString("#!/bin/sh\nprintf '%s' \"${GITHUB_TOKEN}\"\n"); err != nil {
		return "", fmt.Errorf("write the askpass helper: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("close the askpass helper: %w", err)
	}
	if err := os.Chmod(file.Name(), 0o700); err != nil {
		return "", fmt.Errorf("secure the askpass helper: %w", err)
	}
	return file.Name(), nil
}
