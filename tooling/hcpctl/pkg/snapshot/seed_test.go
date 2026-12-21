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

package snapshot

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/Azure/azure-kusto-go/azkustodata"
)

func TestIdentityResourceDiscoveryWithoutRequests(t *testing.T) {
	const clusterID = "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/cluster"
	const clusterType = "microsoft.redhatopenshift/hcpopenshiftclusters"
	for _, test := range []struct {
		name    string
		rows    [][]string
		wantErr string
	}{
		{name: "cluster and node pool", rows: [][]string{{clusterID, clusterType}, {clusterID + "/nodepools/pool", clusterType + "/nodepools"}}},
		{name: "failed query", wantErr: "cosmos resource discovery query failed"},
		{name: "empty inventory", rows: [][]string{}, wantErr: "found no live snapshot"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/rest/auth/metadata" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				var request struct{ CSL string }
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode query request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				rows := [][]string{}
				if strings.Contains(request.CSL, "distinct resourceID=tolower(resourceID), resourceType=tolower(resourceType)") {
					if test.rows == nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					rows = test.rows
				}
				w.Header().Set("Content-Type", "application/json")
				rowJSON, err := json.Marshal(rows)
				if err != nil {
					t.Errorf("encode fixture rows: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				fmt.Fprintf(w, `[{"FrameType":"DataSetHeader","IsProgressive":false,"Version":"v2.0","IsFragmented":true,"ErrorReportingPlacement":"EndOfTable"}
,{"FrameType":"DataTable","TableId":0,"TableKind":"QueryProperties","TableName":"@ExtendedProperties","Columns":[{"ColumnName":"TableId","ColumnType":"int"},{"ColumnName":"Key","ColumnType":"string"},{"ColumnName":"Value","ColumnType":"dynamic"}],"Rows":[]}
,{"FrameType":"TableHeader","TableId":1,"TableKind":"PrimaryResult","TableName":"PrimaryResult","Columns":[{"ColumnName":"resourceID","ColumnType":"string"},{"ColumnName":"resourceType","ColumnType":"string"}]}
,{"FrameType":"TableFragment","TableFragmentType":"DataAppend","TableId":1,"Rows":%s}
,{"FrameType":"TableCompletion","TableId":1,"RowCount":%d}
,{"FrameType":"DataSetCompletion","HasErrors":false,"Cancelled":false}
]`, rowJSON, len(rows))
			}))
			defer server.Close()
			client, err := azkustodata.New(azkustodata.NewConnectionStringBuilder(server.URL), azkustodata.WithHttpClient(server.Client()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			g := NewGatherer(client)
			pool := &queryPool{gatherer: g, input: GatherInput{QueryTimeout: 5 * time.Second, Concurrency: 1}}
			seed := queryData{ClusterURI: server.URL, ServiceDatabase: "ServiceLogs", ResourceGroup: "rg", ClusterResourceID: clusterID, SubscriptionID: "sub", SeedFromIdentity: true}
			_, resources, _, err := g.runDiscovery(t.Context(), pool, SeedModeIdentity, seed, nil, t.TempDir(), &VerificationReport{}, logr.Discard())
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("runDiscovery() error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil || len(resources) != 2 {
				t.Fatalf("runDiscovery() found %d resources, error = %v", len(resources), err)
			}
			for _, resource := range resources {
				if resource.data.ClusterResourceName != "cluster" {
					t.Errorf("%s: cluster name = %q, want cluster", resource.data.ResourceID, resource.data.ClusterResourceName)
				}
			}
		})
	}
}

func TestSeedModeSkipsRequestDiscovery(t *testing.T) {
	for mode, want := range map[SeedMode]bool{
		"":               false,
		SeedModeRequest:  false,
		SeedModeIdentity: true,
	} {
		if got := mode.skipsRequestDiscovery(); got != want {
			t.Errorf("SeedMode(%q).skipsRequestDiscovery() = %v, want %v", mode, got, want)
		}
	}
}

func TestGatherInputValidateSeedMode(t *testing.T) {
	base := GatherInput{
		ClusterURI:               "https://kusto.example.com",
		ServiceDatabase:          "ServiceLogs",
		HCPDatabase:              "HostedControlPlaneLogs",
		MonitoringEventsDatabase: "MonitoringEvents",
		ResourceGroup:            "rg",
		TimeWindow:               TimeWindow{Start: time.Unix(0, 0), End: time.Unix(60, 0)},
	}

	for _, mode := range []SeedMode{"", SeedModeRequest, SeedModeIdentity} {
		input := base
		input.SeedMode = mode
		if err := input.validate(); err != nil {
			t.Errorf("validate() with SeedMode %q error = %v, want nil", mode, err)
		}
	}

	input := base
	input.SeedMode = "cluster"
	if err := input.validate(); err == nil {
		t.Error("validate() with an unknown SeedMode error = nil, want an error")
	}
}

func TestGatherInputQueryTimeout(t *testing.T) {
	// A zero timeout would make context.WithTimeout expire before the query runs.
	if got := (GatherInput{}).queryTimeout(); got <= 0 {
		t.Errorf("queryTimeout() = %v, want a positive default", got)
	}
	if got := (GatherInput{QueryTimeout: time.Minute}).queryTimeout(); got != time.Minute {
		t.Errorf("queryTimeout() = %v, want the configured 1m", got)
	}
}

func TestSelectCosmosDiscoveryData(t *testing.T) {
	seed := queryData{
		ResourceGroup:     "rg",
		ClusterResourceID: "/subscriptions/s/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/seeded",
		SubscriptionID:    "seed-sub",
	}
	requests := []queryData{
		{ClusterResourceID: "no-subscription"},
		{ClusterResourceID: "/requested", SubscriptionID: "request-sub"},
		{ClusterResourceID: "/later", SubscriptionID: "later-sub"},
	}

	t.Run("identity pins to the seed", func(t *testing.T) {
		got := selectCosmosDiscoveryData(SeedModeIdentity, seed, requests)
		if got.ClusterResourceID != seed.ClusterResourceID || got.SubscriptionID != seed.SubscriptionID {
			t.Errorf("got cluster %q subscription %q, want the seeded cluster", got.ClusterResourceID, got.SubscriptionID)
		}
	})

	t.Run("request uses the first complete request", func(t *testing.T) {
		got := selectCosmosDiscoveryData(SeedModeRequest, seed, requests)
		if got.ClusterResourceID != "/requested" || got.SubscriptionID != "request-sub" {
			t.Errorf("got cluster %q subscription %q, want the first request that carries both", got.ClusterResourceID, got.SubscriptionID)
		}
		if got.ResourceGroup != seed.ResourceGroup {
			t.Errorf("got resource group %q, want the seed's %q", got.ResourceGroup, seed.ResourceGroup)
		}
	})

	t.Run("request without a usable request is empty", func(t *testing.T) {
		got := selectCosmosDiscoveryData(SeedModeRequest, seed, []queryData{{ClusterResourceID: "no-subscription"}})
		if got.ClusterResourceID != "" {
			t.Errorf("got cluster %q, want an empty queryData", got.ClusterResourceID)
		}
	})
}

func TestResolveClusterFromResourceGroup(t *testing.T) {
	row := func(values ...string) resultRow { return resultRow{values: values} }

	t.Run("single cluster", func(t *testing.T) {
		got, err := resolveClusterFromResourceGroup([]resultRow{row("/cluster", "sub", "svc")}, "", "rg")
		if err != nil {
			t.Fatalf("unexpected error = %v", err)
		}
		want := seedCluster{clusterResourceID: "/cluster", subscriptionID: "sub", serviceCluster: "svc"}
		if got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	// Rows predating the serviceCluster column must not break the lookup.
	t.Run("single cluster without a service cluster column", func(t *testing.T) {
		got, err := resolveClusterFromResourceGroup([]resultRow{row("/cluster", "sub")}, "", "rg")
		if err != nil {
			t.Fatalf("unexpected error = %v", err)
		}
		if got.serviceCluster != "" || got.clusterResourceID != "/cluster" {
			t.Errorf("got %+v, want the cluster with an empty service cluster", got)
		}
	})

	t.Run("no cluster", func(t *testing.T) {
		_, err := resolveClusterFromResourceGroup(nil, "sub", "rg")
		if err == nil {
			t.Fatal("expected an error for zero rows")
		}
		if !strings.Contains(err.Error(), "no HCP cluster found") {
			t.Errorf("unexpected error = %v", err)
		}
	})

	t.Run("ambiguous without a subscription suggests narrowing", func(t *testing.T) {
		_, err := resolveClusterFromResourceGroup([]resultRow{row("/a", "sub-a"), row("/b", "sub-b")}, "", "rg")
		if err == nil {
			t.Fatal("expected an error for multiple rows")
		}
		if !strings.Contains(err.Error(), "--subscription") || !strings.Contains(err.Error(), "--cluster-resource-id") {
			t.Errorf("error should suggest both ways to disambiguate, got %v", err)
		}
	})

	t.Run("ambiguous with a subscription suggests the cluster id", func(t *testing.T) {
		_, err := resolveClusterFromResourceGroup([]resultRow{row("/a", "sub"), row("/b", "sub")}, "sub", "rg")
		if err == nil {
			t.Fatal("expected an error for multiple rows")
		}
		if strings.Contains(err.Error(), "--subscription to narrow") {
			t.Errorf("error should not suggest a subscription that was already given, got %v", err)
		}
	})
}

// identityScopedTemplates are the discovery and prerequisite queries that must
// scan cosmosResourceSnapshots history when discovery is identity-seeded: the
// table is a change feed, so an idle cluster has no in-window row.
var identityScopedTemplates = []string{
	"queries/backend/cosmosResourceDiscovery/query.kql",
	"queries/backend/resourceInternalId/query.kql",
	"queries/hypershift/hostedClusterMetadata/query.kql",
}

func TestIdentitySeededTemplatesScanHistory(t *testing.T) {
	data := queryData{
		SubscriptionID:    "sub",
		ResourceGroup:     "rg",
		ResourceID:        "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/c1",
		ClusterResourceID: "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/c1",
		FullStartTime:     time.Unix(0, 0).UTC(),
		FullEndTime:       time.Unix(60, 0).UTC(),
	}

	for _, path := range identityScopedTemplates {
		t.Run(path, func(t *testing.T) {
			requestSeeded, err := renderQuery(path, data)
			if err != nil {
				t.Fatalf("renderQuery() error = %v", err)
			}
			if !strings.Contains(requestSeeded, "| where timestamp between (") {
				t.Errorf("request-seeded render must stay window-scoped:\n%s", requestSeeded)
			}

			identityData := data
			identityData.SeedFromIdentity = true
			identitySeeded, err := renderQuery(path, identityData)
			if err != nil {
				t.Fatalf("renderQuery() error = %v", err)
			}
			if strings.Contains(identitySeeded, "| where timestamp between (") {
				t.Errorf("identity-seeded render must not apply the window start:\n%s", identitySeeded)
			}
			if !strings.Contains(identitySeeded, "| where timestamp <= ") {
				t.Errorf("identity-seeded render must bound history by the window end:\n%s", identitySeeded)
			}
			// The all-history scan sees superseded and soft-deleted revisions, so it
			// must collapse to the latest snapshot and drop deleted resources.
			if !strings.Contains(identitySeeded, "coalesce(unixtime_seconds_todatetime(tolong(content._ts)), bin(timestamp, 1s))") ||
				!strings.Contains(identitySeeded, "arg_max(timestamp, *) by resourceID, revisionTime") ||
				!strings.Contains(identitySeeded, "arg_max(revisionTime, *) by resourceID\n| where isempty(tostring(content.deletionTimestamp))") {
				t.Errorf("identity-seeded render must collapse to the latest non-deleted snapshot:\n%s", identitySeeded)
			}
		})
	}
}

func TestClusterScopedTemplatesMatchWholePathSegments(t *testing.T) {
	// A bare "startswith '<clusterID>'" also matches a sibling cluster whose name
	// extends this one (".../c1" vs ".../c10"), which over an all-history identity
	// scan pulls the sibling's resources into the snapshot.
	data := queryData{
		SubscriptionID:              "sub",
		ResourceGroup:               "rg",
		ClusterResourceID:           "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/c1",
		ResourceType:                "microsoft.redhatopenshift/hcpopenshiftclusters",
		ServiceProviderResourceType: "microsoft.redhatopenshift/hcpopenshiftclusters/serviceproviderclusters",
		FullStartTime:               time.Unix(0, 0).UTC(),
		FullEndTime:                 time.Unix(60, 0).UTC(),
	}

	for _, path := range []string{
		"queries/backend/cosmosResourceDiscovery/query.kql",
		"queries/backend/resourceControllerConditions/query.kql",
		"queries/backend/resourceControllerConditionTimeline/query.kql",
		"queries/backend/serviceProviderState/query.kql",
		"queries/hypershift/hostedClusterConditions/query.kql",
		"queries/hypershift/hostedClusterConditionTimeline/query.kql",
		"queries/hypershift/hostedClusterMetadata/query.kql",
	} {
		t.Run(path, func(t *testing.T) {
			rendered, err := renderQuery(path, data)
			if err != nil {
				t.Fatalf("renderQuery() error = %v", err)
			}
			want := "| where resourceID =~ '" + data.ClusterResourceID + "' or resourceID startswith '" + data.ClusterResourceID + "/'"
			if !strings.Contains(rendered, want) {
				t.Errorf("cluster filter must match the cluster and its slash-delimited descendants, want %q in:\n%s", want, rendered)
			}
		})
	}
}

func TestClusterByResourceGroupSubscriptionFilterIsOptional(t *testing.T) {
	data := queryData{
		ResourceGroup: "rg",
		FullEndTime:   time.Unix(60, 0).UTC(),
	}

	withoutSubscription, err := renderQuery("queries/backend/clusterByResourceGroup/query.kql", data)
	if err != nil {
		t.Fatalf("renderQuery() error = %v", err)
	}
	if strings.Contains(withoutSubscription, "subscriptionID ==") {
		t.Errorf("resource-group-only lookup must not filter on an empty subscription:\n%s", withoutSubscription)
	}

	data.SubscriptionID = "sub"
	withSubscription, err := renderQuery("queries/backend/clusterByResourceGroup/query.kql", data)
	if err != nil {
		t.Fatalf("renderQuery() error = %v", err)
	}
	if !strings.Contains(withSubscription, "| where subscriptionID == 'sub'") {
		t.Errorf("lookup must narrow by the supplied subscription:\n%s", withSubscription)
	}
}

func TestClusterByResourceGroupReportsTheServiceCluster(t *testing.T) {
	// The service cluster is what scopes the alert and service-event queries,
	// and an identity-seeded run has no other source for it.
	rendered, err := renderQuery("queries/backend/clusterByResourceGroup/query.kql", queryData{
		ResourceGroup: "rg",
		FullEndTime:   time.Unix(60, 0).UTC(),
	})
	if err != nil {
		t.Fatalf("renderQuery() error = %v", err)
	}
	if !strings.Contains(rendered, "serviceCluster=tolower(cluster)") {
		t.Errorf("lookup must project the service cluster:\n%s", rendered)
	}
	if !strings.Contains(rendered, "| where cosmosContainer == 'resources'") {
		t.Errorf("lookup must restrict selection to the resources container:\n%s", rendered)
	}
}

func TestClusterByResourceGroupNarrowsToANamedCluster(t *testing.T) {
	data := queryData{ResourceGroup: "rg", FullEndTime: time.Unix(60, 0).UTC()}

	rendered, err := renderQuery("queries/backend/clusterByResourceGroup/query.kql", data)
	if err != nil {
		t.Fatalf("renderQuery() error = %v", err)
	}
	if strings.Contains(rendered, "| where resourceID =~") {
		t.Errorf("resource-group lookup must not filter on an empty cluster id:\n%s", rendered)
	}

	data.ClusterResourceID = "/cluster"
	rendered, err = renderQuery("queries/backend/clusterByResourceGroup/query.kql", data)
	if err != nil {
		t.Fatalf("renderQuery() error = %v", err)
	}
	if !strings.Contains(rendered, "| where resourceID =~ '/cluster'") {
		t.Errorf("a named cluster must narrow the lookup:\n%s", rendered)
	}
}

func TestAlertEventsSelectAlertsOverlappingTheWindow(t *testing.T) {
	start := time.Unix(0, 0).UTC()
	end := time.Unix(3600, 0).UTC()

	for _, path := range []string{
		"queries/alerts/service/query.kql",
		"queries/alerts/cluster/query.kql",
		"queries/alerts/acm/query.kql",
		"queries/alerts/uncategorized/query.kql",
	} {
		t.Run(path, func(t *testing.T) {
			rendered, err := renderQuery(path, queryData{FullStartTime: start, FullEndTime: end})
			if err != nil {
				t.Fatalf("renderQuery() error = %v", err)
			}
			// An unresolved alert must be bounded by the window end, or every alert
			// still firing now joins the snapshot however long after the window it
			// fired.
			if !strings.Contains(rendered, "| where firedDateTime <= "+kqlDatetime(end)) {
				t.Errorf("alert query must bound firedDateTime by the window end:\n%s", rendered)
			}
			if !strings.Contains(rendered, "resolvedDateTime >= "+kqlDatetime(start)) {
				t.Errorf("alert query must keep alerts resolved after the window start:\n%s", rendered)
			}
			if strings.Contains(rendered, "| where firedDateTime > ") {
				t.Errorf("alert query must not drop alerts already firing at the window start:\n%s", rendered)
			}
		})
	}
}
