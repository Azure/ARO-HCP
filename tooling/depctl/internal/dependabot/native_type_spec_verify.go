// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

var nativeTypeSpecInputs = []string{"api/package.json", "api/package-lock.json", "api/npm-shrinkwrap.json"}

// VerifyNativeRequest returns the digest of a request checked in the credential-free verifier.
func VerifyNativeRequest(ctx context.Context, root, outputFile string) (digest string, err error) {
	request, err := ReadNativePublicationRequest(outputFile)
	if err != nil || request == nil {
		return "", err
	}
	paths, err := nativePatchPaths(request.request.Patch)
	if err != nil {
		return "", err
	}
	var inputs []string
	for _, name := range nativeTypeSpecInputs {
		for _, changed := range paths {
			if changed == name {
				inputs = append(inputs, name)
				break
			}
		}
	}
	if len(inputs) == 0 {
		return request.digest, nil
	}
	directory, err := os.MkdirTemp("", "native-verify-")
	if err != nil {
		return "", fmt.Errorf("create verification checkout: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(directory)) }()
	checkout := filepath.Join(directory, "checkout")
	source := &repository.Repo{Path: root}
	if _, err := source.NativeGit(ctx, nil, "", "clone", "--shared", "--no-checkout", "--", root, checkout); err != nil {
		return "", fmt.Errorf("clone verification base: %w", err)
	}
	v, err := newNativeCandidate(checkout, filepath.Join(directory, "logs"), nil)
	if err != nil {
		return "", err
	}
	if err := v.verifyTypeSpecMetadata(ctx, request.request, inputs, paths); err != nil {
		return "", err
	}
	return request.digest, nil
}

// VerifyTypeSpecMetadata rebuilds from npm inputs only and compares the full Go metadata change.
func (v *nativeCandidate) verifyTypeSpecMetadata(ctx context.Context, request nativePublicationRequest, inputs, paths []string) error {
	base := request.ExpectedBaseSHA
	if _, err := v.git(ctx, "", "checkout", "--detach", base); err != nil {
		return err
	}
	if _, err := v.repo.NativeGit(ctx, []byte(request.Patch), "", "apply", "--cached", "--whitespace=error", "-"); err != nil {
		return fmt.Errorf("read submitted replacement: %w", err)
	}
	submitted, err := v.git(ctx, "", "write-tree")
	if err != nil {
		return err
	}
	// Direct manifest intent takes precedence over lockfile solver changes.
	intentFiles := inputs
	if inputs[0] == "api/package.json" {
		intentFiles = inputs[:1]
	}
	typeSpec := false
	for _, name := range intentFiles {
		before, err := v.git(ctx, "", "show", base+":"+name)
		if err != nil {
			return err
		}
		after, err := v.git(ctx, "", "show", submitted+":"+name)
		if err != nil {
			return err
		}
		changes, err := nativeChanges(ctx, nil, name, before, after)
		if err != nil {
			return fmt.Errorf("read npm intent in %s: %w", name, err)
		}
		for _, change := range changes {
			typeSpec = typeSpec || nativeUpgradeFamily("npm", change["package"].(string)) == "typespec"
		}
	}
	for _, name := range paths {
		typeSpec = typeSpec || nativeGoMetadataPath(name)
	}
	if !typeSpec {
		return nil
	}
	patch, err := v.repo.NativeGit(ctx, nil, "", append([]string{"diff", "--no-ext-diff", "--no-textconv", "--binary", base, submitted, "--"}, inputs...)...)
	if err != nil {
		return fmt.Errorf("extract submitted npm inputs: %w", err)
	}
	if _, err := v.git(ctx, "", "read-tree", base); err != nil {
		return err
	}
	if _, err := v.repo.NativeGit(ctx, patch, "", "apply", "--cached", "--whitespace=error", "-"); err != nil {
		return fmt.Errorf("apply npm inputs to verification base: %w", err)
	}
	if _, err := v.git(ctx, "", append([]string{"checkout-index", "--force", "--"}, inputs...)...); err != nil {
		return fmt.Errorf("materialize npm inputs for verification: %w", err)
	}
	initial, err := v.state(ctx)
	if err != nil {
		return err
	}
	drift, err := v.baseline(ctx, base, initial, inputs)
	if err != nil {
		return err
	}
	plan, err := v.plan(ctx, base, map[string]any{"ecosystem": "npm"}, inputs, "")
	if err != nil {
		return err
	}
	for _, command := range plan {
		if _, err := v.run(ctx, command, ""); err != nil {
			return err
		}
	}
	if err := v.excludeBaseline(ctx, base, drift); err != nil {
		return err
	}
	vendor := nativeCandidateCommand{name: "npm-generated-vendor", argv: []string{"make", "vendor"}, directory: ".", environment: []string{"GOWORK=" + filepath.Join(v.root, "go.work")}}
	if _, err := v.run(ctx, vendor, ""); err != nil {
		return err
	}
	if err := v.stage(ctx, base, ""); err != nil {
		return err
	}
	rebuilt, err := v.git(ctx, "", "write-tree")
	if err != nil {
		return err
	}
	return v.compareTypeSpecMetadata(ctx, submitted, rebuilt)
}

// NativeGoMetadataPath identifies checked-in module metadata outside vendored dependencies.
func nativeGoMetadataPath(name string) bool {
	return !nativeVendorPath(name) && (path.Base(name) == "go.mod" || path.Base(name) == "go.sum")
}

// CompareTypeSpecMetadata checks Git blob identity and detects missing or extra files.
func (v *nativeCandidate) compareTypeSpecMetadata(ctx context.Context, submitted, rebuilt string) error {
	changed, err := v.git(ctx, "", "diff", "--no-renames", "--name-only", "-z", submitted, rebuilt)
	if err != nil {
		return err
	}
	for name := range strings.SplitSeq(changed, "\x00") {
		if nativeGoMetadataPath(name) {
			return fmt.Errorf("TypeSpec Go metadata differs from regenerated output: %s", name)
		}
	}
	return nil
}
