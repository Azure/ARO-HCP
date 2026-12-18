// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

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
