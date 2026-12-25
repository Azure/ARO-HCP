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

package updater

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/config"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/providers"
)

type providerFunc func(context.Context, providers.CheckRequest) (providers.Result, error)

type validatedProvider struct {
	providerFunc
	providers.UpdateValidator
}

func (f providerFunc) Check(ctx context.Context, req providers.CheckRequest) (providers.Result, error) {
	return f(ctx, req)
}

func fixed(p providers.VersionProvider) ProviderFactory {
	return func(string) (providers.VersionProvider, error) {
		return p, nil
	}
}

func setup(t *testing.T) (string, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "versions.yaml"), []byte("istio: asm-1-29\naks: '1.35'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return dir, &config.Config{Components: map[string]config.ComponentConfig{
		"istio": {
			Provider: "azure-istio", Locations: []string{"all"}, ConstraintVersionPath: "aks",
			Targets: []config.Target{{FilePath: "versions.yaml", JsonPath: "istio"}},
		},
	}}
}

func eligible(_ context.Context, _ providers.CheckRequest) (providers.Result, error) {
	return providers.Result{Next: "asm-1-30", Detail: "compatible"}, nil
}

func TestCheckIsReadOnlyAndUpdateIsLocal(t *testing.T) {
	dir, cfg := setup(t)
	path := filepath.Join(dir, "versions.yaml")
	provider := validatedProvider{providerFunc: eligible, UpdateValidator: &providers.IstioProvider{}}
	if _, err := Check(context.Background(), cfg, dir, fixed(provider), nil); err != nil {
		t.Fatal(err)
	}
	current, err := config.ReadCurrentVersion(path, "istio")
	if err != nil || current != "asm-1-29" {
		t.Fatalf("check changed configuration: %q, %v", current, err)
	}
	results, err := Update(context.Background(), cfg, dir, fixed(provider), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !results[0].Updated {
		t.Fatal("successful update must report a persistent source edit")
	}
	current, err = config.ReadCurrentVersion(path, "istio")
	if err != nil || current != "asm-1-30" {
		t.Fatalf("update did not change configuration: %q, %v", current, err)
	}
}

func TestFailedDiscoveryPreservesReportAndSource(t *testing.T) {
	dir, cfg := setup(t)
	failure := errors.New("configured revision is incompatible")
	provider := providerFunc(func(context.Context, providers.CheckRequest) (providers.Result, error) {
		return providers.Result{
			Candidate:     "asm-1-30",
			Compatibility: "AKS 1.35",
			Regions:       []providers.RegionResult{{Location: "uksouth", Current: "INVALID", Candidate: "BLOCKED"}},
		}, failure
	})
	results, err := Update(context.Background(), cfg, dir, fixed(provider), nil)
	if !errors.Is(err, failure) || len(results) != 1 {
		t.Fatalf("discovery failure was lost: %+v, %v", results, err)
	}
	if len(results[0].Regions) != 1 || results[0].Candidate != "asm-1-30" || results[0].Compatibility != "AKS 1.35" || results[0].Updated {
		t.Fatalf("failure diagnostics were lost: %+v, %v", results, err)
	}
	current, err := config.ReadCurrentVersion(filepath.Join(dir, "versions.yaml"), "istio")
	if err != nil || current != "asm-1-29" {
		t.Fatalf("invalid region caused a write: %q, %v", current, err)
	}
}

func TestPauseSkipsUpdatesWithoutBlockingOtherComponents(t *testing.T) {
	dir, cfg := setup(t)
	paused := cfg.Components["istio"]
	paused.Paused = true
	paused.Locations = []string{"uksouth"}
	cfg.Components["istio"] = paused
	active := paused
	active.Paused = false
	active.Locations = []string{"all"}
	active.Targets = []config.Target{{FilePath: "other.yaml", JsonPath: "istio"}}
	cfg.Components["other"] = active
	if err := os.WriteFile(filepath.Join(dir, "other.yaml"), []byte("istio: asm-1-29\naks: '1.35'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	provider := validatedProvider{
		providerFunc: func(ctx context.Context, req providers.CheckRequest) (providers.Result, error) {
			calls++
			return eligible(ctx, req)
		},
		UpdateValidator: &providers.IstioProvider{},
	}
	results, err := Update(context.Background(), cfg, dir, fixed(provider), nil)
	if err != nil || len(results) != 2 || calls != 1 {
		t.Fatalf("paused component must bypass update validation and discovery: calls=%d, results=%+v, err=%v", calls, results, err)
	}
	if !results[0].Paused || results[0].Updated || results[0].Next != "" || results[0].Detail == "" || !results[1].Updated {
		t.Fatalf("pause must prevent only the selected component's write: %+v", results)
	}
	for file, want := range map[string]string{"versions.yaml": "asm-1-29", "other.yaml": "asm-1-30"} {
		current, err := config.ReadCurrentVersion(filepath.Join(dir, file), "istio")
		if err != nil || current != want {
			t.Fatalf("unexpected version in %s: %q, %v; want %q", file, current, err, want)
		}
	}
	results, err = Check(context.Background(), cfg, dir, fixed(provider), []string{"istio"})
	if err != nil || len(results) != 1 || calls != 2 || results[0].Paused || results[0].Next != "asm-1-30" || results[0].Updated {
		t.Fatalf("read-only diagnostics must remain available while paused: %+v, %v", results, err)
	}
	paused.Paused = false
	paused.Locations = []string{"all"}
	cfg.Components["istio"] = paused
	results, err = Update(context.Background(), cfg, dir, fixed(provider), []string{"istio"})
	if err != nil || len(results) != 1 || calls != 3 || results[0].Paused || !results[0].Updated {
		t.Fatalf("unpausing must resume normal discovery and updating: %+v, %v", results, err)
	}
}

func TestRegionalSubsetIsCheckOnly(t *testing.T) {
	dir, cfg := setup(t)
	component := cfg.Components["istio"]
	component.Locations = []string{"uksouth"}
	cfg.Components["istio"] = component
	calls := 0
	provider := validatedProvider{
		providerFunc: func(ctx context.Context, req providers.CheckRequest) (providers.Result, error) {
			calls++
			return eligible(ctx, req)
		},
		UpdateValidator: &providers.IstioProvider{},
	}
	if _, err := Check(context.Background(), cfg, dir, fixed(provider), nil); err != nil {
		t.Fatalf("regional diagnostics should remain available: %v", err)
	}
	results, err := Update(context.Background(), cfg, dir, fixed(provider), nil)
	if err == nil || !strings.Contains(err.Error(), "refusing to update a shared default") || calls != 1 {
		t.Fatalf("regional update must fail before discovery: calls=%d, results=%+v, err=%v", calls, results, err)
	}
	current, err := config.ReadCurrentVersion(filepath.Join(dir, "versions.yaml"), "istio")
	if err != nil || current != "asm-1-29" {
		t.Fatalf("regional check changed shared configuration: %q, %v", current, err)
	}
}

func TestOtherProvidersDoNotInheritIstioRegionalPolicy(t *testing.T) {
	dir, cfg := setup(t)
	component := cfg.Components["istio"]
	component.Provider = "test-provider"
	component.Locations = []string{"uksouth"}
	cfg.Components["istio"] = component
	results, err := Update(context.Background(), cfg, dir, fixed(providerFunc(eligible)), nil)
	if err != nil || !results[0].Updated {
		t.Fatalf("Istio-specific policy must not be imposed on providers without it: %+v, %v", results, err)
	}
}

func TestUnknownComponentFailsBeforeDiscovery(t *testing.T) {
	dir, cfg := setup(t)
	if _, err := Check(context.Background(), cfg, dir, fixed(nil), []string{"istio-typo"}); err == nil {
		t.Fatal("unknown component must fail")
	}
}

func TestMultipleTargetsFailWithoutChanges(t *testing.T) {
	dir, cfg := setup(t)
	component := cfg.Components["istio"]
	component.Targets = append(component.Targets, config.Target{FilePath: "versions.yaml", JsonPath: "missing"})
	cfg.Components["istio"] = component
	if _, err := Update(context.Background(), cfg, dir, fixed(providerFunc(eligible)), nil); err == nil {
		t.Fatal("unsupported multi-target component must fail before writing")
	}
	current, err := config.ReadCurrentVersion(filepath.Join(dir, "versions.yaml"), "istio")
	if err != nil || current != "asm-1-29" {
		t.Fatalf("invalid targets changed configuration: %q, %v", current, err)
	}
}

func TestWriteFailureIsReturned(t *testing.T) {
	dir, cfg := setup(t)
	provider := providerFunc(func(context.Context, providers.CheckRequest) (providers.Result, error) {
		if err := os.Remove(filepath.Join(dir, "versions.yaml")); err != nil {
			t.Fatal(err)
		}
		return providers.Result{Next: "asm-1-30"}, nil
	})
	results, err := Update(context.Background(), cfg, dir, fixed(provider), nil)
	if err == nil || results[0].Error == nil {
		t.Fatalf("write failure was swallowed: %+v, %v", results, err)
	}
}

func TestUpdateRejectsConstraintChangeDuringDiscovery(t *testing.T) {
	dir, cfg := setup(t)
	path := filepath.Join(dir, "versions.yaml")
	provider := providerFunc(func(_ context.Context, req providers.CheckRequest) (providers.Result, error) {
		if len(req.ConstraintVersions) != 1 || req.ConstraintVersions[0] != "1.35" {
			t.Fatalf("unexpected discovery constraint: %q", req.ConstraintVersions)
		}
		if err := os.WriteFile(path, []byte("istio: asm-1-29\naks: '1.36'\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return providers.Result{Next: "asm-1-30", Detail: "compatible"}, nil
	})
	results, err := Update(context.Background(), cfg, dir, fixed(provider), nil)
	if err == nil || !strings.Contains(err.Error(), "changed since discovery") {
		t.Fatalf("constraint drift must reject the write: %+v, %v", results, err)
	}
	current, readErr := config.ReadCurrentVersion(path, "istio")
	if readErr != nil || current != "asm-1-29" {
		t.Fatalf("constraint drift must not write mesh revision: %q, %v", current, readErr)
	}
}

func TestCheckMergesConfiguredConstraintVersions(t *testing.T) {
	dir, cfg := setup(t)
	istio := cfg.Components["istio"]
	istio.ConstraintVersions = []string{"1.34", "1.36"}
	cfg.Components["istio"] = istio
	var got providers.CheckRequest
	provider := providerFunc(func(_ context.Context, req providers.CheckRequest) (providers.Result, error) {
		got = req
		return providers.Result{Next: "asm-1-30", Detail: "compatible"}, nil
	})
	if _, err := Check(context.Background(), cfg, dir, fixed(provider), nil); err != nil {
		t.Fatal(err)
	}
	// The live value read from the target file leads; pinned literals follow.
	want := []string{"1.35", "1.34", "1.36"}
	if len(got.ConstraintVersions) != len(want) {
		t.Fatalf("unexpected constraints: %q", got.ConstraintVersions)
	}
	for i := range want {
		if got.ConstraintVersions[i] != want[i] {
			t.Fatalf("unexpected constraints: %q", got.ConstraintVersions)
		}
	}
}

// A pinned literal that matches the live value means the overlay it tracked
// has caught up; the stale entry must fail discovery so it gets removed.
func TestCheckFailsOnStaleConstraintEntry(t *testing.T) {
	dir, cfg := setup(t)
	istio := cfg.Components["istio"]
	istio.ConstraintVersions = []string{"1.35"}
	cfg.Components["istio"] = istio
	called := false
	provider := providerFunc(func(_ context.Context, _ providers.CheckRequest) (providers.Result, error) {
		called = true
		return providers.Result{Next: "asm-1-30"}, nil
	})
	results, err := Check(context.Background(), cfg, dir, fixed(provider), nil)
	if err == nil || results[0].Error == nil || !strings.Contains(results[0].Error.Error(), "stale constraintVersions entry") {
		t.Fatalf("entry equal to the live value must fail: %+v, %v", results, err)
	}
	if called {
		t.Fatal("stale entries must fail before discovery runs")
	}
}

// A discovery that defers the update because a region refuses the candidate
// carries its blocked state into the component result instead of looking like
// a healthy no-op.
func TestCheckCarriesBlockedDiscovery(t *testing.T) {
	dir, cfg := setup(t)
	provider := providerFunc(func(_ context.Context, _ providers.CheckRequest) (providers.Result, error) {
		return providers.Result{
			Candidate: "asm-1-31",
			Blocked:   true,
			Detail:    "update deferred: asm-1-31 is not ready in every region",
		}, nil
	})
	results, err := Check(context.Background(), cfg, dir, fixed(provider), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !results[0].Blocked || results[0].Next != "" {
		t.Fatalf("blocked discovery must carry its state: %+v", results[0])
	}
	if results[0].Detail != "update deferred: asm-1-31 is not ready in every region" {
		t.Fatalf("blocked discovery must keep its detail: %+v", results[0])
	}
	if results[0].Updated {
		t.Fatalf("a blocked discovery must not write: %+v", results[0])
	}
}

func TestCheckRequestPassesOnlyConfiguredFields(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "versions.yaml"), []byte("grafana: 10.0.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Components: map[string]config.ComponentConfig{
		"grafana": {
			Provider: "test-provider",
			Targets:  []config.Target{{FilePath: "versions.yaml", JsonPath: "grafana"}},
		},
	}}
	var got providers.CheckRequest
	provider := providerFunc(func(_ context.Context, req providers.CheckRequest) (providers.Result, error) {
		got = req
		return providers.Result{Next: "10.1.0"}, nil
	})
	if _, err := Check(context.Background(), cfg, dir, fixed(provider), nil); err != nil {
		t.Fatal(err)
	}
	if got.Current != "10.0.0" || len(got.Locations) != 0 || len(got.ConstraintVersions) != 0 {
		t.Fatalf("non-Istio components must not invent locations or constraints: %+v", got)
	}
}

// A component with several targets reads one current value: every target
// must agree, and the first target's file resolves the constraint version.
func TestCheckAgreesAcrossTargets(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "versions.yaml"), []byte("istio: asm-1-29\naks: '1.35'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "versions-dev-ci.yaml"), []byte("istio: asm-1-29\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := multiTargetConfig()
	var got providers.CheckRequest
	provider := providerFunc(func(_ context.Context, req providers.CheckRequest) (providers.Result, error) {
		got = req
		return providers.Result{Next: "asm-1-30", Detail: "compatible"}, nil
	})
	results, err := Check(context.Background(), cfg, dir, fixed(provider), nil)
	if err != nil {
		t.Fatal(err)
	}
	if results[0].Current != "asm-1-29" || got.Current != "asm-1-29" {
		t.Fatalf("targets must agree on one current value: %+v, request %+v", results[0], got)
	}
	if len(got.ConstraintVersions) != 1 || got.ConstraintVersions[0] != "1.35" {
		t.Fatalf("the first target's file must resolve the constraint: %+v", got.ConstraintVersions)
	}
}

// Disagreeing targets refuse before discovery runs or anything is written.
func TestCheckRefusesDisagreeingTargets(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "versions.yaml"), []byte("istio: asm-1-30\naks: '1.35'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "versions-dev-ci.yaml"), []byte("istio: asm-1-29\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := multiTargetConfig()
	called := false
	provider := providerFunc(func(context.Context, providers.CheckRequest) (providers.Result, error) {
		called = true
		return providers.Result{}, nil
	})
	results, err := Check(context.Background(), cfg, dir, fixed(provider), nil)
	if err == nil || !strings.Contains(err.Error(), `targets disagree: versions.yaml has "asm-1-30", versions-dev-ci.yaml has "asm-1-29"`) {
		t.Fatalf("disagreeing targets must refuse with both values named: %+v, %v", results, err)
	}
	if called {
		t.Fatal("disagreeing targets must fail before discovery runs")
	}
}

// An update writes the new version to every target, keeping the files in
// step, and the constraint is re-read from the first target's file.
func TestUpdateWritesEveryTarget(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "versions.yaml"), []byte("istio: asm-1-29\naks: '1.35'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "versions-dev-ci.yaml"), []byte("istio: asm-1-29\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := multiTargetConfig()
	provider := providerFunc(func(_ context.Context, _ providers.CheckRequest) (providers.Result, error) {
		return providers.Result{Next: "asm-1-30", Detail: "compatible"}, nil
	})
	results, err := Update(context.Background(), cfg, dir, fixed(provider), nil)
	if err != nil || !results[0].Updated {
		t.Fatalf("update must succeed: %+v, %v", results, err)
	}
	for _, name := range []string{"versions.yaml", "versions-dev-ci.yaml"} {
		value, readErr := config.ReadCurrentVersion(filepath.Join(dir, name), "istio")
		if readErr != nil || value != "asm-1-30" {
			t.Fatalf("%s istio = %q, %v; want asm-1-30 in every target", name, value, readErr)
		}
	}
}

// multiTargetConfig builds one component reading two files.
func multiTargetConfig() *config.Config {
	return &config.Config{Components: map[string]config.ComponentConfig{
		"istio": {
			Provider: "azure-istio", Locations: []string{"all"}, ConstraintVersionPath: "aks",
			Targets: []config.Target{
				{FilePath: "versions.yaml", JsonPath: "istio"},
				{FilePath: "versions-dev-ci.yaml", JsonPath: "istio"},
			},
		},
	}}
}

// TestWriteTargetsIsAllOrNothing pins that a target whose edit cannot be
// prepared leaves every target untouched, so the targets never disagree.
func TestWriteTargetsIsAllOrNothing(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.yaml")
	second := filepath.Join(dir, "second.yaml")
	if err := os.WriteFile(first, []byte("versions: \"asm-1-30\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A folded block scalar reads as asm-1-30 but cannot be edited in place.
	if err := os.WriteFile(second, []byte("versions: >-\n  asm-1-30\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	targets := []config.Target{{JsonPath: "versions", FilePath: "first.yaml"}, {JsonPath: "versions", FilePath: "second.yaml"}}
	if err := writeTargets(dir, targets, "asm-1-30", "asm-1-31"); err == nil {
		t.Fatal("writeTargets() succeeded, want the unsupported second target refused")
	}
	if got, _ := os.ReadFile(first); string(got) != "versions: \"asm-1-30\"\n" {
		t.Errorf("first target = %q, want it untouched", got)
	}
}

// TestWriteTargetsComposesEditsInOneFile pins that two targets in the same
// file both land: the second edit builds on the first instead of undoing it.
func TestWriteTargetsComposesEditsInOneFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(file, []byte("a:\n  versions: \"asm-1-30\"\nb:\n  versions: \"asm-1-30\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	targets := []config.Target{{JsonPath: "a.versions", FilePath: "config.yaml"}, {JsonPath: "b.versions", FilePath: "config.yaml"}}
	if err := writeTargets(dir, targets, "asm-1-30", "asm-1-31"); err != nil {
		t.Fatalf("writeTargets() error = %v", err)
	}
	for _, path := range []string{"a.versions", "b.versions"} {
		if got, err := config.ReadCurrentVersion(file, path); err != nil || got != "asm-1-31" {
			t.Errorf("%s = %q, err %v, want asm-1-31", path, got, err)
		}
	}
}

// TestWriteTargetsComposesRelativeAndAbsolutePaths pins that a relative and an
// absolute path to one file share a buffer, so neither edit undoes the other.
func TestWriteTargetsComposesRelativeAndAbsolutePaths(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	file := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(file, []byte("a:\n  versions: \"asm-1-30\"\nb:\n  versions: \"asm-1-30\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	targets := []config.Target{{JsonPath: "a.versions", FilePath: "config.yaml"}, {JsonPath: "b.versions", FilePath: file}}
	if err := writeTargets(".", targets, "asm-1-30", "asm-1-31"); err != nil {
		t.Fatalf("writeTargets() error = %v", err)
	}
	for _, path := range []string{"a.versions", "b.versions"} {
		if got, err := config.ReadCurrentVersion(file, path); err != nil || got != "asm-1-31" {
			t.Errorf("%s = %q, err %v, want asm-1-31", path, got, err)
		}
	}
}

// TestComponentResultEncodesErrorText pins that the JSON report carries the
// per-component error message rather than an empty object.
func TestComponentResultEncodesErrorText(t *testing.T) {
	encoded, err := json.Marshal(ComponentResult{Name: "istio", Error: errors.New("discovery failed in uksouth")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"Error":"discovery failed in uksouth"`) {
		t.Fatalf("encoded = %s, want the error message", encoded)
	}
}
