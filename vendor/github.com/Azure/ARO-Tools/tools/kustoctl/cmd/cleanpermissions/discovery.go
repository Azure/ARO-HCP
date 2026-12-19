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

	"golang.org/x/sync/errgroup"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/kusto/armkusto/v2"
)

// fetchPermissions returns successfully fetched permissions even when other reads fail.
func fetchPermissions(ctx context.Context, clients *armkusto.ClientFactory) ([]clusterPermissions, error) {
	clusters, listErr := listClusters(ctx, clients.NewClustersClient())
	type outcome struct {
		permissions clusterPermissions
		err         error
	}
	// Workers must not block on sends while the caller waits for completion.
	outcomes := make(chan outcome, len(clusters))
	var group errgroup.Group
	group.SetLimit(clusterConcurrency)
	for _, cluster := range clusters {
		group.Go(func() error {
			permissions, err := fetchClusterPermissions(ctx, clients, cluster)
			outcomes <- outcome{permissions: permissions, err: err}
			return nil // Preserve every task error, not just errgroup's first error.
		})
	}
	errs := []error{listErr}
	if err := group.Wait(); err != nil {
		errs = append(errs, fmt.Errorf("wait for permission discovery: %w", err))
	}
	close(outcomes)

	permissions := make([]clusterPermissions, 0, len(clusters))
	for result := range outcomes {
		permissions = append(permissions, result.permissions)
		errs = append(errs, result.err)
	}
	return permissions, errors.Join(errs...)
}

func fetchClusterPermissions(ctx context.Context, clients *armkusto.ClientFactory, cluster clusterScope) (clusterPermissions, error) {
	assignments, assignmentsErr := listAssignments(ctx, clients.NewClusterPrincipalAssignmentsClient(), cluster)
	databaseClient := clients.NewDatabasesClient()
	databaseNames, databasesErr := listDatabases(ctx, databaseClient, cluster)
	var databases []databasePermissions
	errs := []error{assignmentsErr, databasesErr}
	for _, name := range databaseNames {
		principals, err := listPrincipals(ctx, databaseClient, cluster, name)
		databases = append(databases, databasePermissions{name: name, principals: principals})
		errs = append(errs, err)
	}
	return clusterPermissions{
		cluster:     cluster,
		assignments: assignments,
		databases:   databases,
	}, errors.Join(errs...)
}

func listClusters(ctx context.Context, client *armkusto.ClustersClient) ([]clusterScope, error) {
	pager := client.NewListPager(nil)
	var clusters []clusterScope
	var errs []error
	for pager.More() {
		if err := ctx.Err(); err != nil {
			return clusters, errors.Join(append(errs, err)...)
		}
		page, err := pager.NextPage(ctx)
		if err != nil {
			return clusters, errors.Join(append(errs, fmt.Errorf("list Kusto clusters: %w", err))...)
		}
		for _, cluster := range page.Value {
			id, err := arm.ParseResourceID(*cluster.ID)
			if err != nil {
				errs = append(errs, fmt.Errorf("parse cluster ID %q: %w", *cluster.ID, err))
				continue
			}
			clusters = append(clusters, clusterScope{resourceGroup: id.ResourceGroupName, name: id.Name})
		}
	}
	return clusters, errors.Join(errs...)
}

func listAssignments(ctx context.Context, client *armkusto.ClusterPrincipalAssignmentsClient, cluster clusterScope) ([]*armkusto.ClusterPrincipalAssignment, error) {
	pager := client.NewListPager(cluster.resourceGroup, cluster.name, nil)
	var assignments []*armkusto.ClusterPrincipalAssignment
	for pager.More() {
		if err := ctx.Err(); err != nil {
			return assignments, err
		}
		page, err := pager.NextPage(ctx)
		if err != nil {
			return assignments, fmt.Errorf("list cluster assignments in %s/%s: %w", cluster.resourceGroup, cluster.name, err)
		}
		assignments = append(assignments, page.Value...)
	}
	return assignments, nil
}

func listDatabases(ctx context.Context, client *armkusto.DatabasesClient, cluster clusterScope) ([]string, error) {
	pager := client.NewListByClusterPager(cluster.resourceGroup, cluster.name, nil)
	var names []string
	for pager.More() {
		if err := ctx.Err(); err != nil {
			return names, err
		}
		page, err := pager.NextPage(ctx)
		if err != nil {
			return names, fmt.Errorf("list databases in %s/%s: %w", cluster.resourceGroup, cluster.name, err)
		}
		for _, database := range page.Value {
			// ARM may return either "database" or "cluster/database".
			names = append(names, strings.TrimPrefix(*database.GetDatabase().Name, cluster.name+"/"))
		}
	}
	return names, nil
}

func listPrincipals(ctx context.Context, client *armkusto.DatabasesClient, cluster clusterScope, database string) ([]*armkusto.DatabasePrincipal, error) {
	pager := client.NewListPrincipalsPager(cluster.resourceGroup, cluster.name, database, nil)
	var principals []*armkusto.DatabasePrincipal
	for pager.More() {
		if err := ctx.Err(); err != nil {
			return principals, err
		}
		page, err := pager.NextPage(ctx)
		if err != nil {
			return principals, fmt.Errorf("list principals in %s/%s/%s: %w", cluster.resourceGroup, cluster.name, database, err)
		}
		principals = append(principals, page.Value...)
	}
	return principals, nil
}
