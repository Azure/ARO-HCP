// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

// TestDirectDockerPublication reuses one ready proposal without a source pull request.
func TestDirectDockerPublication(t *testing.T) {
	const image = "mcr.microsoft.com/azure-cli:azurelinux3.0"
	current, target := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	f := newNativeIntegrationFixture(t, func(f *nativeIntegrationFixture) {
		f.write("backend/Dockerfile", "FROM "+image+"@"+current+"\n")
	})
	delete(f.pulls, 1)
	repo := &repository.Repo{Path: f.root}
	plan := discovery.UpdatePlan{BaseSHA: f.base, Ecosystem: "docker", Updates: []discovery.Update{{Package: image, Status: "outdated", Target: target, Consumers: []discovery.Consumer{{Manifest: "backend/Dockerfile", Current: current}}}}}
	request, err := PrepareUpdate(t.Context(), repo, plan, t.TempDir(), nil, "", nil, io.Discard)
	if err != nil || request == nil {
		t.Fatalf("prepare Docker: %v", err)
	}
	first, err := f.publisher.PublishUpdate(t.Context(), repo, *request)
	if err != nil {
		t.Fatal(err)
	}
	if f.remoteGit("show", first.HeadSHA+":backend/Dockerfile") != "FROM "+image+"@"+target || f.remoteGit("rev-parse", first.HeadSHA+"^") != f.base {
		t.Fatal("expected a single digest commit")
	}
	second, err := f.publisher.PublishUpdate(t.Context(), repo, *request)
	if err != nil || second.Number != first.Number || second.Outcome != "existing" || len(f.pulls) != 1 {
		t.Fatalf("repeat: %+v, %v", second, err)
	}
}

// TestDockerUpdate checks exact stage replacements against real Git trees.
func TestDockerUpdate(t *testing.T) {
	const name = "image-sync/oc-mirror/Dockerfile"
	const image = "mcr.microsoft.com/azure-cli"
	old := "sha256:32a819682322c5479caff119b47bf5d74ee2c745f779220b719046560c37903a"
	target := "sha256:" + strings.Repeat("b", 64)
	for _, channel := range []string{"", ":azurelinux3.0"} {
		t.Run("azure-cli"+channel, func(t *testing.T) {
			pkg := image + channel
			unchanged := "# FROM " + pkg + "@" + old + "\nRUN echo " + pkg + "@" + old + "\nFROM " + image + ":other@" + old + "\n"
			manifest := func(digest string) string {
				stage := "FROM --platform=linux/amd64 " + pkg + "@" + digest + "\n"
				return stage + unchanged + strings.TrimSuffix(stage, "\n") + "\\\n AS builder\n"
			}
			f := newNativeIntegrationFixture(t, func(f *nativeIntegrationFixture) {
				f.write(name, manifest(old))
			})
			repo := &repository.Repo{Path: f.root}
			v := nativeCandidate{root: f.root, repo: repo}
			pin := discovery.Consumer{Manifest: name, Current: old}
			updates := []discovery.Update{{Package: pkg, Target: target, Consumers: []discovery.Consumer{pin, pin}}}
			if err := v.applyDocker(t.Context(), updates); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(f.root, name))
			if err != nil || string(got) != manifest(target) {
				t.Fatalf("updated Dockerfile: %s, error: %v", got, err)
			}
			for _, extra := range []string{"", "RUN unwanted\n"} {
				f.write(name, manifest(target)+extra)
				f.git("add", name)
				tree := f.git("write-tree")
				r := UpdateRequest{Base: f.base, Tree: tree, Metadata: tree, Updates: updates}
				err := validateDockerUpdate(t.Context(), repo, r, []string{name})
				if (err != nil) != (extra != "") {
					t.Fatalf("validate with extra %q: %v", extra, err)
				}
			}
			f.write("untracked/Dockerfile", manifest(old))
			for _, invalid := range []string{"untracked/Dockerfile", "../Dockerfile", "backend/go.mod", "vendor/Dockerfile"} {
				updates[0].Consumers = []discovery.Consumer{{Manifest: invalid, Current: old}}
				if err := v.applyDocker(t.Context(), updates); err == nil {
					t.Errorf("accepted %q", invalid)
				}
			}
		})
	}
}
