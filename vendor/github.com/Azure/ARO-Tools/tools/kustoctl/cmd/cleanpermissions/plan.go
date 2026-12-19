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

import "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/kusto/armkusto/v2"

type clusterScope struct {
	resourceGroup string
	name          string
}

type clusterPermissions struct {
	cluster     clusterScope
	assignments []*armkusto.ClusterPrincipalAssignment
	databases   []databasePermissions
}

type databasePermissions struct {
	name       string
	principals []*armkusto.DatabasePrincipal
}

// Returned slices are new, but their SDK objects are shared and must remain read-only.
func filterPermissions(opts *CompletedOptions, permissions []clusterPermissions) []clusterPermissions {
	var plan []clusterPermissions
	for _, cluster := range permissions {
		assignments := filterAssignments(opts, cluster.assignments)
		var databases []databasePermissions
		for _, database := range cluster.databases {
			principals := filterPrincipals(opts, database.principals)
			if len(principals) > 0 {
				databases = append(databases, databasePermissions{name: database.name, principals: principals})
			}
		}
		if len(assignments) > 0 || len(databases) > 0 {
			plan = append(plan, clusterPermissions{
				cluster:     cluster.cluster,
				assignments: assignments,
				databases:   databases,
			})
		}
	}
	return plan
}

func filterAssignments(opts *CompletedOptions, assignments []*armkusto.ClusterPrincipalAssignment) []*armkusto.ClusterPrincipalAssignment {
	var selected []*armkusto.ClusterPrincipalAssignment
	for _, assignment := range assignments {
		p := assignment.Properties
		if opts.matches(string(*p.PrincipalType), *p.PrincipalID, value(p.TenantID), value(p.TenantName), "") {
			selected = append(selected, assignment)
		}
	}
	return selected
}

func filterPrincipals(opts *CompletedOptions, principals []*armkusto.DatabasePrincipal) []*armkusto.DatabasePrincipal {
	var selected []*armkusto.DatabasePrincipal
	for _, principal := range principals {
		// DatabasePrincipal exposes its tenant ID through Fqn, not TenantID.
		if opts.matches(string(*principal.Type), value(principal.Email), "", value(principal.TenantName), value(principal.Fqn)) {
			selected = append(selected, principal)
		}
	}
	return selected
}

func countPermissions(permissions []clusterPermissions) int {
	count := 0
	for _, cluster := range permissions {
		count += len(cluster.assignments)
		for _, database := range cluster.databases {
			count += len(database.principals)
		}
	}
	return count
}

func value[T any](p *T) (v T) {
	if p != nil {
		return *p
	}
	return v
}
