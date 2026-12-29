// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"fmt"
	"path"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/model"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// Require a stable pin at or above the patched release.
func patchedVersion(version, target string) bool {
	return semver.IsValid(version) && semver.IsValid(target) && semver.Prerelease(version) == "" && semver.Compare(version, target) >= 0
}

// Check nested copies against every advisory, falling back to the patch floor for missing ranges.
func npmCopyCovered(row discovery.Update, version string) bool {
	v := "v" + version
	if len(row.AffectedRanges) == 0 || len(row.AffectedRanges) != len(row.Alerts) {
		return patchedVersion(v, "v"+row.Target)
	}
	affected, err := row.Affected(v)
	return err == nil && !affected && semver.Prerelease(v) == ""
}

// Keep each npm installation path distinct, including nested copies.
func manifestPins(name string, data []byte) (map[string]nativeResolved, error) {
	if name == npmLock {
		return nativeReadLock(string(data))
	}
	file, err := modfile.Parse(name, data, nil)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	pins := make(map[string]nativeResolved, len(file.Require))
	for _, req := range file.Require {
		pins[req.Mod.Path] = nativeResolved{Package: req.Mod.Path, Version: req.Mod.Version}
	}
	for _, replace := range file.Replace {
		pin := pins[replace.Old.Path]
		if replace.Old.Version == "" || replace.Old.Version == pin.Version {
			delete(pins, replace.Old.Path)
		}
	}
	return pins, nil
}

// Require the direct target and check every installed npm copy for affected versions.
func pinsCover(ecosystem string, row discovery.Update, pins map[string]nativeResolved) bool {
	if ecosystem == "go" {
		return patchedVersion(pins[row.Package].Version, row.Target)
	}
	direct := pins["node_modules/"+row.Package]
	if ecosystem != "npm" || direct.Package != row.Package || !patchedVersion("v"+direct.Version, "v"+row.Target) {
		return false
	}
	for _, pin := range pins {
		if pin.Package == row.Package && !npmCopyCovered(row, pin.Version) {
			return false
		}
	}
	return true
}

// Verify every requested consumer at the observed PR head before reporting coverage.
func (p *NativePublisher) updateReceipt(ctx context.Context, open []githublib.PullRequest, number int, request UpdateRequest) (githublib.Receipt, error) {
	receipt := githublib.Receipt{Number: number, Outcome: "busy"}
	if request.Ecosystem == "docker" {
		receipt.Outcome = "existing"
		return receipt, nil
	}
	for _, pr := range open {
		if pr.Number != number || !repository.IsCommit(pr.HeadSHA) {
			continue
		}
		for _, row := range request.Updates {
			for _, consumer := range row.Consumers {
				if consumer.Indirect && len(row.Alerts) == 0 {
					continue
				}
				text, err := p.nativePublicationContent(ctx, pr.HeadSHA, consumer.Manifest)
				if err != nil {
					return receipt, fmt.Errorf("read #%d %s: %w", number, consumer.Manifest, err)
				}
				pins, err := manifestPins(consumer.Manifest, []byte(text))
				if err != nil {
					return receipt, fmt.Errorf("read pins for #%d: %w", number, err)
				}
				if !pinsCover(request.Ecosystem, row, pins) {
					return receipt, nil
				}
			}
		}
		receipt.Outcome = "existing"
		break
	}
	return receipt, nil
}

// Compare generated manifests against the pinned base, including resolver-selected dependencies.
func (r UpdateRequest) changedPins(ctx context.Context, repo *repository.Repo, paths []string) ([]discovery.Update, error) {
	rows := []discovery.Update{}
	for _, name := range paths {
		manifest := r.Ecosystem == "go" && path.Base(name) == "go.mod" || r.Ecosystem == "npm" && (name == npmLock || path.Base(name) == "package.json" || lockfileNames[path.Base(name)])
		if nativeVendorPath(name) || !manifest {
			continue
		}
		var versions [2]map[string]nativeResolved
		for i, ref := range []string{r.Base, r.Tree} {
			data, err := repo.NativeGit(ctx, nil, "", "show", ref+":"+name)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", name, err)
			}
			versions[i], err = manifestPins(name, data)
			if err != nil {
				return nil, fmt.Errorf("compare %s: %w", name, err)
			}
		}
		for i, pins := range versions {
			for location, pin := range pins {
				other := versions[1-i][location]
				if pin.Package == other.Package && (i == 1 || pin.Version == other.Version) {
					continue
				}
				rows = append(rows, discovery.Update{Package: pin.Package, Status: model.VersionOutdated, Consumers: []discovery.Consumer{{Manifest: name}}})
			}
		}
	}
	return rows, nil
}
