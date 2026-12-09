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
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	armauthorization "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/msi/armmsi"
)

// Concurrency caps for the cleanup fan-out. The worst case for ARM calls in
// flight is their product. They are a conservative starting point, not a
// measured ARM limit.
const (
	// sweepContainerWorkers caps how many containers CleanupAllContainers
	// sweeps at once.
	sweepContainerWorkers = 4
	// ficIdentityWorkers caps how many identities of one container
	// cleanupFICs lists and cleans at once. CleanupContainer is shared with the
	// per-test release path, so this also bounds each post-failure cleanup.
	ficIdentityWorkers = 4
)

// CleanupContainer removes residual FICs and role assignments from a single
// MI container resource group. It is used both at startup (sweep all
// containers) and after a child process exits (per-container cleanup).
// identityNames is the list of well-known MSI role names inside the container
// (e.g. from framework.NewDefaultIdentities().ToSlice()).
func CleanupContainer(
	ctx context.Context,
	logger *slog.Logger,
	ficsClient *armmsi.FederatedIdentityCredentialsClient,
	roleAssignmentsClient *armauthorization.RoleAssignmentsClient,
	subscriptionID string,
	resourceGroup string,
	identityNames []string,
) error {
	var errs []error

	if err := cleanupFICs(ctx, logger, ficsClient, resourceGroup, identityNames); err != nil {
		errs = append(errs, fmt.Errorf("FIC cleanup: %w", err))
	}

	if err := cleanupRoleAssignments(ctx, logger, roleAssignmentsClient, subscriptionID, resourceGroup); err != nil {
		errs = append(errs, fmt.Errorf("role assignment cleanup: %w", err))
	}

	return errors.Join(errs...)
}

// CleanupAllContainers runs CleanupContainer on every container in the pool.
// It is intended to be called once at binary start to sanitize residual Azure
// state from prior crashed runs.
func CleanupAllContainers(
	ctx context.Context,
	logger *slog.Logger,
	creds azcore.TokenCredential,
	subscriptionID string,
	containers []string,
	identityNames []string,
) error {
	if len(containers) == 0 {
		return nil
	}

	msiClientFactory, err := armmsi.NewClientFactory(subscriptionID, creds, nil)
	if err != nil {
		return fmt.Errorf("failed to create MSI client factory: %w", err)
	}
	ficsClient := msiClientFactory.NewFederatedIdentityCredentialsClient()

	roleAssignmentsClient, err := armauthorization.NewRoleAssignmentsClient(subscriptionID, creds, nil)
	if err != nil {
		return fmt.Errorf("failed to create role assignments client: %w", err)
	}

	logger.Info("Starting startup reconciliation sweep",
		"containers", len(containers),
		"containerWorkers", sweepContainerWorkers,
		"identityWorkersPerContainer", ficIdentityWorkers,
	)

	tasks := make([]func(context.Context) error, 0, len(containers))
	for _, rg := range containers {
		tasks = append(tasks, func(ctx context.Context) error {
			containerLogger := logger.With("resourceGroup", rg)
			containerLogger.Info("Sweeping container for residual state")
			if err := CleanupContainer(ctx, containerLogger, ficsClient, roleAssignmentsClient, subscriptionID, rg, identityNames); err != nil {
				return fmt.Errorf("container %s: %w", rg, err)
			}
			return nil
		})
	}

	if err := runLimited(ctx, sweepContainerWorkers, tasks); err != nil {
		return fmt.Errorf("startup reconciliation sweep: %w", err)
	}

	logger.Info("Startup reconciliation sweep complete", "containers", len(containers))
	return nil
}

func cleanupFICs(
	ctx context.Context,
	logger *slog.Logger,
	ficsClient *armmsi.FederatedIdentityCredentialsClient,
	resourceGroup string,
	identityNames []string,
) error {
	tasks := make([]func(context.Context) error, 0, len(identityNames))
	for _, identity := range identityNames {
		tasks = append(tasks, func(ctx context.Context) error {
			var identityErrs []error
			pager := ficsClient.NewListPager(resourceGroup, identity, nil)
			for pager.More() {
				page, err := pager.NextPage(ctx)
				if err != nil {
					var respErr *azcore.ResponseError
					if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
						break
					}
					identityErrs = append(identityErrs, fmt.Errorf("list FICs for %q: %w", identity, err))
					break
				}
				for _, fic := range page.Value {
					if _, err := ficsClient.Delete(ctx, resourceGroup, identity, *fic.Name, nil); err != nil {
						var respErr *azcore.ResponseError
						if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
							continue
						}
						identityErrs = append(identityErrs, fmt.Errorf("delete FIC %q on %q: %w", *fic.Name, identity, err))
					} else {
						logger.Info("Deleted residual FIC", "identity", identity, "fic", *fic.Name)
					}
				}
			}
			return errors.Join(identityErrs...)
		})
	}

	return runLimited(ctx, ficIdentityWorkers, tasks)
}

// runLimited runs every task with at most workers running at once and joins
// their errors. A failing task does not stop the others, so every failure is
// reported. Once ctx is done no further task starts, and the context error is
// part of the result. Joined error order is unspecified when workers > 1.
func runLimited(ctx context.Context, workers int, tasks []func(context.Context) error) error {
	var (
		group errgroup.Group
		mu    sync.Mutex
		errs  []error
	)
	group.SetLimit(max(workers, 1))
	for _, task := range tasks {
		if ctx.Err() != nil {
			break
		}
		group.Go(func() error {
			// Go blocks while all workers are busy, so ctx may be done by the time we run.
			if ctx.Err() != nil {
				return nil
			}
			if err := runTask(ctx, task); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
			// Never return err: errgroup would otherwise record only the
			// first one, and the remaining tasks must still run.
			return nil
		})
	}
	_ = group.Wait()
	errs = append(errs, ctx.Err())
	return errors.Join(errs...)
}

func runTask(ctx context.Context, task func(context.Context) error) (err error) {
	// Turn a panic into a task error when ReallyCrash is false, without
	// bypassing the process crash policy when it is true.
	defer utilruntime.HandleCrash(func(value interface{}) {
		err = fmt.Errorf("cleanup task panicked: %v", value)
	})
	return task(ctx)
}

// ScopeWithinResourceGroup reports whether assignmentScope is the resource
// group scope itself or a child scope under it. Comparison is case-insensitive.
// A sibling resource group whose name only extends the container name does
// not match: "rg-dev-a" is not inside "rg-dev".
func ScopeWithinResourceGroup(assignmentScope, resourceGroupScope string) bool {
	assignment := strings.ToLower(assignmentScope)
	base := strings.ToLower(resourceGroupScope)
	if base == "" {
		return false
	}
	return assignment == base || strings.HasPrefix(assignment, base+"/")
}

func roleAssignmentInResourceGroup(ra *armauthorization.RoleAssignment, resourceGroupScope string) bool {
	if ra == nil || ra.Properties == nil || ra.Properties.Scope == nil || ra.Name == nil || ra.ID == nil {
		return false
	}
	return ScopeWithinResourceGroup(*ra.Properties.Scope, resourceGroupScope)
}

func cleanupRoleAssignments(
	ctx context.Context,
	logger *slog.Logger,
	client *armauthorization.RoleAssignmentsClient,
	subscriptionID string,
	resourceGroup string,
) error {
	scope := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s", subscriptionID, resourceGroup)

	var toDelete []*armauthorization.RoleAssignment
	pager := client.NewListForResourceGroupPager(resourceGroup, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("list role assignments for %s: %w", resourceGroup, err)
		}
		for _, ra := range page.Value {
			if !roleAssignmentInResourceGroup(ra, scope) {
				continue
			}
			toDelete = append(toDelete, ra)
		}
	}

	if len(toDelete) == 0 {
		return nil
	}

	logger.Info("Deleting residual role assignments", "count", len(toDelete))

	var errs []error
	for _, ra := range toDelete {
		if _, err := client.Delete(ctx, *ra.Properties.Scope, *ra.Name, nil); err != nil {
			var respErr *azcore.ResponseError
			if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
				continue
			}
			errs = append(errs, fmt.Errorf("delete role assignment %s: %w", *ra.ID, err))
		} else {
			logger.Info("Deleted residual role assignment", "assignmentID", *ra.ID)
		}
	}

	return errors.Join(errs...)
}
