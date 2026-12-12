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
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	armauthorization "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/msi/armmsi"
)

// DefaultCleanupWorkers is the run-wide container cleanup budget: how many
// sequential chains of ARM requests a Cleaner runs at once, across every
// container it cleans. It matches slot-manager's default identity admission
// cleanup budget (--cleanup-workers=1), because ARM throttles these calls per
// subscription and principal. Raise it only with evidence that more is safe.
const DefaultCleanupWorkers = 1

// Cleaner removes residual FICs and role assignments from MI containers. It is
// the single cleanup coordinator for a run: every CleanupContainer call on the
// same Cleaner shares one worker budget, so the ARM requests in flight for
// container cleanup stay bounded however many containers are released at once.
type Cleaner struct {
	logger                *slog.Logger
	ficsClient            *armmsi.FederatedIdentityCredentialsClient
	roleAssignmentsClient *armauthorization.RoleAssignmentsClient
	subscriptionID        string
	identityNames         []string
	budget                *semaphore.Weighted
	taskTimeout           time.Duration
}

// NewCleaner returns a Cleaner that runs at most workers cleanup tasks at once
// across all of its CleanupContainer calls. identityNames lists the MSI names
// inside each container (e.g. framework.NewDefaultIdentities().ToSlice()).
// taskTimeout bounds each task once it holds a worker, so time spent queueing
// behind other containers does not count against it; zero disables it.
func NewCleaner(
	logger *slog.Logger,
	ficsClient *armmsi.FederatedIdentityCredentialsClient,
	roleAssignmentsClient *armauthorization.RoleAssignmentsClient,
	subscriptionID string,
	identityNames []string,
	workers int,
	taskTimeout time.Duration,
) *Cleaner {
	return &Cleaner{
		logger:                logger,
		ficsClient:            ficsClient,
		roleAssignmentsClient: roleAssignmentsClient,
		subscriptionID:        subscriptionID,
		identityNames:         identityNames,
		budget:                semaphore.NewWeighted(int64(max(workers, 1))),
		taskTimeout:           taskTimeout,
	}
}

// CleanupContainer removes residual FICs and role assignments from a single MI
// container resource group. Every identity's FICs and the container's role
// assignments are attempted and all errors are joined.
func (c *Cleaner) CleanupContainer(ctx context.Context, resourceGroup string) error {
	logger := c.logger.With("resourceGroup", resourceGroup)
	tasks := make([]func(context.Context) error, 0, len(c.identityNames)+1)
	for _, identity := range c.identityNames {
		tasks = append(tasks, func(ctx context.Context) error {
			if err := cleanupIdentityFICs(ctx, logger, c.ficsClient, resourceGroup, identity); err != nil {
				return fmt.Errorf("FIC cleanup: %w", err)
			}
			return nil
		})
	}
	tasks = append(tasks, func(ctx context.Context) error {
		if err := cleanupRoleAssignments(ctx, logger, c.roleAssignmentsClient, c.subscriptionID, resourceGroup); err != nil {
			return fmt.Errorf("role assignment cleanup: %w", err)
		}
		return nil
	})
	return runBudgeted(ctx, c.budget, c.taskTimeout, tasks)
}

func cleanupIdentityFICs(
	ctx context.Context,
	logger *slog.Logger,
	ficsClient *armmsi.FederatedIdentityCredentialsClient,
	resourceGroup string,
	identity string,
) error {
	var errs []error
	pager := ficsClient.NewListPager(resourceGroup, identity, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			var respErr *azcore.ResponseError
			if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
				break
			}
			errs = append(errs, fmt.Errorf("list FICs for %q: %w", identity, err))
			break
		}
		for _, fic := range page.Value {
			if _, err := ficsClient.Delete(ctx, resourceGroup, identity, *fic.Name, nil); err != nil {
				var respErr *azcore.ResponseError
				if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
					continue
				}
				errs = append(errs, fmt.Errorf("delete FIC %q on %q: %w", *fic.Name, identity, err))
			} else {
				logger.Info("Deleted residual FIC", "identity", identity, "fic", *fic.Name)
			}
		}
	}
	return errors.Join(errs...)
}

// runBudgeted runs every task, each holding one unit of budget while it runs,
// and joins their errors. budget may be shared with concurrent callers, which
// is what bounds the work across them. A worker is acquired before a task is
// started, so queued tasks hold no goroutine. A failing task does not stop the
// others, so every failure is reported. Once ctx is done no further task
// starts, and the context error is part of the result. timeout, when positive,
// bounds each task from the moment it holds a worker.
func runBudgeted(ctx context.Context, budget *semaphore.Weighted, timeout time.Duration, tasks []func(context.Context) error) error {
	var (
		group errgroup.Group
		mu    sync.Mutex
		errs  []error
	)
	for _, task := range tasks {
		// Acquire can succeed on a done ctx when a worker is free, so check first.
		if ctx.Err() != nil {
			break
		}
		if err := budget.Acquire(ctx, 1); err != nil {
			break
		}
		group.Go(func() error {
			defer budget.Release(1)
			taskCtx, cancel := ctx, context.CancelFunc(func() {})
			if timeout > 0 {
				taskCtx, cancel = context.WithTimeout(ctx, timeout)
			}
			defer cancel()
			if err := runTask(taskCtx, task); err != nil {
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
