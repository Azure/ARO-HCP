// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

func TestTypeSpecReplayForLockOnlyUpdates(t *testing.T) {
	for _, tc := range []struct {
		pkg, old, updated string
		wantMismatch      bool
	}{
		{pkg: "prettier", old: "3.9.9", updated: "3.9.10"},
		{pkg: "@typespec/compiler", old: "1.19.0", updated: "1.19.1", wantMismatch: true},
	} {
		t.Run(tc.pkg, func(t *testing.T) {
			f := newCandidateFixture(t)
			root := f.options.Root
			const lock = "api/package-lock.json"
			const oldLock = `{"lockfileVersion":3,"packages":{"node_modules/prettier":{"version":"3.9.9"},"node_modules/@typespec/compiler":{"version":"1.19.0"}}}`
			candidateFixtureGit(t, root, "restore", "api/package.json")
			candidateFixtureWrite(t, root, lock, oldLock+"\n")
			candidateFixtureGit(t, root, "add", "--", lock)
			candidateFixtureGit(t, root, "commit", "-m", "Record lockfile with both families")
			base := candidateFixtureGit(t, root, "rev-parse", "HEAD")
			versionChange := fmt.Sprintf(`"node_modules/%s":{"version":"`, tc.pkg)
			candidateFixtureWrite(t, root, lock, strings.Replace(oldLock, versionChange+tc.old, versionChange+tc.updated, 1)+"\n")
			patch := candidateFixtureGit(t, root, "diff", "--", lock) + "\n"
			checkout, cleanup, err := f.v.worktree(t.Context(), "lock-verifier", base)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := cleanup(); err != nil {
					t.Error(err)
				}
			}()
			verifier, err := newNativeCandidate(checkout.root, t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			verifier.execute = f.consume
			f.effect = func(root string, command nativeCandidateCommand) error {
				if command.name == "npm-generated-vendor" {
					candidateFixtureWrite(t, root, "internal/go.sum", "example.com/module v1.2.3 h1:Yg==\n")
				}
				return nil
			}
			err = verifier.verifyTypeSpecMetadata(t.Context(), nativePublicationRequest{ExpectedBaseSHA: base, Patch: patch}, []string{lock}, []string{lock})
			if tc.wantMismatch {
				if err == nil || !strings.Contains(err.Error(), "TypeSpec Go metadata differs from regenerated output: internal/go.sum") {
					t.Fatalf("expected a missing Go checksum to block TypeSpec publication, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unrelated Go metadata blocked the npm-only update: %v", err)
			}
		})
	}
}

func TestCompareTypeSpecMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, file, content string
		remove              bool
	}{
		{name: "same bytes"},
		{name: "different requirement", file: "internal/go.mod", content: "module example.com/internal\n\nrequire example.com/module v1.2.4\n"},
		{name: "different checksum", file: "internal/go.sum", content: "example.com/module v1.2.3 h1:YQ==\n"},
		{name: "omitted checksum", file: "internal/go.sum", remove: true},
		{name: "extra checksum file", file: "other/go.sum", content: "example.com/module v1.2.3 h1:Yg==\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			candidateFixtureGit(t, root, "init", "-b", "main")
			candidateFixtureWrite(t, root, "internal/go.mod", "module example.com/internal\n\nrequire example.com/module v1.2.3\n")
			candidateFixtureWrite(t, root, "internal/go.sum", "example.com/module v1.2.3 h1:Yg==\n")
			candidateFixtureGit(t, root, "add", "-A")
			rebuilt := candidateFixtureGit(t, root, "write-tree")
			switch {
			case tc.remove:
				if err := os.Remove(filepath.Join(root, tc.file)); err != nil {
					t.Fatal(err)
				}
			case tc.file != "":
				candidateFixtureWrite(t, root, tc.file, tc.content)
			}
			candidateFixtureGit(t, root, "add", "-A")
			submitted := candidateFixtureGit(t, root, "write-tree")
			v := nativeCandidate{root: root, repo: &repository.Repo{Path: root}}
			err := v.compareTypeSpecMetadata(t.Context(), submitted, rebuilt)
			if tc.file == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.HasSuffix(err.Error(), ": "+tc.file) {
				t.Fatalf("expected the verifier to reject %s, got %v", tc.file, err)
			}
		})
	}
}
