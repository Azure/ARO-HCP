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
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	armauthorization "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/msi/armmsi"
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

func TestRunBudgetedSharesBudgetAcrossCallers(t *testing.T) {
	const workers, callers, perCaller = 3, 2, 10
	var inFlight, maxInFlight, started atomic.Int32
	gate := make(chan struct{})

	newTasks := func() []func(context.Context) error {
		tasks := make([]func(context.Context) error, perCaller)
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
		return tasks
	}

	// Two concurrent callers, like two specs released at once, share one budget.
	budget := semaphore.NewWeighted(workers)
	done := make(chan error, callers)
	for range callers {
		tasks := newTasks()
		go func() { done <- runBudgeted(context.Background(), budget, 0, tasks) }()
	}

	deadline := time.Now().Add(5 * time.Second)
	for started.Load() < workers {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d workers started", started.Load(), workers)
		}
		time.Sleep(time.Millisecond)
	}
	// Give a per-caller budget the chance to start more.
	time.Sleep(50 * time.Millisecond)
	if got := started.Load(); got != workers {
		t.Fatalf("%d tasks started across %d callers while the first %d were blocked, want %d", got, callers, workers, workers)
	}
	close(gate)

	for range callers {
		if err := <-done; err != nil {
			t.Fatalf("runBudgeted: %v", err)
		}
	}
	if got := started.Load(); got != callers*perCaller {
		t.Errorf("%d of %d tasks ran", got, callers*perCaller)
	}
	if got := maxInFlight.Load(); got != workers {
		t.Errorf("max in flight = %d, want %d", got, workers)
	}
}

func TestRunBudgetedTimeoutStartsOnceTaskHoldsWorker(t *testing.T) {
	const timeout = 50 * time.Millisecond
	tasks := []func(context.Context) error{
		// Holds the only worker for longer than the per-task timeout.
		func(context.Context) error { time.Sleep(3 * timeout); return nil },
		// Queued behind it; must still get its full timeout once it runs.
		func(ctx context.Context) error { return ctx.Err() },
	}
	if err := runBudgeted(context.Background(), semaphore.NewWeighted(1), timeout, tasks); err != nil {
		t.Fatalf("queued task was timed out while waiting for a worker: %v", err)
	}
}

func TestRunBudgetedTimeoutReleasesWorkerToNextTask(t *testing.T) {
	const timeout = 50 * time.Millisecond
	start := time.Now()
	var secondStartedAfter time.Duration
	tasks := []func(context.Context) error{
		// Hangs until its own deadline; only the per-task timeout can end it.
		func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
				return errors.New("task was never timed out")
			}
		},
		// Needs the worker the hung task held.
		func(context.Context) error {
			secondStartedAfter = time.Since(start)
			return nil
		},
	}

	err := runBudgeted(context.Background(), semaphore.NewWeighted(1), timeout, tasks)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("runBudgeted() = %v, want the hung task's deadline error", err)
	}
	if secondStartedAfter == 0 {
		t.Fatal("the task queued behind the hung one never acquired the released worker")
	}
	if secondStartedAfter < timeout || secondStartedAfter > 4*time.Second {
		t.Fatalf("second task started after %v, want just after the %v timeout freed the worker", secondStartedAfter, timeout)
	}
}

func TestRunBudgetedJoinsEveryError(t *testing.T) {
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

	err := runBudgeted(context.Background(), semaphore.NewWeighted(2), 0, tasks)
	if got := ran.Load(); got != int32(len(tasks)) {
		t.Errorf("%d of %d tasks ran; a failure must not stop the others", got, len(tasks))
	}
	for _, w := range want {
		if !errors.Is(err, w) {
			t.Errorf("joined error %v is missing %v", err, w)
		}
	}
}

func TestRunBudgetedStopsStartingAfterCancel(t *testing.T) {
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

	err := runBudgeted(ctx, semaphore.NewWeighted(1), 0, tasks)
	if got := ran.Load(); got != 1 {
		t.Errorf("%d tasks ran, want only the one that cancelled", got)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v does not carry context.Canceled", err)
	}
}

func TestRunBudgetedPanicBecomesError(t *testing.T) {
	reallyCrash := utilruntime.ReallyCrash
	utilruntime.ReallyCrash = false
	t.Cleanup(func() { utilruntime.ReallyCrash = reallyCrash })

	var ran atomic.Int32
	tasks := []func(context.Context) error{
		func(context.Context) error { panic("boom") },
		func(context.Context) error { ran.Add(1); return nil },
	}
	err := runBudgeted(context.Background(), semaphore.NewWeighted(1), 0, tasks)
	if err == nil || !strings.Contains(err.Error(), "cleanup task panicked: boom") {
		t.Errorf("error = %v, want the panic reported", err)
	}
	if ran.Load() != 1 {
		t.Errorf("task after the panic did not run")
	}
}

// TestCleanerBoundsRequestsAcrossContainers runs the real cleanup against an
// offline SDK transport and checks that concurrent container cleanups share
// one budget: with DefaultCleanupWorkers, no two ARM requests overlap.
func TestCleanerBoundsRequestsAcrossContainers(t *testing.T) {
	var inFlight, maxInFlight, requests atomic.Int32
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		requests.Add(1)
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		// Hold the request long enough for an unbounded cleanup to overlap.
		time.Sleep(2 * time.Millisecond)
		if req.Method != http.MethodGet {
			return nil, fmt.Errorf("unexpected %s %s", req.Method, req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"value":[]}`)),
			Request:    req,
		}, nil
	})
	options := &azcorearm.ClientOptions{ClientOptions: policy.ClientOptions{Transport: transport}}
	const subscriptionID = "00000000-0000-0000-0000-000000000000"
	msiFactory, err := armmsi.NewClientFactory(subscriptionID, staticToken{}, options)
	if err != nil {
		t.Fatalf("armmsi.NewClientFactory: %v", err)
	}
	roleAssignments, err := armauthorization.NewRoleAssignmentsClient(subscriptionID, staticToken{}, options)
	if err != nil {
		t.Fatalf("armauthorization.NewRoleAssignmentsClient: %v", err)
	}
	identities := []string{"id-a", "id-b", "id-c", "id-d", "id-e"}
	cleaner := NewCleaner(slog.New(slog.DiscardHandler), msiFactory.NewFederatedIdentityCredentialsClient(), roleAssignments,
		subscriptionID, identities, DefaultCleanupWorkers, time.Minute)

	containers := []string{"rg-a", "rg-b", "rg-c"}
	errs := make(chan error, len(containers))
	for _, rg := range containers {
		go func() { errs <- cleaner.CleanupContainer(context.Background(), rg) }()
	}
	for range containers {
		if err := <-errs; err != nil {
			t.Fatalf("CleanupContainer: %v", err)
		}
	}

	// One FIC list per identity plus one role assignment list, per container.
	if got, want := requests.Load(), int32(len(containers)*(len(identities)+1)); got != want {
		t.Errorf("made %d ARM requests, want %d", got, want)
	}
	if got := maxInFlight.Load(); got != DefaultCleanupWorkers {
		t.Errorf("max ARM requests in flight across containers = %d, want %d", got, DefaultCleanupWorkers)
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

type staticToken struct{}

func (staticToken) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "offline", ExpiresOn: time.Now().Add(time.Hour)}, nil
}
