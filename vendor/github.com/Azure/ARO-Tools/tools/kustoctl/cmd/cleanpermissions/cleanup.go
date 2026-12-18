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

package cleanpermissions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sync/errgroup"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/kusto/armkusto/v2"
)

const clusterConcurrency = 8

func (o *CompletedOptions) execute(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	o.logger.Info("Sweeping Kusto permissions", "subscription", o.SubscriptionID, "execute", o.Execute,
		"includeTypes", o.IncludeTypes, "emailDomain", o.EmailDomain, "tenantID", o.TenantID, "tenantName", o.TenantName)

	permissions, fetchErr := fetchPermissions(ctx, o.clients)
	if fetchErr != nil {
		o.logger.Error(fetchErr, "Permission cleanup failed during discovery")
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(fetchErr, err)
	}
	plan := filterPermissions(o, permissions)

	type outcome struct {
		removed int
		err     error
	}
	// Workers must not block on sends while the caller waits for completion.
	outcomes := make(chan outcome, len(plan))
	var group errgroup.Group
	group.SetLimit(clusterConcurrency)
	for _, cluster := range plan {
		group.Go(func() error {
			removed, err := applyClusterPlan(ctx, o.logger, o.clients, cluster, o.Execute)
			outcomes <- outcome{removed: removed, err: err}
			return nil // Preserve every task error, not just errgroup's first error.
		})
	}
	errs := []error{fetchErr}
	if err := group.Wait(); err != nil {
		errs = append(errs, fmt.Errorf("wait for permission deletion: %w", err))
	}
	close(outcomes)

	removed := 0
	for result := range outcomes {
		removed += result.removed
		if result.err != nil {
			o.logger.Error(result.err, "Permission cleanup failed during deletion")
			errs = append(errs, result.err)
		}
	}
	o.logger.Info("Kusto permission sweep complete", "execute", o.Execute, "matched", countPermissions(plan), "removed", removed)
	return errors.Join(append(errs, ctx.Err())...)
}

// Assignment deletion must finish before the next mutation on the same cluster.
func applyClusterPlan(ctx context.Context, logger logr.Logger, clients *armkusto.ClientFactory, plan clusterPermissions, execute bool) (int, error) {
	clusterLogger := logger.WithValues("resourceGroup", plan.cluster.resourceGroup, "cluster", plan.cluster.name)
	assignmentsClient := clients.NewClusterPrincipalAssignmentsClient()
	databasesClient := clients.NewDatabasesClient()
	removed := 0
	var errs []error
	for _, assignment := range plan.assignments {
		if err := ctx.Err(); err != nil {
			return removed, errors.Join(append(errs, err)...)
		}
		p := assignment.Properties
		name := strings.TrimPrefix(*assignment.Name, plan.cluster.name+"/")
		principalLogger := clusterLogger.WithValues("assignment", name, "role", *p.Role, "type", *p.PrincipalType, "principal", *p.PrincipalID)
		if !execute {
			principalLogger.Info("Would remove cluster principal assignment")
			continue
		}
		if completionUnknown, err := deleteAssignment(ctx, assignmentsClient, plan.cluster, name); err != nil {
			errs = append(errs, err)
			if completionUnknown {
				return removed, errors.Join(errs...)
			}
			continue
		}
		removed++
		principalLogger.Info("Removed cluster principal assignment")
	}
	for _, database := range plan.databases {
		for _, principal := range database.principals {
			if err := ctx.Err(); err != nil {
				return removed, errors.Join(append(errs, err)...)
			}
			principalLogger := clusterLogger.WithValues("database", database.name, "principal", *principal.Name,
				"role", *principal.Role, "type", *principal.Type, "email", value(principal.Email), "fqn", value(principal.Fqn))
			if !execute {
				principalLogger.Info("Would remove database principal")
				continue
			}
			if err := deletePrincipal(ctx, databasesClient, plan.cluster, database.name, principal); err != nil {
				errs = append(errs, err)
				continue
			}
			removed++
			principalLogger.Info("Removed database principal")
		}
	}
	return removed, errors.Join(errs...)
}

func deleteAssignment(ctx context.Context, client *armkusto.ClusterPrincipalAssignmentsClient, cluster clusterScope, name string) (completionUnknown bool, err error) {
	poller, err := client.BeginDelete(ctx, cluster.resourceGroup, cluster.name, name, nil)
	if err != nil {
		return true, fmt.Errorf("remove cluster assignment %s/%s/%s: %w", cluster.resourceGroup, cluster.name, name, err)
	}
	if _, err := poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: 5 * time.Second}); err != nil {
		return !poller.Done(), fmt.Errorf("wait for removal of cluster assignment %s/%s/%s: %w", cluster.resourceGroup, cluster.name, name, err)
	}
	return false, nil
}

func deletePrincipal(ctx context.Context, client *armkusto.DatabasesClient, cluster clusterScope, database string, principal *armkusto.DatabasePrincipal) error {
	// removePrincipals includes grants with no ARM principal-assignment resource.
	_, err := client.RemovePrincipals(ctx, cluster.resourceGroup, cluster.name, database,
		armkusto.DatabasePrincipalListRequest{Value: []*armkusto.DatabasePrincipal{principal}}, nil)
	if err != nil {
		return fmt.Errorf("remove database principal %q (%s) in %s/%s/%s: %w",
			*principal.Name, *principal.Role, cluster.resourceGroup, cluster.name, database, err)
	}
	return nil
}
