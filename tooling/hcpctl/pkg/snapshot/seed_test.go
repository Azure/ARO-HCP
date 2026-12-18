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
	"strings"
	"testing"
	"time"
)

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

func TestResolvesManagementClusterPlacement(t *testing.T) {
	for name, tc := range map[string]struct {
		serviceCluster string
		mode           SeedMode
		want           bool
	}{
		"request mode with a service cluster":  {serviceCluster: "svc", mode: SeedModeRequest, want: true},
		"default mode with a service cluster":  {serviceCluster: "svc", mode: "", want: true},
		"identity mode has no request targets": {serviceCluster: "svc", mode: SeedModeIdentity, want: false},
		"no service cluster to scope to":       {serviceCluster: "", mode: SeedModeRequest, want: false},
	} {
		t.Run(name, func(t *testing.T) {
			got := resolvesManagementClusterPlacement(GatherInput{ServiceClusterName: tc.serviceCluster}, tc.mode)
			if got != tc.want {
				t.Errorf("resolvesManagementClusterPlacement() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveClusterFromResourceGroup(t *testing.T) {
	row := func(values ...string) resultRow { return resultRow{values: values} }

	t.Run("single cluster", func(t *testing.T) {
		id, sub, err := resolveClusterFromResourceGroup([]resultRow{row("/cluster", "sub")}, "", "rg")
		if err != nil {
			t.Fatalf("unexpected error = %v", err)
		}
		if id != "/cluster" || sub != "sub" {
			t.Errorf("got (%q, %q), want (\"/cluster\", \"sub\")", id, sub)
		}
	})

	t.Run("no cluster", func(t *testing.T) {
		_, _, err := resolveClusterFromResourceGroup(nil, "sub", "rg")
		if err == nil {
			t.Fatal("expected an error for zero rows")
		}
		if !strings.Contains(err.Error(), "no HCP cluster found") {
			t.Errorf("unexpected error = %v", err)
		}
	})

	t.Run("ambiguous without a subscription suggests narrowing", func(t *testing.T) {
		_, _, err := resolveClusterFromResourceGroup([]resultRow{row("/a", "sub-a"), row("/b", "sub-b")}, "", "rg")
		if err == nil {
			t.Fatal("expected an error for multiple rows")
		}
		if !strings.Contains(err.Error(), "--subscription") || !strings.Contains(err.Error(), "--cluster-resource-id") {
			t.Errorf("error should suggest both ways to disambiguate, got %v", err)
		}
	})

	t.Run("ambiguous with a subscription suggests the cluster id", func(t *testing.T) {
		_, _, err := resolveClusterFromResourceGroup([]resultRow{row("/a", "sub"), row("/b", "sub")}, "sub", "rg")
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
			if !strings.Contains(identitySeeded, "arg_max(tolong(content._ts)") ||
				!strings.Contains(identitySeeded, "| where isempty(deletionTimestamp)") {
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
