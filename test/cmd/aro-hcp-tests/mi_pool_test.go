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

package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	et "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"

	"github.com/Azure/ARO-HCP/test/util/mipool"
)

type miPoolTestSpec struct {
	name   string
	label  string
	result et.Result
	// starveAtSpawn makes the pool empty for the duration of this spec's
	// BeforeSpawn allocation, then frees it again before BeforeEach runs.
	starveAtSpawn bool
	envSeen       map[string]string
}

func TestWireMIPoolHandsContainersToChildAndReleases(t *testing.T) {
	// The real RunParallel hands the child mergeEnv(os.Environ(), spec.Env),
	// so start from a parent environment without the variable.
	t.Setenv(mipool.AssignedMIContainersEnvvar, "")
	os.Unsetenv(mipool.AssignedMIContainersEnvvar)

	var mu sync.Mutex
	cleaned := []string{}

	tests := []*miPoolTestSpec{
		{name: "needs-two", label: "MIContainers:2", result: et.ResultPassed},
		{name: "needs-one-fails", label: "MIContainers:1", result: et.ResultFailed},
		{name: "needs-none", label: "MIContainers:0", result: et.ResultPassed},
		{name: "needs-one-starved", label: "MIContainers:1", result: et.ResultPassed, starveAtSpawn: true},
		{name: "needs-one-skipped", label: "MIContainers:1", result: et.ResultSkipped},
	}

	specs := et.ExtensionTestSpecs{}
	for _, tt := range tests {
		spec := &et.ExtensionTestSpec{Name: tt.name, Labels: sets.New(tt.label)}
		// The result deliberately omits Name, as the runner is not guaranteed to set it.
		spec.RunParallel = func(context.Context) *et.ExtensionTestResult {
			mu.Lock()
			defer mu.Unlock()
			tt.envSeen = map[string]string{}
			if v, ok := os.LookupEnv(mipool.AssignedMIContainersEnvvar); ok {
				tt.envSeen[mipool.AssignedMIContainersEnvvar] = v
			}
			for k, v := range spec.Env {
				tt.envSeen[k] = v
			}
			return &et.ExtensionTestResult{Result: tt.result}
		}
		specs = append(specs, spec)
	}

	pool, err := mipool.New("rg-a rg-b rg-c")
	if err != nil {
		t.Fatalf("mipool.New: %v", err)
	}

	// Hooks run in registration order, so a blocker allocated before
	// wireMIPool's BeforeSpawn and released after it makes exactly that
	// allocation fail while leaving the pool free for BeforeEach.
	const blocker = "blocker"
	for i, tt := range tests {
		if !tt.starveAtSpawn {
			continue
		}
		et.ExtensionTestSpecs{specs[i]}.AddBeforeSpawn(func(string, *et.SpawnOptions) {
			if _, err := pool.Allocate(blocker, pool.Free()); err != nil {
				t.Errorf("blocker allocation: %v", err)
			}
		})
	}
	wireMIPool(specs, pool, func(rg string) error {
		mu.Lock()
		defer mu.Unlock()
		cleaned = append(cleaned, rg)
		return nil
	}, discardLogger())
	for i, tt := range tests {
		if !tt.starveAtSpawn {
			continue
		}
		et.ExtensionTestSpecs{specs[i]}.AddBeforeSpawn(func(string, *et.SpawnOptions) {
			if err := pool.Release(blocker); err != nil {
				t.Errorf("blocker release: %v", err)
			}
		})
	}

	// Concurrency 1 keeps the container assignment deterministic.
	if _, err := specs.Run(context.Background(), et.NullResultWriter{}, 1); err == nil {
		t.Fatalf("expected the failing spec to surface as a run error")
	}

	two := strings.Fields(tests[0].envSeen[mipool.AssignedMIContainersEnvvar])
	if len(two) != 2 {
		t.Errorf("needs-two: child saw %q, want 2 containers", tests[0].envSeen[mipool.AssignedMIContainersEnvvar])
	}
	one := strings.Fields(tests[1].envSeen[mipool.AssignedMIContainersEnvvar])
	if len(one) != 1 {
		t.Errorf("needs-one-fails: child saw %q, want 1 container", tests[1].envSeen[mipool.AssignedMIContainersEnvvar])
	}
	if _, ok := tests[2].envSeen[mipool.AssignedMIContainersEnvvar]; ok {
		t.Errorf("needs-none: child must not receive %s", mipool.AssignedMIContainersEnvvar)
	}
	// A failed BeforeSpawn allocation must not be retried into the parent's
	// environment, where this and every later child would inherit it.
	if v, ok := tests[3].envSeen[mipool.AssignedMIContainersEnvvar]; ok {
		t.Errorf("needs-one-starved: child must not receive %s, got %q", mipool.AssignedMIContainersEnvvar, v)
	}
	if v, ok := os.LookupEnv(mipool.AssignedMIContainersEnvvar); ok {
		t.Errorf("parent environment still carries %s=%q after the run", mipool.AssignedMIContainersEnvvar, v)
	}
	if got := pool.Allocated("needs-one-starved"); len(got) != 0 {
		t.Errorf("needs-one-starved: still holds %v after the run", got)
	}

	skipped := strings.Fields(tests[4].envSeen[mipool.AssignedMIContainersEnvvar])
	if len(skipped) != 1 {
		t.Errorf("needs-one-skipped: child saw %q, want 1 container", tests[4].envSeen[mipool.AssignedMIContainersEnvvar])
	}

	if pool.Free() != pool.Size() {
		t.Errorf("pool has %d free of %d after run; containers were not released", pool.Free(), pool.Size())
	}
	if len(pool.Quarantined()) != 0 {
		t.Errorf("unexpected quarantined containers: %v", pool.Quarantined())
	}
	// Only a passing child is trusted to have cleaned up after itself. Every
	// other result, including a skip, goes through ReleaseWithCleanup.
	wantCleaned := slices.Concat(one, skipped)
	if !slices.Equal(cleaned, wantCleaned) {
		t.Errorf("parent cleaned %v, want the failed and skipped tests' containers %v", cleaned, wantCleaned)
	}
}

func TestWireMIPoolSingleSpecRunsInProcessWithContainers(t *testing.T) {
	t.Setenv(mipool.AssignedMIContainersEnvvar, "")
	var seen string
	spec := &et.ExtensionTestSpec{Name: "only-one", Labels: sets.New("MIContainers:1")}
	spec.Run = func(context.Context) *et.ExtensionTestResult {
		seen = os.Getenv(mipool.AssignedMIContainersEnvvar)
		return &et.ExtensionTestResult{Result: et.ResultPassed}
	}
	specs := et.ExtensionTestSpecs{spec}

	pool, err := mipool.New("rg-a rg-b")
	if err != nil {
		t.Fatalf("mipool.New: %v", err)
	}
	wireMIPool(specs, pool, func(string) error { return nil }, discardLogger())

	if _, err := specs.Run(context.Background(), et.NullResultWriter{}, 1); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := strings.Fields(seen); len(got) != 1 {
		t.Errorf("single spec saw %q, want 1 container", seen)
	}
	if v := os.Getenv(mipool.AssignedMIContainersEnvvar); v != "" {
		t.Errorf("parent environment still carries %s=%q after release", mipool.AssignedMIContainersEnvvar, v)
	}
	if pool.Free() != pool.Size() {
		t.Errorf("pool has %d free of %d after run; containers were not released", pool.Free(), pool.Size())
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

func TestWireMIPoolLogsQuarantinedContainersAfterAll(t *testing.T) {
	t.Setenv(mipool.AssignedMIContainersEnvvar, "")
	os.Unsetenv(mipool.AssignedMIContainersEnvvar)

	var held []string
	specs := et.ExtensionTestSpecs{}
	for _, name := range []string{"fails-cleanup-breaks", "after-quarantine"} {
		spec := &et.ExtensionTestSpec{Name: name, Labels: sets.New("MIContainers:2")}
		spec.RunParallel = func(context.Context) *et.ExtensionTestResult {
			held = append(held, spec.Env[mipool.AssignedMIContainersEnvvar])
			return &et.ExtensionTestResult{Result: et.ResultFailed}
		}
		specs = append(specs, spec)
	}

	pool, err := mipool.New("rg-a rg-b")
	if err != nil {
		t.Fatalf("mipool.New: %v", err)
	}
	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&out, nil))
	// The first failing test's cleanup breaks for one container, which is
	// quarantined and leaves the pool too small for the second test.
	wireMIPool(specs, pool, func(rg string) error {
		if rg == "rg-a" {
			return errors.New("ARM said no")
		}
		return nil
	}, logger)

	// Concurrency 1 keeps the ordering deterministic.
	if _, err := specs.Run(context.Background(), et.NullResultWriter{}, 1); err == nil {
		t.Fatalf("expected the failing specs to surface as a run error")
	}

	if got := pool.Quarantined(); !slices.Equal(got, []string{"rg-a"}) {
		t.Fatalf("quarantined = %v, want [rg-a]", got)
	}
	if len(held) != 2 || held[1] != "" {
		t.Fatalf("second test should have been starved by the quarantine, children saw %q", held)
	}

	logged := out.String()
	if strings.Count(logged, "MI container pool summary") != 1 {
		t.Fatalf("want exactly one summary line, got:\n%s", logged)
	}
	for _, want := range []string{"level=WARN", "size=2", "quarantinedCount=1", "allocationFailures=1", "quarantined=rg-a"} {
		if !strings.Contains(logged, want) {
			t.Errorf("summary missing %q:\n%s", want, logged)
		}
	}
	// The per-test warnings go through the same logger, with the test and
	// its containers as fields.
	for _, want := range []string{
		`msg="Failed to release MI containers" test=fails-cleanup-breaks containers="rg-a rg-b" result=failed`,
		`msg="Failed to allocate MI containers; the test will fail without them" test=after-quarantine requested=2`,
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("log missing %q:\n%s", want, logged)
		}
	}
}
