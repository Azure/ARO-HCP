// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"fmt"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/model"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

// TestNPMUpdateTrees verifies direct locked upgrades independently of the working checkout.
func TestNPMUpdateTrees(t *testing.T) {
	const manifest = `{"devDependencies":{"@typespec/compiler":"%s"}%s}`
	const lock = `{"lockfileVersion":3,"packages":{"":{"devDependencies":{"@typespec/compiler":"%s"}},"node_modules/@typespec/compiler":{"version":"%s"}}}`
	f := newNativeIntegrationFixture(t, func(f *nativeIntegrationFixture) {
		f.write(npmManifest, fmt.Sprintf(manifest, "^1.0.0", ""))
		f.write(npmLock, fmt.Sprintf(lock, "^1.0.0", "1.1.0"))
	})
	repo := &repository.Repo{Path: f.root}
	for _, test := range []struct {
		name, current, declared, root, resolved, extra, path string
		valid                                                bool
	}{
		{"locked above floor", "1.1.0", "1.2.0", "1.2.0", "1.2.0", "", "internal/azureapi/v1/generated/model.go", true},
		{"stale base", "1.0.0", "1.2.0", "1.2.0", "1.2.0", "", "", false},
		{"stale manifest", "1.1.0", "^1.0.0", "^1.0.0", "1.2.0", "", "", false},
		{"stale root", "1.1.0", "1.2.0", "^1.0.0", "1.2.0", "", "", false},
		{"solver overshoot", "1.1.0", "1.2.0", "1.2.0", "1.3.0", "", "", false},
		{"added script", "1.1.0", "1.2.0", "1.2.0", "1.2.0", `,"scripts":{"install":"echo unexpected"}`, "", false},
		{"other lock", "1.1.0", "1.2.0", "1.2.0", "1.2.0", "", "other/package-lock.json", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.write(npmManifest, fmt.Sprintf(manifest, test.declared, test.extra))
			f.write(npmLock, fmt.Sprintf(lock, test.root, test.resolved))
			f.git("add", "--", npmManifest, npmLock)
			tree := f.git("write-tree")
			f.write(npmManifest, "{}")
			row := discovery.Update{Package: "@typespec/compiler", Status: model.VersionOutdated, Target: "1.2.0", Consumers: []discovery.Consumer{{Manifest: npmLock, Current: test.current}}}
			request := UpdateRequest{Ecosystem: "npm", Base: f.base, Metadata: tree, Tree: tree, Updates: []discovery.Update{row}}
			paths := []string{npmManifest, npmLock}
			if test.path != "" {
				paths = append(paths, test.path)
			}
			err := validateNPMUpdate(t.Context(), repo, request, paths)
			if (err == nil) != test.valid {
				t.Fatalf("expected valid=%t, got %v", test.valid, err)
			}
			if !test.valid {
				return
			}
			first, err := f.publisher.PublishUpdate(t.Context(), repo, request)
			if err != nil {
				t.Fatal(err)
			}
			second, err := f.publisher.PublishUpdate(t.Context(), repo, request)
			if err != nil || second.Number != first.Number || second.Outcome != "existing" {
				t.Fatalf("repeat: %+v, %v", second, err)
			}
		})
	}
}
