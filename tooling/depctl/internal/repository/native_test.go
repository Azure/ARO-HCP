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

package repository

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer captures child process output concurrently with the probe loop.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNativeGitPrivateIndexDisablesExecutableConfiguration(t *testing.T) {
	root := t.TempDir()
	requestGit(t, root, "init", "-b", "main")
	requestGit(t, root, "config", "user.name", "Fixture")
	requestGit(t, root, "config", "user.email", "fixture@example.test")
	for name, text := range map[string]string{
		"go.mod":         "base\n",
		".gitattributes": "go.mod filter=trap\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	requestGit(t, root, "add", ".")
	requestGit(t, root, "commit", "-m", "baseline")
	repo := &Repo{Path: root}
	indexPath := filepath.Join(root, ".git", "index")
	before, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	trap := "touch " + filepath.Join(root, "EXECUTED")
	for _, name := range []string{"filter.trap.clean", "filter.trap.process", "filter.trap.smudge", "core.fsmonitor", "credential.helper"} {
		requestGit(t, root, "config", name, trap)
	}
	hooks := t.TempDir()
	for _, hook := range []string{"pre-commit", "prepare-commit-msg", "commit-msg", "post-commit", "post-checkout"} {
		if err := os.WriteFile(filepath.Join(hooks, hook), []byte("#!/bin/sh\n"+trap+"\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	requestGit(t, root, "config", "core.hooksPath", hooks)
	requestGit(t, root, "config", "commit.gpgSign", "true")
	requestGit(t, root, "config", "gpg.program", filepath.Join(root, "absent-signer"))
	for key, value := range map[string]string{
		"GIT_DIR": "/absent/repository", "GIT_WORK_TREE": "/absent/tree",
		"GIT_INDEX_FILE": "/absent/index", "GIT_CONFIG_COUNT": "1",
		"GIT_CONFIG_KEY_0": "core.fsmonitor", "GIT_CONFIG_VALUE_0": trap,
		"GIT_CONFIG_PARAMETERS": "'core.fsmonitor'='false'",
	} {
		t.Setenv(key, value)
	}
	ctx := context.Background()
	privateIndex := filepath.Join(t.TempDir(), "index")
	if _, err := repo.NativeGit(ctx, nil, privateIndex, "read-tree", "HEAD"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("candidate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.NativeGit(ctx, nil, privateIndex, "add", "--", "go.mod"); err != nil {
		t.Fatal(err)
	}
	content, err := repo.NativeGit(ctx, nil, privateIndex, "show", ":go.mod")
	if err != nil || string(content) != "candidate\n" {
		t.Fatalf("private staged content %q: %v", content, err)
	}
	after, err := os.ReadFile(indexPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("private Git mutated caller index")
	}
	if _, err := repo.NativeGit(ctx, nil, privateIndex, "commit", "-m", "candidate"); err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(t.TempDir(), "checkout")
	if _, err := repo.NativeGit(ctx, nil, "", "worktree", "add", "--detach", checkout, "HEAD"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := repo.NativeGit(ctx, nil, "", "worktree", "remove", "--force", checkout); err != nil {
			t.Error(err)
		}
	}()
	if _, err := os.Stat(filepath.Join(root, "EXECUTED")); !os.IsNotExist(err) {
		t.Fatal("executed Git configuration")
	}
	content, err = repo.NativeGit(ctx, nil, "", "config", "--get-all", "credential.helper")
	if err != nil || !strings.HasSuffix(string(content), "\n\n") {
		t.Fatalf("credential helpers were not reset: %q: %v", content, err)
	}
}

func TestRepoStatusAndWorktreeRejectExecutableConfiguration(t *testing.T) {
	root := t.TempDir()
	requestGit(t, root, "init", "-b", "main")
	requestGit(t, root, "config", "user.name", "Fixture")
	requestGit(t, root, "config", "user.email", "fixture@example.test")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	requestGit(t, root, "add", ".")
	requestGit(t, root, "commit", "-m", "baseline")
	repo := &Repo{Path: root}
	trap := "touch " + filepath.Join(root, "EXECUTED")
	requestGit(t, root, "config", "core.fsmonitor", trap)
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte("#!/bin/sh\n"+trap+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	requestGit(t, root, "config", "core.hooksPath", hooks)
	ctx := context.Background()
	if dirty, err := repo.DirtyPaths(ctx); err != nil || len(dirty) != 0 {
		t.Fatalf("dirty paths: %v %v", dirty, err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("candidate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if dirty, err := repo.DirtyPaths(ctx); err != nil || strings.Join(dirty, ",") != "go.mod" {
		t.Fatalf("dirty paths after edit: %v %v", dirty, err)
	}
	head := requestGit(t, root, "rev-parse", "HEAD")
	if err := repo.AddWorktree(ctx, filepath.Join(t.TempDir(), "candidate"), head); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "EXECUTED")); err == nil {
		t.Fatal("configured command ran during status or worktree creation")
	}
}

// TestPublicationGitReplace verifies that a stale proposal branch is
// force-updated only when the base and branch tips match the caller's
// expectations, and that concurrent movement is rejected.
func TestPublicationGitReplace(t *testing.T) {
	root := t.TempDir()
	requestGit(t, root, "init", "-q", "--bare")
	requestGit(t, root, "config", "daemon.receivepack", "true")
	seed := t.TempDir()
	requestGit(t, seed, "init", "-q", "-b", "main")
	requestGit(t, seed, "config", "user.name", "Fixture")
	requestGit(t, seed, "config", "user.email", "fixture@example.test")
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(seed, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "base\n")
	requestGit(t, seed, "add", ".")
	requestGit(t, seed, "commit", "-m", "base")
	base := requestGit(t, seed, "rev-parse", "HEAD")
	requestGit(t, seed, "remote", "add", "origin", root)
	requestGit(t, seed, "push", "-q", "origin", "main")

	// The stale proposal branch is based on the original main.
	requestGit(t, seed, "checkout", "-q", "-b", "depctl-go-stale", base)
	write("go.mod", "stale\n")
	requestGit(t, seed, "commit", "-qam", "stale")
	oldHead := requestGit(t, seed, "rev-parse", "HEAD")
	requestGit(t, seed, "push", "-q", "origin", "depctl-go-stale")
	requestGit(t, seed, "checkout", "-q", "main")

	// Main advances.
	write("docs.txt", "main moved\n")
	requestGit(t, seed, "add", ".")
	requestGit(t, seed, "commit", "-m", "advance main")
	newBase := requestGit(t, seed, "rev-parse", "HEAD")
	requestGit(t, seed, "push", "-q", "origin", "main")

	// Build the replacement commit chain directly in the bare repository's
	// object store through a work tree that can write to it.
	work := t.TempDir()
	requestGit(t, root, "worktree", "add", "-q", "--detach", work, newBase)
	requestGit(t, work, "config", "user.name", "Fixture")
	requestGit(t, work, "config", "user.email", "fixture@example.test")
	if err := os.WriteFile(filepath.Join(work, "docs.txt"), []byte("replacement\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	requestGit(t, work, "add", ".")
	requestGit(t, work, "commit", "-m", "replacement")
	newHead := requestGit(t, work, "rev-parse", "HEAD")

	// Serve the bare repository over git:// so PublicationGit's protocol
	// restrictions (file:// disabled) apply exactly as they do in production.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	// Log the daemon's own output: CI failures must not be a blind
	// "connection refused" with the reason discarded.
	var daemonOut syncBuffer
	daemonArgs := []string{"daemon", "--verbose", "--reuseaddr", "--export-all", "--enable=receive-pack", "--listen=127.0.0.1", fmt.Sprintf("--port=%d", port), "--base-path=" + filepath.Dir(root)}
	daemon := exec.Command("git", daemonArgs...)
	daemon.Stdout = &daemonOut
	daemon.Stderr = &daemonOut
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = daemon.Process.Kill()
		_, _ = daemon.Process.Wait()
	})
	remote := fmt.Sprintf("git://127.0.0.1:%d/%s", port, filepath.Base(root))
	deadline := time.Now().Add(10 * time.Second)
	for {
		probe, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err == nil {
			_ = probe.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("git daemon did not start: %v\n%s", err, daemonOut.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// The replacement commit was created in the linked worktree, which shares
	// the bare repository's object database.
	repo := &Repo{Path: work}
	git := PublicationGit{Repo: repo, Remote: remote}
	if err := git.Replace(t.Context(), newBase, "depctl-go-stale", oldHead, newHead); err != nil {
		t.Fatalf("Replace() = %v", err)
	}
	if got := requestGit(t, root, "rev-parse", "refs/heads/depctl-go-stale"); got != newHead {
		t.Fatalf("branch = %s, want %s", got, newHead)
	}
	if err := git.Replace(t.Context(), newBase, "depctl-go-stale", oldHead, newHead); err == nil || !strings.Contains(err.Error(), "branch moved") {
		t.Fatalf("stale expected head must fail, got %v", err)
	}
	if err := git.Replace(t.Context(), oldHead, "depctl-go-stale", newHead, newHead); !errors.Is(err, ErrPublicationBaseMoved) {
		t.Fatalf("moved base must return ErrPublicationBaseMoved, got %v", err)
	}
	// A missing branch must also fail before any push.
	if err := git.Replace(t.Context(), newBase, "missing", newHead, newHead); err == nil {
		t.Fatal("missing branch must be rejected")
	}
}

func TestNativeGitInputAndReplacementObjectsAreIsolated(t *testing.T) {
	root := t.TempDir()
	requestGit(t, root, "init", "-q")
	repo := &Repo{Path: root}
	ctx := context.Background()
	original := []byte("original\x00bytes\n")
	first, err := repo.NativeGit(ctx, original, "", "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	second, err := repo.NativeGit(ctx, []byte("replacement"), "", "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	object := strings.TrimSpace(string(first))
	requestGit(t, root, "replace", object, strings.TrimSpace(string(second)))
	content, err := repo.NativeGit(ctx, nil, "", "cat-file", "blob", object)
	if err != nil || !bytes.Equal(content, original) {
		t.Fatalf("replacement changed native object bytes: %q: %v", content, err)
	}
}
