// Copyright 2025 Microsoft Corporation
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

package kusto

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Azure/ARO-HCP/tooling/hcpctl/internal/testutil"
)

type queryFixture struct {
	Name      string `json:"name"`
	Database  string `json:"database"`
	Unlimited bool   `json:"unlimited"`
	KQL       string `json:"kql"`
}

func queryToFixture(q Query) queryFixture {
	return queryFixture{
		Name:      q.GetName(),
		Database:  q.GetDatabase(),
		Unlimited: q.IsUnlimited(),
		KQL:       q.GetQuery().String(),
	}
}

func baseOptions() QueryOptions {
	opts := NewQueryOptions()
	opts.SubscriptionId = "test-sub"
	opts.ResourceGroupName = "test-rg"
	opts.InfraClusterName = "test-cluster"
	opts.TimestampMin = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	opts.TimestampMax = time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	opts.Limit = 100
	return opts
}

func TestInfraKubernetesEvents(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetBuiltinQueryDefinition("kubernetesEvents")
	require.NoError(t, err)
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestInfraKubernetesEvents_NoTruncation(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := NewQueryOptions()
	opts.InfraClusterName = "test-cluster"
	opts.Limit = -1
	def, err := f.GetBuiltinQueryDefinition("kubernetesEvents")
	require.NoError(t, err)
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestKubernetesEventsSvc(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetBuiltinQueryDefinition("kubernetesEventsSvc")
	require.NoError(t, err)
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestKubernetesEventsMgmt(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := NewQueryOptions()
	opts.InfraClusterName = "test-cluster"
	opts.Limit = 50
	def, err := f.GetBuiltinQueryDefinition("kubernetesEventsMgmt")
	require.NoError(t, err)
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts,
		WithHCPNamespacePrefix("ocm-arohcp"),
		WithClusterIds([]string{"cid1", "cid2"}),
	))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestInfraSystemdLogs(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetBuiltinQueryDefinition("systemdLogs")
	require.NoError(t, err)
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestInfraServiceLogs(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetBuiltinQueryDefinition("infraServiceLogs")
	require.NoError(t, err)
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithTable("containerLogs")))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestServiceLogs(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := NewQueryOptions()
	opts.SubscriptionId = "sub"
	opts.ResourceGroupName = "rg"
	opts.Limit = 10
	def, err := f.GetBuiltinQueryDefinition("serviceLogs")
	require.NoError(t, err)
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts,
		WithTable("containerLogs"),
		WithClusterIds([]string{"cid1"}),
	))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestServiceLogs_NoClusterIds(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := NewQueryOptions()
	opts.SubscriptionId = "sub"
	opts.ResourceGroupName = "rg"
	opts.Limit = 10
	def, err := f.GetBuiltinQueryDefinition("serviceLogs")
	require.NoError(t, err)
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithTable("containerLogs")))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestARMServiceLogsIgnoreClusterServiceIDs(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	def, err := f.GetBuiltinQueryDefinition("serviceLogs")
	require.NoError(t, err)
	for _, table := range []string{"backendLogs", "frontendLogs", "kubeApplierLogs", "fleetLogs"} {
		t.Run(table, func(t *testing.T) {
			queries, err := f.Build(*def, NewTemplateDataFromOptions(baseOptions(),
				WithTable(table), WithClusterIds([]string{"cs-cluster-id"}),
			))
			require.NoError(t, err)
			require.Len(t, queries, 1)
			text := queries[0].GetQuery().String()
			assert.NotContains(t, text, "cs-cluster-id", "CS IDs must be ignored even if supplied to the template")
			assert.NotContains(t, text, "clustersServiceLogs", "ARM services must not resolve CS IDs")
			assert.Contains(t, text, "| where log has '/subscriptions/test-sub/resourceGroups/test-rg'")
			testutil.CompareWithFixture(t, queryToFixture(queries[0]))
		})
	}
}

func TestOperationIdsQuery(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	def, err := f.GetBuiltinQueryDefinition("operationIds")
	require.NoError(t, err)
	for _, scoped := range []bool{false, true} {
		t.Run(fmt.Sprintf("clusterScoped_%t", scoped), func(t *testing.T) {
			data := NewTemplateDataFromOptions(baseOptions())
			if scoped {
				WithClusterIds([]string{"cid1", "cid2"})(&data)
			}
			queries, err := f.Build(*def, data)
			require.NoError(t, err)
			require.Len(t, queries, 1)
			testutil.CompareWithFixture(t, queryToFixture(queries[0]))
		})
	}
}

func TestBuildTimeWindows(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	def, err := f.GetCustomQueryDefinition("backendControllerConditions")
	require.NoError(t, err)
	start := time.Date(2026, 9, 25, 12, 34, 15, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		duration time.Duration
		count    int
	}{
		{"reported interval", 58*time.Minute + 50*time.Second, 12},
		{"exact multiple", 10 * time.Minute, 2},
		{"one window", 5 * time.Minute, 1},
		{"single timestamp", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			end := start.Add(tc.duration)
			queries, err := f.BuildTimeWindows(*def, NewTemplateDataFromOptions(baseOptions()), start, end, 5*time.Minute)
			require.NoError(t, err)
			require.Len(t, queries, 1)
			windows := queries
			if sequence, ok := queries[0].(*TimeWindowQuery); ok {
				windows = sequence.Windows
			}
			require.Len(t, windows, tc.count)
			next := start
			for i, query := range windows {
				assert.Equal(t, "backendControllerConditions", query.GetName())
				bounds := regexp.MustCompile(`datetime\(([^)]+)\)`).FindAllStringSubmatch(query.GetQuery().String(), -1)
				require.Len(t, bounds, 2)
				minTime, err := time.Parse(time.RFC3339Nano, bounds[0][1])
				require.NoError(t, err)
				maxTime, err := time.Parse(time.RFC3339Nano, bounds[1][1])
				require.NoError(t, err)
				assert.True(t, minTime.Equal(next), "window %d must start immediately after the preceding inclusive end", i)
				assert.LessOrEqual(t, maxTime.Sub(minTime), 5*time.Minute)
				next = maxTime.Add(100 * time.Nanosecond)
			}
			assert.True(t, next.Equal(end.Add(100*time.Nanosecond)), "last window must include the requested end")
		})
	}
	_, err = f.BuildTimeWindows(*def, NewTemplateDataFromOptions(baseOptions()), start, start, 0)
	require.Error(t, err)
	_, err = f.BuildTimeWindows(*def, NewTemplateDataFromOptions(baseOptions()), start, start.Add(-time.Second), time.Minute)
	require.Error(t, err)
}

func TestFrontendQueriesWithOperationIds(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	for _, name := range []string{"serviceLogs", "debugQueries", "detailedServiceLogs"} {
		t.Run(name, func(t *testing.T) {
			var def *QueryDefinition
			var err error
			if name == "serviceLogs" {
				def, err = f.GetBuiltinQueryDefinition(name)
			} else {
				def, err = f.GetCustomQueryDefinition(name)
			}
			require.NoError(t, err)
			queries, err := f.Build(*def, NewTemplateDataFromOptions(baseOptions(),
				WithTable("frontendLogs"),
				WithOperationIds([]string{"773f5d4a-cd7a-4e25-ac56-58130cbed2d2", "operation'quoted"}),
			))
			require.NoError(t, err)
			testutil.CompareWithFixture(t, queryToFixture(queries[0]))
		})
	}
}

func TestVersionRolloutQueries(t *testing.T) {
	for _, name := range []string{"versionRolloutLogs", "versionRolloutSnapshots"} {
		for _, limit := range []int{100, -1} {
			t.Run(fmt.Sprintf("%s/limit%d", name, limit), func(t *testing.T) {
				f, err := NewQueryFactory()
				require.NoError(t, err)
				opts := baseOptions()
				opts.Limit = limit
				def, err := f.GetCustomQueryDefinition(name)
				require.NoError(t, err)
				require.NotNil(t, def)
				require.True(t, def.IncludeInMustGather, "rollout diagnostics must be collected by default")
				queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"svc-cluster-1", "mgmt-cluster-1"})))
				require.NoError(t, err)
				require.Len(t, queries, 1)
				testutil.CompareWithFixture(t, queryToFixture(queries[0]))
			})
		}
	}
}

func TestHostedControlPlaneLogs(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := NewQueryOptions()
	opts.Limit = 100
	def, err := f.GetBuiltinQueryDefinition("hostedControlPlaneLogs")
	require.NoError(t, err)
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterId("cid1")))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroBackups(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetCustomQueryDefinition("veleroBackups")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroBackups custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroBackups_NoTruncation(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	opts.Limit = -1
	def, err := f.GetCustomQueryDefinition("veleroBackups")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroBackups custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroHcpLogs(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetCustomQueryDefinition("veleroHcpLogs")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroHcpLogs custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroHcpLogs_NoTruncation(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	opts.Limit = -1
	def, err := f.GetCustomQueryDefinition("veleroHcpLogs")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroHcpLogs custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroServerLogs(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetCustomQueryDefinition("veleroServerLogs")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroServerLogs custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroServerLogs_NoTruncation(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	opts.Limit = -1
	def, err := f.GetCustomQueryDefinition("veleroServerLogs")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroServerLogs custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroSchedules(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetCustomQueryDefinition("veleroSchedules")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroSchedules custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroSchedules_NoTruncation(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	opts.Limit = -1
	def, err := f.GetCustomQueryDefinition("veleroSchedules")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroSchedules custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroDataUploads(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetCustomQueryDefinition("veleroDataUploads")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroDataUploads custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroDataUploads_NoTruncation(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	opts.Limit = -1
	def, err := f.GetCustomQueryDefinition("veleroDataUploads")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroDataUploads custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroDeleteBackupRequests(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetCustomQueryDefinition("veleroDeleteBackupRequests")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroDeleteBackupRequests custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroDeleteBackupRequests_NoTruncation(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	opts.Limit = -1
	def, err := f.GetCustomQueryDefinition("veleroDeleteBackupRequests")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroDeleteBackupRequests custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroBackupStorageLocations(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetCustomQueryDefinition("veleroBackupStorageLocations")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroBackupStorageLocations custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroBackupStorageLocations_NoTruncation(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	opts.Limit = -1
	def, err := f.GetCustomQueryDefinition("veleroBackupStorageLocations")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroBackupStorageLocations custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroVolumeSnapshotLocations(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetCustomQueryDefinition("veleroVolumeSnapshotLocations")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroVolumeSnapshotLocations custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestVeleroVolumeSnapshotLocations_NoTruncation(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	opts.Limit = -1
	def, err := f.GetCustomQueryDefinition("veleroVolumeSnapshotLocations")
	require.NoError(t, err)
	require.NotNil(t, def, "veleroVolumeSnapshotLocations custom query not found")
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithClusterNames([]string{"mgmt-cluster-1", "mgmt-cluster-2"})))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestClusterIdQuery(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetBuiltinQueryDefinition("clusterId")
	require.NoError(t, err)
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestClusterNamesQuery(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetBuiltinQueryDefinition("clusterNamesSvc")
	require.NoError(t, err)
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestClusterIdByNameQuery(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetBuiltinQueryDefinition("clusterIdByName")
	require.NoError(t, err)
	queries, err := f.Build(*def, NewTemplateDataFromOptions(opts, WithFilterClusterName("test-hcp")))
	require.NoError(t, err)
	require.Len(t, queries, 1)

	testutil.CompareWithFixture(t, queryToFixture(queries[0]))
}

func TestBuildMerged_SingleTemplate(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := baseOptions()
	def, err := f.GetBuiltinQueryDefinition("kubernetesEvents")
	require.NoError(t, err)
	q, err := f.BuildMerged(*def, NewTemplateDataFromOptions(opts))
	require.NoError(t, err)

	testutil.CompareWithFixture(t, queryToFixture(q))
}

func TestBuildMerged_MultipleChildren(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	opts := NewQueryOptions()
	opts.ResourceGroupName = "test-rg"
	opts.TimestampMin = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	opts.TimestampMax = time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	opts.Limit = -1

	var detailedDef *QueryDefinition
	for _, def := range f.customQueryDefinitions {
		if def.Name == "detailedServiceLogs" {
			detailedDef = &def
			break
		}
	}
	require.NotEmpty(t, detailedDef.Name, "detailedServiceLogs custom query not found")
	require.NotEmpty(t, detailedDef.Children, "detailedServiceLogs should have children")

	q, err := f.BuildMerged(*detailedDef, NewTemplateDataFromOptions(opts))
	require.NoError(t, err)

	testutil.CompareWithFixture(t, queryToFixture(q))
}

func TestOrchestrationSummaryAndWindows(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	parent, err := f.GetCustomQueryDefinition("detailedServiceLogs")
	require.NoError(t, err)
	def := *parent
	def.Name = parent.Children[2].Name
	def.TemplatePath = parent.Children[2].TemplatePath
	def.Children = nil
	require.Equal(t, "detailedInfraOrchestrationLogs", def.Name)
	opts := baseOptions()
	opts.TimestampMax = opts.TimestampMin.Add(12 * time.Minute)
	data := NewTemplateDataFromOptions(opts)
	logs, err := f.Build(def, data)
	require.NoError(t, err)
	data.Summarize = true
	summary, err := f.Build(def, data)
	require.NoError(t, err)
	// Both modes must use exactly the same selection; only the final operator differs.
	logKQL, summaryKQL := logs[0].GetQuery().String(), summary[0].GetQuery().String()
	assert.Equal(t, strings.Split(logKQL, "| order by")[0], strings.Split(summaryKQL, "| summarize")[0])
	assert.Contains(t, summaryKQL, "estimatedBytes = sum(estimate_data_size(*))")
	assert.NotContains(t, summaryKQL, "| order by")
	for _, source := range []string{"hypershift", "kube-applier"} {
		assert.Contains(t, logKQL, `source = "`+source+`"`)
	}
	assert.Contains(t, logKQL, "resource_id startswith '/subscriptions/test-sub/resourceGroups/test-rg/'")
	assert.Contains(t, logKQL, "| where isnotempty(cid)\n    | distinct cid")
	assert.NotContains(t, logKQL, "toscalar")
	assert.NotContains(t, logKQL, "limit 1")
	assert.Equal(t, 1, strings.Count(logKQL, "has_any (_cs_cluster_ids)"))
	assert.Contains(t, logKQL, "resource_group =~ 'test-rg'")
	assert.Contains(t, logKQL, "subscription_id =~ 'test-sub'")

	data.Summarize = false
	queries, err := f.BuildTimeWindows(def, data, opts.TimestampMin, opts.TimestampMax, 5*time.Minute)
	require.NoError(t, err)
	windowed, ok := queries[0].(*TimeWindowQuery)
	require.True(t, ok)
	require.Len(t, windowed.Windows, 3)
	for _, window := range windowed.Windows {
		assert.Equal(t, 1, strings.Count(window.GetQuery().String(), "timestamp between ("+data.DiscoveryTimestampMin+" .. "+data.DiscoveryTimestampMax+")"))
		assert.Equal(t, 2, strings.Count(window.GetQuery().String(), "timestamp between (_startTime .. _endTime)"))
	}
	assert.Contains(t, windowed.Windows[1].GetQuery().String(), "let _startTime = datetime(2025-01-01T00:05:00.0000000Z)")
	data.OrderBy = OrderByDesc.String()
	descending, err := f.BuildTimeWindows(def, data, opts.TimestampMin, opts.TimestampMax, 5*time.Minute)
	require.NoError(t, err)
	descWindows := descending[0].(*TimeWindowQuery).Windows
	require.Len(t, descWindows, len(windowed.Windows))
	for i, window := range descWindows {
		assert.Equal(t, strings.Replace(windowed.Windows[len(descWindows)-1-i].GetQuery().String(), "| order by timestamp asc", "| order by timestamp desc", 1), window.GetQuery().String())
	}

	// Generated links have a resource group but no subscription.
	opts.SubscriptionId = ""
	links, err := f.Build(def, NewTemplateDataFromOptions(opts))
	require.NoError(t, err)
	assert.Contains(t, links[0].GetQuery().String(), "resource_id contains '/resourceGroups/test-rg/'")
}

func TestTemplateDataOptions(t *testing.T) {
	opts := NewQueryOptions()
	opts.SubscriptionId = "sub"
	opts.ResourceGroupName = "rg"
	opts.InfraClusterName = "cluster"
	opts.Limit = 100

	td := NewTemplateDataFromOptions(opts,
		WithClusterId("cid1"),
		WithClusterIds([]string{"cid1", "cid2"}),
		WithHCPNamespacePrefix("ocm-arohcp"),
		WithClusterName("my-cluster"),
		WithClusterNames([]string{"cluster-a", "cluster-b"}),
		WithTable("myTable"),
	)

	testutil.CompareWithFixture(t, td)
}

func TestTemplateDataOptions_NoTruncation(t *testing.T) {
	opts := NewQueryOptions()
	opts.Limit = -1
	td := NewTemplateDataFromOptions(opts)

	testutil.CompareWithFixture(t, td)
}

func TestQueryDefinitions_TemplatePathsExist(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	allDefs := make([]QueryDefinition, 0, len(f.builtinQueryDefinitions)+len(f.customQueryDefinitions))
	allDefs = append(allDefs, f.builtinQueryDefinitions...)
	allDefs = append(allDefs, f.customQueryDefinitions...)

	for _, def := range allDefs {
		if def.TemplatePath != "" {
			t.Run(def.TemplatePath, func(t *testing.T) {
				assert.NotPanics(t, func() {
					content := GetTemplate(def.TemplatePath)
					assert.NotEmpty(t, content, "template %s is empty", def.TemplatePath)
				}, "template %s does not exist", def.TemplatePath)
			})
		}
		for _, child := range def.Children {
			t.Run(child.TemplatePath, func(t *testing.T) {
				assert.NotPanics(t, func() {
					content := GetTemplate(child.TemplatePath)
					assert.NotEmpty(t, content, "template %s is empty", child.TemplatePath)
				}, "template %s does not exist", child.TemplatePath)
			})
		}
	}
}

func TestQueryDefinitions_NoDanglingTemplates(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)
	allTemplates, err := ListTemplatePaths()
	require.NoError(t, err)

	referenced := make(map[string]bool)
	for _, def := range f.builtinQueryDefinitions {
		if def.TemplatePath != "" {
			referenced[def.TemplatePath] = true
		}
		for _, child := range def.Children {
			referenced[child.TemplatePath] = true
		}
	}
	for _, def := range f.customQueryDefinitions {
		if def.TemplatePath != "" {
			referenced[def.TemplatePath] = true
		}
		for _, child := range def.Children {
			referenced[child.TemplatePath] = true
		}
	}

	for _, tmpl := range allTemplates {
		assert.True(t, referenced[tmpl], "template %s is not referenced by any QueryDefinition", tmpl)
	}
}

func TestQueryDefinitions_NoDuplicateTemplatePaths(t *testing.T) {
	f, err := NewQueryFactory()
	require.NoError(t, err)

	seen := make(map[string]bool)
	for _, def := range f.builtinQueryDefinitions {
		if def.TemplatePath != "" {
			if seen[def.TemplatePath] {
				continue // multiple definitions may share a template
			}
			seen[def.TemplatePath] = true
		}
		for _, child := range def.Children {
			seen[child.TemplatePath] = true
		}
	}
	for _, def := range f.customQueryDefinitions {
		if def.TemplatePath != "" {
			seen[def.TemplatePath] = true
		}
		for _, child := range def.Children {
			seen[child.TemplatePath] = true
		}
	}

	// Verify the count of unique template paths matches the count of actual templates
	// (excluding the custom queries YAML file which is not a template)
	allTemplates, err := ListTemplatePaths()
	require.NoError(t, err)
	assert.Equal(t, len(allTemplates), len(seen),
		"number of unique template paths in all QueryDefinitions (%d) does not match number of template files (%d)",
		len(seen), len(allTemplates))
}
