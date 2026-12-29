// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

const npmManifest = "api/package.json"

var npmRegistryName = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)

type npmInputs struct {
	manifest map[string]any
	packages map[string]any
}

// Read the requested revision and project the expected direct pins onto its manifest.
func checkedNPMManifest(ctx context.Context, repo *repository.Repo, revision string, updates []discovery.Update, base bool) (map[string]any, error) {
	read := func(name string) (map[string]any, error) {
		data, err := repo.NativeGit(ctx, nil, "", "show", revision+":"+name)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		value, err := policy.DecodeEvidence(data)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", name, err)
		}
		return policy.EvidenceObject(value)
	}
	manifest, err := read(npmManifest)
	if err != nil {
		return nil, fmt.Errorf("read npm manifest: %w", err)
	}
	lock, err := read(npmLock)
	if err != nil {
		return nil, fmt.Errorf("read npm lock: %w", err)
	}
	packages, err := policy.EvidenceObject(lock["packages"])
	if err != nil {
		return nil, fmt.Errorf("parse locked packages: %w", err)
	}
	inputs := npmInputs{manifest: manifest, packages: packages}
	if err := inputs.checkPins(updates, base); err != nil {
		return nil, fmt.Errorf("verify npm pins: %w", err)
	}
	return manifest, nil
}

// Check direct declarations and resolutions, projecting only requested pins onto the base manifest.
func (inputs npmInputs) checkPins(updates []discovery.Update, base bool) error {
	root, err := policy.EvidenceObject(inputs.packages[""])
	if err != nil {
		return fmt.Errorf("parse npm lock root: %w", err)
	}
	for _, row := range updates {
		if !npmRegistryName.MatchString(row.Package) || len(row.Consumers) != 1 || row.Consumers[0].Manifest != npmLock || row.Consumers[0].Indirect {
			return fmt.Errorf("invalid direct npm consumer for %q", row.Package)
		}
		current := row.Consumers[0].Current
		fromOp, from, fromOK := nativeNPMVersion(current)
		toOp, to, toOK := nativeNPMVersion(row.Target)
		if !fromOK || !toOK || fromOp != "" || toOp != "" || nativeReleaseCompare(to, from) <= 0 {
			return fmt.Errorf("invalid npm upgrade for %s: %s to %s", row.Package, current, row.Target)
		}
		want := row.Target
		if base {
			want = current
		}
		entry, _ := inputs.packages["node_modules/"+row.Package].(map[string]any)
		if entry["version"] != want || entry["link"] == true || entry["name"] != nil && entry["name"] != row.Package {
			return fmt.Errorf("expected locked %s@%s", row.Package, want)
		}
		if !base && len(row.Alerts) != 0 {
			for location, raw := range inputs.packages {
				copy, _ := raw.(map[string]any)
				if !strings.HasSuffix(location, "/node_modules/"+row.Package) && copy["name"] != row.Package {
					continue
				}
				if copy["link"] == true || !patchedVersion("v"+stringField(copy, "version"), "v"+want) {
					return fmt.Errorf("unpatched npm copy at %s", location)
				}
			}
		}
		found := false
		for _, section := range []string{"dependencies", "devDependencies", "optionalDependencies"} {
			deps, _ := inputs.manifest[section].(map[string]any)
			locked, _ := root[section].(map[string]any)
			declared, exists := deps[row.Package].(string)
			if !exists && locked[row.Package] == nil {
				continue
			}
			op, floor, ok := nativeNPMVersion(declared)
			matches := declared == want
			if base && op != "" {
				// A ^0.0.x declaration permits no patch drift, unlike a tilde.
				exact := op == "^" && floor[0] == 0 && floor[1] == 0
				matches = nativeNPMCovers(want, declared, true) && (!exact || floor == from)
			}
			if found || !ok || !matches || locked[row.Package] != declared {
				return fmt.Errorf("inconsistent direct %s declaration for %s@%s", section, row.Package, want)
			}
			found = true
			if base {
				deps[row.Package] = row.Target
			}
		}
		if !found {
			return fmt.Errorf("%s does not directly require %s", npmManifest, row.Package)
		}
	}
	return nil
}

// Resolve exact registry versions without lifecycle scripts, then run fixed TypeSpec consumers.
func (v *nativeCandidate) applyNPM(ctx context.Context, updates []discovery.Update, env []string) error {
	if _, err := checkedNPMManifest(ctx, v.repo, "HEAD", updates, true); err != nil {
		return fmt.Errorf("check npm base: %w", err)
	}
	env = append(env, "NPM_TOKEN=", "NODE_AUTH_TOKEN=", "npm_config_ignore_scripts=true")
	args := []string{"npm", "install", "--package-lock-only", "--ignore-scripts", "--save-exact", "--no-audit", "--no-fund", "--"}
	for _, row := range updates {
		args = append(args, row.Package+"@"+row.Target)
	}
	if _, err := v.run(ctx, nativeCandidateCommand{name: "npm-pin", directory: "api", argv: args, environment: env}, ""); err != nil {
		return fmt.Errorf("resolve npm lock: %w", err)
	}
	if nativeUpgradeFamily("npm", updates[0].Package) != "typespec" {
		return nil
	}
	plan, err := v.plan(ctx, "HEAD", map[string]any{"ecosystem": "npm"}, []string{npmManifest}, "")
	if err != nil {
		return fmt.Errorf("plan TypeSpec generation: %w", err)
	}
	for _, command := range plan {
		command.environment = env
		if _, err := v.run(ctx, command, ""); err != nil {
			return fmt.Errorf("generate TypeSpec outputs: %w", err)
		}
	}
	vendor := nativeCandidateCommand{name: "npm-generated-vendor", argv: []string{"make", "vendor"}, directory: ".", environment: append(env, "GOWORK="+filepath.Join(v.root, "go.work"))}
	if _, err := v.run(ctx, vendor, ""); err != nil {
		return fmt.Errorf("vendor TypeSpec outputs: %w", err)
	}
	return nil
}

// Verify the publication against its base without trusting the generation checkout.
func validateNPMUpdate(ctx context.Context, repo *repository.Repo, r UpdateRequest, metadata []string) error {
	family := nativeUpgradeFamily("npm", r.Updates[0].Package)
	if family != "typespec" && r.Metadata != r.Tree {
		return fmt.Errorf("unexpected vendor changes for npm family %s", family)
	}
	if !slices.Contains(metadata, npmManifest) || !slices.Contains(metadata, npmLock) {
		return fmt.Errorf("npm update must change both %s and %s", npmManifest, npmLock)
	}
	for _, name := range metadata {
		if name == npmManifest || name == npmLock {
			continue
		}
		if family != "typespec" || nativeVendorPath(name) || path.Base(name) == "package.json" || nativeLockPath(name) {
			return fmt.Errorf("unexpected npm metadata: %s", name)
		}
	}
	if err := nativeValidateReplacementPaths(metadata, nativeInventoryGroup{Ecosystem: "npm", Family: family}); err != nil {
		return fmt.Errorf("check npm metadata: %w", err)
	}
	expected, err := checkedNPMManifest(ctx, repo, r.Base, r.Updates, true)
	if err != nil {
		return fmt.Errorf("verify npm base: %w", err)
	}
	actual, err := checkedNPMManifest(ctx, repo, r.Tree, r.Updates, false)
	if err != nil {
		return fmt.Errorf("verify npm proposal: %w", err)
	}
	if !reflect.DeepEqual(expected, actual) {
		return fmt.Errorf("unexpected changes in %s outside requested npm pins", npmManifest)
	}
	return nil
}
