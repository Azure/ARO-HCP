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
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-logr/logr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	armauthorization "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/msi/armmsi"

	et "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"

	"github.com/Azure/ARO-HCP/test/pkg/leaseenv"
	hcpsdk "github.com/Azure/ARO-HCP/test/sdk/v20261001/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/mipool"
)

// miAllocateMaxWait bounds how long a spec waits in BeforeSpawn for other specs
// to release containers, so a hung holder becomes an infrastructure failure
// for the waiter instead of stalling it until the job deadline. It is a
// variable so tests can shorten it.
var miAllocateMaxWait = 30 * time.Minute

// registerMIPool wires the parent-side MI container allocator into the
// run-suite process. Before each child test is spawned, the containers it
// needs are allocated from the pool and handed over through
// ASSIGNED_MI_CONTAINERS; after the child exits they are returned to the pool.
//
// It is a no-op when no explicit container list is leased.
func registerMIPool(ctx context.Context, specs et.ExtensionTestSpecs) error {
	containers := strings.TrimSpace(os.Getenv(leaseenv.MSIContainers))
	if containers == "" {
		return nil
	}

	pool, err := mipool.New(containers)
	if err != nil {
		return fmt.Errorf("failed to build MI container pool from %s: %w", leaseenv.MSIContainers, err)
	}

	guardMode, err := framework.IdentityConsumerGuardMode(os.Getenv(framework.IdentityConsumerGuardEnvvar))
	if err != nil {
		return err
	}

	creds, subscriptionID, err := framework.ParentAzureAccess(ctx)
	if err != nil {
		return fmt.Errorf("failed to resolve Azure access for MI container pool: %w", err)
	}

	var hcpFactory *hcpsdk.ClientFactory
	if guardMode != "disabled" {
		hcpFactory, err = framework.ParentHCPClientFactory(creds, subscriptionID)
		if err != nil {
			return fmt.Errorf("failed to create HCP client factory for MI consumer guard: %w", err)
		}
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil)).With("component", "mipool")
	identityNames := framework.NewDefaultIdentities().ToSlice()

	// Waits for containers must end on interrupt so a waiting spec does not
	// hold a worker through the shutdown grace period. ctx cannot be used: it
	// is cancelled as soon as pool setup returns. Cleanup survives an
	// interrupt, but only for miCleanupDrainTimeout.
	waitCtx, stop := signal.NotifyContext(context.WithoutCancel(ctx), os.Interrupt, syscall.SIGTERM)

	drain := drainContext(waitCtx, miCleanupDrainTimeout)
	cleanup, err := newMIContainerCleaner(ctx, drain, logger, creds, subscriptionID, identityNames)
	if err != nil {
		stop()
		return err
	}
	filterConsumers := newMIContainerConsumerFilter(ctx, drain, logger, hcpFactory, subscriptionID, guardMode)
	specs.AddAfterAll(stop)

	wireMIPool(waitCtx, specs, pool, cleanup, filterConsumers, logger)
	return nil
}

// wireMIPool registers the allocate-before-spawn and release-after-test hooks
// for every spec that declares an MIContainers:N demand, plus an end-of-run
// summary of the pool. Allocation waits end when waitCtx is cancelled.
func wireMIPool(waitCtx context.Context, specs et.ExtensionTestSpecs, pool *mipool.Pool, cleanup func(resourceGroup string) error, filterConsumers func(specName string, containers []string) ([]string, error), logger *slog.Logger) {
	// Mark the whole run as parent-managed. RunParallel merges os.Environ()
	// into every child, and the in-process single-spec path reads it
	// directly, so a spec whose allocation fails below fails closed instead of
	// leasing from the file-based pool alongside this allocator.
	os.Setenv(mipool.ParentManagedMIContainersEnvvar, "true")

	demands := map[string]int{}
	specs.Walk(func(spec *et.ExtensionTestSpec) {
		if demand, ok := parseMIContainersLabel(spec); ok && demand > 0 {
			demands[spec.Name] = demand
		}
	})

	// The scheduler's mi-containers capacity cannot shrink when a container is
	// quarantined (OTE has no way to retire capacity), so it may dispatch a
	// spec the healthy pool cannot serve yet. Such a spec waits here for
	// releases, and fails as an infrastructure failure once its demand exceeds
	// the healthy total.
	var allocationFailures atomic.Int64
	allocate := func(name string) (env string, failure string) {
		demand := demands[name]
		if demand == 0 {
			return "", ""
		}
		allocCtx, cancel := context.WithTimeout(waitCtx, miAllocateMaxWait)
		defer cancel()
		if _, err := pool.AllocateWait(allocCtx, name, demand); err != nil {
			allocationFailures.Add(1)
			logger.Warn("Failed to allocate MI containers; the test will fail, as it does not fall back to the file-based pool",
				"test", name, "requested", demand, "error", err)
			return "", "infrastructure failure: " + err.Error()
		}
		return pool.FormatEnv(name), ""
	}

	// spawned records specs that went through BeforeSpawn, i.e. run in a child
	// process. Their containers travel only through SpawnOptions.Env; the
	// parent's own environment must never carry them, because RunParallel
	// merges os.Environ() into every child it starts.
	var spawnedMu sync.Mutex
	spawned := map[string]bool{}
	isSpawned := func(name string) bool {
		spawnedMu.Lock()
		defer spawnedMu.Unlock()
		return spawned[name]
	}

	specs.AddBeforeSpawn(func(name string, options *et.SpawnOptions) {
		spawnedMu.Lock()
		spawned[name] = true
		spawnedMu.Unlock()

		env, failure := allocate(name)
		if env == "" && failure == "" {
			return
		}
		if options.Env == nil {
			options.Env = map[string]string{}
		}
		if failure != "" {
			options.Env[mipool.MIContainersAllocationErrorEnvvar] = failure
			return
		}
		options.Env[mipool.AssignedMIContainersEnvvar] = env
	})

	// A suite that selects exactly one spec runs it in-process in the parent,
	// so BeforeSpawn never fires. In that case the parent is also the worker:
	// allocate here and hand the containers over through its own environment.
	//
	// BeforeEach also runs in the parent for spawned specs, so it must not
	// retry a failed BeforeSpawn allocation: a success here would land in
	// os.Environ() and leak into every later child.
	specs.AddBeforeEach(func(spec et.ExtensionTestSpec) {
		if os.Getenv(et.SpawnedChildEnv) == "1" || isSpawned(spec.Name) || len(pool.Allocated(spec.Name)) > 0 {
			return
		}
		env, failure := allocate(spec.Name)
		switch {
		case failure != "":
			os.Setenv(mipool.MIContainersAllocationErrorEnvvar, failure)
		case env != "":
			os.Setenv(mipool.AssignedMIContainersEnvvar, env)
		}
	})

	// Release hooks are registered per spec because the result passed to
	// AfterEach is not guaranteed to carry the test name.
	specs.Walk(func(spec *et.ExtensionTestSpec) {
		name := spec.Name
		if demands[name] == 0 {
			return
		}
		et.ExtensionTestSpecs{spec}.AddAfterEach(func(res *et.ExtensionTestResult) {
			// Undo the in-process handover so the released containers and any
			// allocation failure do not outlive the test in the parent's environment.
			if !isSpawned(name) {
				os.Unsetenv(mipool.AssignedMIContainersEnvvar)
				os.Unsetenv(mipool.MIContainersAllocationErrorEnvvar)
			}
			containers := pool.Allocated(name)
			if len(containers) == 0 {
				return
			}
			// Run the consumer guard once per spec release before any container
			// cleanup runs, so referenced containers keep their FICs and RBAC
			// and are quarantined while safe containers return to the pool.
			available := containers
			var guardErr error
			if filterConsumers != nil {
				available, guardErr = filterConsumers(name, containers)
			}
			// The parent is the only cleaner of parent-assigned containers,
			// whatever the result: children leave them alone, so every cleanup
			// shares the run-wide budget and a container whose cleanup fails is
			// quarantined instead of handed to the next spec.
			if err := pool.ReleaseWithCleanup(name, func(resourceGroup string) error {
				if guardErr != nil {
					return guardErr
				}
				if !slices.Contains(available, resourceGroup) {
					return fmt.Errorf("identity container %s is still referenced by HCP consumers", resourceGroup)
				}
				return cleanup(resourceGroup)
			}); err != nil {
				logger.Warn("Failed to release MI containers",
					"test", name, "containers", strings.Join(containers, " "), "result", res.Result, "error", err)
			}
		})
	})

	// Quarantined containers are never handed out again in this run, so they
	// shrink the pool below the scheduler's mi-containers capacity. Surface
	// them once the run is over.
	specs.AddAfterAll(func() {
		logMIPoolSummary(logger, pool, allocationFailures.Load())
	})
}

func logMIPoolSummary(logger *slog.Logger, pool *mipool.Pool, allocationFailures int64) {
	quarantined := pool.Quarantined()
	attrs := []any{
		"size", pool.Size(),
		"quarantinedCount", len(quarantined),
		"allocationFailures", allocationFailures,
	}
	if len(quarantined) == 0 && allocationFailures == 0 {
		logger.Info("MI container pool summary", attrs...)
		return
	}
	attrs = append(attrs, "quarantined", strings.Join(quarantined, " "))
	logger.Warn("MI container pool summary: containers were quarantined after failed cleanup or allocations failed; quarantined containers may still hold residual FICs or role assignments", attrs...)
}

// miCleanupTaskTimeout bounds one cleanup task (an identity's FIC list and
// deletes, or a container's role assignments) once it holds a worker, so a
// hung ARM call cannot stall the parent's AfterEach or hold the run-wide
// cleanup budget indefinitely.
const miCleanupTaskTimeout = 10 * time.Minute

// miCleanupGuardTimeout bounds one spec's teardown consumer inventory scan.
const miCleanupGuardTimeout = 10 * time.Minute

// Overall cleanup deadlines. Unlike miCleanupTaskTimeout they include time
// spent waiting for the shared worker, so an ARM outage cannot hold AfterEach
// (and the run) for hours. A container whose cleanup does not finish in time
// fails cleanup and is quarantined. They are variables so tests can shorten
// them.
var (
	// miCleanupContainerTimeout bounds one container's cleanup from its
	// start, queueing included. A container queued behind many others at the
	// default budget of one worker counts the wait, so it is generous.
	miCleanupContainerTimeout = 25 * time.Minute
	// miCleanupDrainTimeout bounds all cleanup together, from the moment the
	// run is interrupted, to stay inside the runner's 30-minute interrupt grace period.
	miCleanupDrainTimeout = 20 * time.Minute
)

// drainContext returns a context that ends drainTimeout after waitCtx (the
// run's interrupt context) is cancelled. It is created once per run, so the
// deadline is shared by every cleanup, current and future, and sequential
// cleanups cannot each take a fresh drainTimeout. If waitCtx is never
// cancelled it never ends.
func drainContext(waitCtx context.Context, drainTimeout time.Duration) context.Context {
	ctx, cancel := context.WithCancel(context.WithoutCancel(waitCtx))
	context.AfterFunc(waitCtx, func() {
		time.AfterFunc(drainTimeout, cancel)
	})
	return ctx
}

// cleanupContext returns a context for one container's cleanup. It ignores
// interruption of the run, since leftover FICs and role assignments must still
// be removed while run-suite drains in-flight tests, but ends after
// containerTimeout or when the run-wide drain context ends, whichever comes
// first. A cleanup that starts after the drain deadline ends immediately.
func cleanupContext(base, drain context.Context, containerTimeout time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(base), containerTimeout)
	stop := context.AfterFunc(drain, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// newMIContainerCleaner returns the per-container cleanup func. All calls go
// through one mipool.Cleaner, so container cleanup across the whole run shares
// a single budget of mipool.DefaultCleanupWorkers. The returned func runs from
// AfterEach hooks and is bounded by cleanupContext's deadlines.
func newMIContainerCleaner(
	ctx, drain context.Context,
	logger *slog.Logger,
	creds azcore.TokenCredential,
	subscriptionID string,
	identityNames []string,
) (func(resourceGroup string) error, error) {
	msiClientFactory, err := armmsi.NewClientFactory(subscriptionID, creds, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create MSI client factory: %w", err)
	}
	roleAssignmentsClient, err := armauthorization.NewRoleAssignmentsClient(subscriptionID, creds, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create role assignments client: %w", err)
	}
	cleaner := mipool.NewCleaner(logger, msiClientFactory.NewFederatedIdentityCredentialsClient(), roleAssignmentsClient,
		subscriptionID, identityNames, mipool.DefaultCleanupWorkers, miCleanupTaskTimeout)
	logger.Info("MI container cleanup budget", "workers", mipool.DefaultCleanupWorkers)
	return func(resourceGroup string) error {
		cleanupCtx, release := cleanupContext(ctx, drain, miCleanupContainerTimeout)
		defer release()
		return cleaner.CleanupContainer(cleanupCtx, resourceGroup)
	}, nil
}

// newMIContainerConsumerFilter returns a per-spec consumer check backed by the
// v20261001 HCP inventory when the identity consumer guard is enabled.
func newMIContainerConsumerFilter(
	ctx, drain context.Context,
	logger *slog.Logger,
	hcpFactory *hcpsdk.ClientFactory,
	subscriptionID string,
	guardMode string,
) func(specName string, containers []string) ([]string, error) {
	if guardMode == "disabled" {
		return nil
	}
	return func(specName string, containers []string) ([]string, error) {
		guardCtx, release := cleanupContext(ctx, drain, miCleanupGuardTimeout)
		defer release()
		guardCtx = logr.NewContext(guardCtx, logr.FromSlogHandler(logger.Handler()).WithValues("spec", specName))
		return framework.FilterIdentityConsumers20261001(guardCtx, hcpFactory, subscriptionID, containers, "teardown", guardMode)
	}
}
