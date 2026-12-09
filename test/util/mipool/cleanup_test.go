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

package mipool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
)

func TestScopeWithinResourceGroup(t *testing.T) {
	const container = "/subscriptions/sub/resourceGroups/aro-hcp-msi-container-dev"
	sibling := "/subscriptions/sub/resourceGroups/aro-hcp-msi-container-dev-a-00-00/providers/Microsoft.ManagedIdentity/userAssignedIdentities/service"
	child := container + "/providers/Microsoft.ManagedIdentity/userAssignedIdentities/service"

	if ScopeWithinResourceGroup(sibling, container) {
		t.Fatalf("sibling scope was selected: %s", sibling)
	}
	if !ScopeWithinResourceGroup(child, container) {
		t.Fatalf("child scope was not selected: %s", child)
	}
	if !ScopeWithinResourceGroup(strings.ToUpper(container), container) {
		t.Fatal("exact scope comparison should be case-insensitive")
	}
	if ScopeWithinResourceGroup(container, "") {
		t.Fatal("empty resource group scope should not match")
	}
}

func TestCleanupAllContainersNoContainers(t *testing.T) {
	err := CleanupAllContainers(context.Background(), nil, nil, "", nil, nil)
	if err != nil {
		t.Fatalf("expected nil error for empty containers, got: %v", err)
	}
}

func TestRunLimitedCapsInFlight(t *testing.T) {
	const workers, total = 3, 10
	var inFlight, maxInFlight, started atomic.Int32
	gate := make(chan struct{})

	tasks := make([]func(context.Context) error, total)
	for i := range tasks {
		tasks[i] = func(context.Context) error {
			started.Add(1)
			n := inFlight.Add(1)
			for {
				m := maxInFlight.Load()
				if n <= m || maxInFlight.CompareAndSwap(m, n) {
					break
				}
			}
			<-gate
			inFlight.Add(-1)
			return nil
		}
	}

	done := make(chan error, 1)
	go func() { done <- runLimited(context.Background(), workers, tasks) }()

	deadline := time.Now().Add(5 * time.Second)
	for started.Load() < workers {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d workers started", started.Load(), workers)
		}
		time.Sleep(time.Millisecond)
	}
	// Give an uncapped implementation the chance to start more.
	time.Sleep(50 * time.Millisecond)
	if got := started.Load(); got != workers {
		t.Fatalf("%d tasks started while the first %d were blocked, want %d", got, workers, workers)
	}
	close(gate)

	if err := <-done; err != nil {
		t.Fatalf("runLimited: %v", err)
	}
	if got := started.Load(); got != total {
		t.Errorf("%d of %d tasks ran", got, total)
	}
	if got := maxInFlight.Load(); got != workers {
		t.Errorf("max in flight = %d, want %d", got, workers)
	}
}

func TestRunLimitedJoinsEveryError(t *testing.T) {
	var ran atomic.Int32
	var want []error
	tasks := make([]func(context.Context) error, 0, 6)
	for i := range 6 {
		var err error
		if i%2 == 0 {
			err = fmt.Errorf("task %d failed", i)
			want = append(want, err)
		}
		tasks = append(tasks, func(context.Context) error {
			ran.Add(1)
			return err
		})
	}

	err := runLimited(context.Background(), 2, tasks)
	if got := ran.Load(); got != int32(len(tasks)) {
		t.Errorf("%d of %d tasks ran; a failure must not stop the others", got, len(tasks))
	}
	for _, w := range want {
		if !errors.Is(err, w) {
			t.Errorf("joined error %v is missing %v", err, w)
		}
	}
}

func TestRunLimitedStopsStartingAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var ran atomic.Int32
	tasks := make([]func(context.Context) error, 5)
	for i := range tasks {
		tasks[i] = func(context.Context) error {
			ran.Add(1)
			cancel()
			return nil
		}
	}

	err := runLimited(ctx, 1, tasks)
	if got := ran.Load(); got != 1 {
		t.Errorf("%d tasks ran, want only the one that cancelled", got)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v does not carry context.Canceled", err)
	}
}

func TestRunLimitedPanicBecomesError(t *testing.T) {
	reallyCrash := utilruntime.ReallyCrash
	utilruntime.ReallyCrash = false
	t.Cleanup(func() { utilruntime.ReallyCrash = reallyCrash })

	var ran atomic.Int32
	tasks := []func(context.Context) error{
		func(context.Context) error { panic("boom") },
		func(context.Context) error { ran.Add(1); return nil },
	}
	err := runLimited(context.Background(), 1, tasks)
	if err == nil || !strings.Contains(err.Error(), "cleanup task panicked: boom") {
		t.Errorf("error = %v, want the panic reported", err)
	}
	if ran.Load() != 1 {
		t.Errorf("task after the panic did not run")
	}
}
