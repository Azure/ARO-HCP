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
	"time"

	et "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"

	"github.com/Azure/ARO-HCP/test/util/mipool"
)

type miPoolTestSpec struct {
	name    string
	label   string
	result  et.Result
	envSeen map[string]string
}

func TestWireMIPoolHandsContainersToChildAndReleases(t *testing.T) {
	// The real RunParallel hands the child mergeEnv(os.Environ(), spec.Env),
	// so start from a parent environment without the variable.
	t.Setenv(mipool.AssignedMIContainersEnvvar, "")
	// wireMIPool marks the process as parent-managed; restore it afterwards.
	t.Setenv(mipool.ParentManagedMIContainersEnvvar, "")
	os.Unsetenv(mipool.AssignedMIContainersEnvvar)

	var mu sync.Mutex
	cleaned := []string{}

	tests := []*miPoolTestSpec{
		{name: "needs-two", label: "MIContainers:2", result: et.ResultPassed},
		{name: "needs-one-fails", label: "MIContainers:1", result: et.ResultFailed},
		{name: "needs-none", label: "MIContainers:0", result: et.ResultPassed},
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
			for _, k := range []string{mipool.AssignedMIContainersEnvvar, mipool.ParentManagedMIContainersEnvvar} {
				if v, ok := os.LookupEnv(k); ok && v != "" {
					tt.envSeen[k] = v
				}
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

	wireMIPool(context.Background(), specs, pool, func(rg string) error {
		mu.Lock()
		defer mu.Unlock()
		cleaned = append(cleaned, rg)
		return nil
	}, nil, discardLogger())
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
	if v, ok := os.LookupEnv(mipool.AssignedMIContainersEnvvar); ok {
		t.Errorf("parent environment still carries %s=%q after the run", mipool.AssignedMIContainersEnvvar, v)
	}
	// Every child, including one whose allocation failed, must know the run is
	// parent-managed so it fails closed instead of using the file-based pool.
	for _, tt := range tests {
		if got := tt.envSeen[mipool.ParentManagedMIContainersEnvvar]; got != "true" {
			t.Errorf("%s: child saw %s=%q, want \"true\"", tt.name, mipool.ParentManagedMIContainersEnvvar, got)
		}
	}
	skipped := strings.Fields(tests[3].envSeen[mipool.AssignedMIContainersEnvvar])
	if len(skipped) != 1 {
		t.Errorf("needs-one-skipped: child saw %q, want 1 container", tests[3].envSeen[mipool.AssignedMIContainersEnvvar])
	}

	if pool.Free() != pool.Size() {
		t.Errorf("pool has %d free of %d after run; containers were not released", pool.Free(), pool.Size())
	}
	if len(pool.Quarantined()) != 0 {
		t.Errorf("unexpected quarantined containers: %v", pool.Quarantined())
	}
	// The parent cleans every container it handed out, whatever the result;
	// children leave parent-assigned containers alone.
	wantCleaned := slices.Concat(two, one, skipped)
	if !slices.Equal(cleaned, wantCleaned) {
		t.Errorf("parent cleaned %v, want every handed-out container %v", cleaned, wantCleaned)
	}
}

func TestWireMIPoolSingleSpecRunsInProcessWithContainers(t *testing.T) {
	t.Setenv(mipool.AssignedMIContainersEnvvar, "")
	// wireMIPool marks the process as parent-managed; restore it afterwards.
	t.Setenv(mipool.ParentManagedMIContainersEnvvar, "")
	var seen string
	spec := &et.ExtensionTestSpec{Name: "only-one", Labels: sets.New("MIContainers:1")}
	var parentManaged string
	spec.Run = func(context.Context) *et.ExtensionTestResult {
		seen = os.Getenv(mipool.AssignedMIContainersEnvvar)
		parentManaged = os.Getenv(mipool.ParentManagedMIContainersEnvvar)
		return &et.ExtensionTestResult{Result: et.ResultPassed}
	}
	specs := et.ExtensionTestSpecs{spec}

	pool, err := mipool.New("rg-a rg-b")
	if err != nil {
		t.Fatalf("mipool.New: %v", err)
	}
	wireMIPool(context.Background(), specs, pool, func(string) error { return nil }, nil, discardLogger())

	if _, err := specs.Run(context.Background(), et.NullResultWriter{}, 1); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := strings.Fields(seen); len(got) != 1 {
		t.Errorf("single spec saw %q, want 1 container", seen)
	}
	if parentManaged != "true" {
		t.Errorf("in-process spec saw %s=%q, want \"true\"", mipool.ParentManagedMIContainersEnvvar, parentManaged)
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
	// wireMIPool marks the process as parent-managed; restore it afterwards.
	t.Setenv(mipool.ParentManagedMIContainersEnvvar, "")
	os.Unsetenv(mipool.AssignedMIContainersEnvvar)

	var held, failures []string
	specs := et.ExtensionTestSpecs{}
	for _, name := range []string{"fails-cleanup-breaks", "after-quarantine"} {
		spec := &et.ExtensionTestSpec{Name: name, Labels: sets.New("MIContainers:2")}
		spec.RunParallel = func(context.Context) *et.ExtensionTestResult {
			held = append(held, spec.Env[mipool.AssignedMIContainersEnvvar])
			failures = append(failures, spec.Env[mipool.MIContainersAllocationErrorEnvvar])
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
	wireMIPool(context.Background(), specs, pool, func(rg string) error {
		if rg == "rg-a" {
			return errors.New("ARM said no")
		}
		return nil
	}, nil, logger)

	// Concurrency 1 keeps the ordering deterministic.
	if _, err := specs.Run(context.Background(), et.NullResultWriter{}, 1); err == nil {
		t.Fatalf("expected the failing specs to surface as a run error")
	}

	if got := pool.Quarantined(); !slices.Equal(got, []string{"rg-a"}) {
		t.Fatalf("quarantined = %v, want [rg-a]", got)
	}
	if len(held) != 2 || held[1] != "" {
		t.Fatalf("second test should have been refused by the quarantine, children saw %q", held)
	}
	if !strings.Contains(failures[1], mipool.ErrInsufficientHealthy.Error()) || !strings.Contains(failures[1], "infrastructure failure") {
		t.Fatalf("second child should be told about the infrastructure failure, saw %q", failures[1])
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
		`msg="Failed to allocate MI containers; the test will fail, as it does not fall back to the file-based pool" test=after-quarantine requested=2`,
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("log missing %q:\n%s", want, logged)
		}
	}
}

// A spec already queued for containers when another spec's cleanup quarantines
// one must fail as an infrastructure failure, not wait forever.
func TestWireMIPoolQueuedSpecFailsWhenQuarantineShrinksPool(t *testing.T) {
	t.Setenv(mipool.AssignedMIContainersEnvvar, "")
	t.Setenv(mipool.ParentManagedMIContainersEnvvar, "")
	os.Unsetenv(mipool.AssignedMIContainersEnvvar)

	var mu sync.Mutex
	var assigned, failures []string
	specs := et.ExtensionTestSpecs{}
	for _, name := range []string{"first", "second"} {
		spec := &et.ExtensionTestSpec{Name: name, Labels: sets.New("MIContainers:2")}
		spec.RunParallel = func(context.Context) *et.ExtensionTestResult {
			mu.Lock()
			assigned = append(assigned, spec.Env[mipool.AssignedMIContainersEnvvar])
			failures = append(failures, spec.Env[mipool.MIContainersAllocationErrorEnvvar])
			mu.Unlock()
			// Keep the containers long enough for the other spec to queue.
			time.Sleep(100 * time.Millisecond)
			return &et.ExtensionTestResult{Result: et.ResultPassed}
		}
		specs = append(specs, spec)
	}

	pool, err := mipool.New("rg-a rg-b")
	if err != nil {
		t.Fatalf("mipool.New: %v", err)
	}
	wireMIPool(context.Background(), specs, pool, func(rg string) error {
		if rg == "rg-a" {
			return errors.New("ARM said no")
		}
		return nil
	}, nil, discardLogger())

	// Two workers and no scheduler capacity: both specs are dispatched at once,
	// as the scheduler would after a quarantine it cannot see.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = specs.Run(context.Background(), et.NullResultWriter{}, 2)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not finish: the queued spec is waiting for capacity that cannot return")
	}

	mu.Lock()
	defer mu.Unlock()
	withContainers, refused := 0, 0
	for i := range assigned {
		switch {
		case assigned[i] != "":
			withContainers++
		case strings.Contains(failures[i], mipool.ErrInsufficientHealthy.Error()):
			refused++
		}
	}
	if withContainers != 1 || refused != 1 {
		t.Fatalf("want one spec served and one refused, got assigned=%q failures=%q", assigned, failures)
	}
}

func TestWireMIPoolWaitGivesUpAfterMaxWait(t *testing.T) {
	t.Setenv(mipool.AssignedMIContainersEnvvar, "")
	t.Setenv(mipool.ParentManagedMIContainersEnvvar, "")
	os.Unsetenv(mipool.AssignedMIContainersEnvvar)
	old := miAllocateMaxWait
	miAllocateMaxWait = 50 * time.Millisecond
	t.Cleanup(func() { miAllocateMaxWait = old })

	spec := &et.ExtensionTestSpec{Name: "waits", Labels: sets.New("MIContainers:1")}
	var failure string
	spec.RunParallel = func(context.Context) *et.ExtensionTestResult {
		failure = spec.Env[mipool.MIContainersAllocationErrorEnvvar]
		return &et.ExtensionTestResult{Result: et.ResultPassed}
	}
	other := &et.ExtensionTestSpec{Name: "other"}
	other.RunParallel = func(context.Context) *et.ExtensionTestResult {
		return &et.ExtensionTestResult{Result: et.ResultPassed}
	}
	specs := et.ExtensionTestSpecs{spec, other}

	pool, err := mipool.New("rg-a")
	if err != nil {
		t.Fatalf("mipool.New: %v", err)
	}
	if _, err := pool.Allocate("hung-holder", 1); err != nil {
		t.Fatal(err)
	}
	wireMIPool(context.Background(), specs, pool, func(string) error { return nil }, nil, discardLogger())

	if _, err := specs.Run(context.Background(), et.NullResultWriter{}, 2); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(failure, "infrastructure failure") || !strings.Contains(failure, context.DeadlineExceeded.Error()) {
		t.Fatalf("child saw %q, want an infrastructure failure from the wait timing out", failure)
	}
}

func TestWireMIPoolWaitEndsOnInterrupt(t *testing.T) {
	t.Setenv(mipool.AssignedMIContainersEnvvar, "")
	t.Setenv(mipool.ParentManagedMIContainersEnvvar, "")
	os.Unsetenv(mipool.AssignedMIContainersEnvvar)

	spec := &et.ExtensionTestSpec{Name: "waits", Labels: sets.New("MIContainers:1")}
	var failure string
	spec.RunParallel = func(context.Context) *et.ExtensionTestResult {
		failure = spec.Env[mipool.MIContainersAllocationErrorEnvvar]
		return &et.ExtensionTestResult{Result: et.ResultPassed}
	}
	other := &et.ExtensionTestSpec{Name: "other"}
	other.RunParallel = func(context.Context) *et.ExtensionTestResult {
		return &et.ExtensionTestResult{Result: et.ResultPassed}
	}
	specs := et.ExtensionTestSpecs{spec, other}

	pool, err := mipool.New("rg-a")
	if err != nil {
		t.Fatalf("mipool.New: %v", err)
	}
	if _, err := pool.Allocate("hung-holder", 1); err != nil {
		t.Fatal(err)
	}
	waitCtx, interrupt := context.WithCancel(context.Background())
	wireMIPool(waitCtx, specs, pool, func(string) error { return nil }, nil, discardLogger())

	time.AfterFunc(50*time.Millisecond, interrupt)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = specs.Run(context.Background(), et.NullResultWriter{}, 2)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("waiting spec ignored the interrupt")
	}
	if !strings.Contains(failure, context.Canceled.Error()) {
		t.Fatalf("child saw %q, want a cancelled wait", failure)
	}
}

func TestCleanupContextDeadlines(t *testing.T) {
	t.Run("successive cleanups share one drain deadline after an interrupt", func(t *testing.T) {
		const drain = 150 * time.Millisecond
		waitCtx, interrupt := context.WithCancel(context.Background())
		drainCtx := drainContext(waitCtx, drain)

		first, releaseFirst := cleanupContext(context.Background(), drainCtx, time.Minute)
		defer releaseFirst()

		interrupt()
		start := time.Now()
		select {
		case <-first.Done():
			t.Fatal("cleanup ended at the interrupt; it must survive until the drain deadline")
		case <-time.After(30 * time.Millisecond):
		}
		select {
		case <-first.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("first cleanup outlived the drain deadline")
		}

		// A later cleanup, as ReleaseWithCleanup runs them one after another,
		// must not get a fresh drain window.
		second, releaseSecond := cleanupContext(context.Background(), drainCtx, time.Minute)
		defer releaseSecond()
		select {
		case <-second.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("a cleanup started after the drain deadline got a fresh window")
		}
		if elapsed := time.Since(start); elapsed > 4*drain {
			t.Fatalf("successive cleanups took %v, want within the single %v drain window", elapsed, drain)
		}
	})

	t.Run("a cleanup started mid-drain only gets the remaining time", func(t *testing.T) {
		const drain = 200 * time.Millisecond
		waitCtx, interrupt := context.WithCancel(context.Background())
		drainCtx := drainContext(waitCtx, drain)
		interrupt()
		time.Sleep(drain / 2)

		start := time.Now()
		ctx, release := cleanupContext(context.Background(), drainCtx, time.Minute)
		defer release()
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("cleanup outlived the drain deadline")
		}
		if elapsed := time.Since(start); elapsed > drain*3/4 {
			t.Fatalf("mid-drain cleanup ran %v, want about the remaining %v", elapsed, drain/2)
		}
	})

	t.Run("ends at the per-container deadline without an interrupt", func(t *testing.T) {
		drainCtx := drainContext(context.Background(), time.Minute)
		ctx, release := cleanupContext(context.Background(), drainCtx, 50*time.Millisecond)
		defer release()
		select {
		case <-ctx.Done():
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("ctx.Err() = %v, want deadline exceeded", ctx.Err())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cleanup context has no overall deadline")
		}
	})
}

func TestWireMIPoolConsumerGuard(t *testing.T) {
	for _, tc := range []struct {
		name            string
		available       []string
		guardErr        error
		wantCleaned     []string
		wantQuarantined []string
		wantFree        int
	}{
		{
			name:        "audit returns all containers so all clean and return to free",
			available:   []string{"rg-a", "rg-b"},
			wantCleaned: []string{"rg-a", "rg-b"},
			wantFree:    2,
		},
		{
			name:            "enforce quarantines referenced container without cleaning it and frees safe container",
			available:       []string{"rg-b"},
			wantCleaned:     []string{"rg-b"},
			wantQuarantined: []string{"rg-a"},
			wantFree:        1,
		},
		{
			name:            "enforce scan error quarantines all containers without cleaning them",
			guardErr:        errors.New("consumer inventory failed"),
			wantCleaned:     nil,
			wantQuarantined: []string{"rg-a", "rg-b"},
			wantFree:        0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(mipool.AssignedMIContainersEnvvar, "")
			t.Setenv(mipool.ParentManagedMIContainersEnvvar, "")
			os.Unsetenv(mipool.AssignedMIContainersEnvvar)

			spec := &et.ExtensionTestSpec{Name: "uses-two", Labels: sets.New("MIContainers:2")}
			spec.RunParallel = func(context.Context) *et.ExtensionTestResult {
				return &et.ExtensionTestResult{Result: et.ResultPassed}
			}
			other := &et.ExtensionTestSpec{Name: "other"}
			other.RunParallel = func(context.Context) *et.ExtensionTestResult {
				return &et.ExtensionTestResult{Result: et.ResultPassed}
			}
			specs := et.ExtensionTestSpecs{spec, other}

			pool, err := mipool.New("rg-a rg-b")
			if err != nil {
				t.Fatalf("mipool.New: %v", err)
			}

			var cleaned []string
			var guardCalls int
			wireMIPool(context.Background(), specs, pool,
				func(rg string) error {
					cleaned = append(cleaned, rg)
					return nil
				},
				func(specName string, containers []string) ([]string, error) {
					guardCalls++
					if specName != "uses-two" || !slices.Equal(containers, []string{"rg-a", "rg-b"}) {
						t.Fatalf("unexpected guard input spec=%q containers=%v", specName, containers)
					}
					return tc.available, tc.guardErr
				},
				discardLogger(),
			)

			if _, err := specs.Run(context.Background(), et.NullResultWriter{}, 1); err != nil {
				t.Fatalf("specs.Run: %v", err)
			}
			if guardCalls != 1 {
				t.Fatalf("guardCalls = %d, want 1 scan per spec release", guardCalls)
			}
			if !slices.Equal(cleaned, tc.wantCleaned) {
				t.Errorf("cleaned = %v, want %v", cleaned, tc.wantCleaned)
			}
			if got := pool.Quarantined(); !slices.Equal(got, tc.wantQuarantined) {
				t.Errorf("quarantined = %v, want %v", got, tc.wantQuarantined)
			}
			if pool.Free() != tc.wantFree {
				t.Errorf("pool.Free() = %d, want %d", pool.Free(), tc.wantFree)
			}
		})
	}
}
