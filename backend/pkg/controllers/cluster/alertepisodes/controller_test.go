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

package alertepisodes

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestHCPAlertEpisodesSyncer_SyncOnce(t *testing.T) {
	const (
		alertPrefix = "/subscriptions/sub/providers/Microsoft.AlertsManagement/alerts/"
		thisHCP     = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/customer"
		anotherHCP  = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/other"
	)
	firedAt := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name            string
		storedIDs       []string
		clusterLocation string
		rows            []alertEpisodeRow
		wantIDs         []string
	}{
		{
			name:            "alert in the control plane namespace",
			clusterLocation: "westus3",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Namespace: "cp", AlertName: "KubePodNotReady", FiredAt: firedAt}},
			wantIDs:         []string{"a"},
		},
		{
			name:            "alert in the hosted cluster namespace",
			clusterLocation: "westus3",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Namespace: "hosted", AlertName: "KubePodNotReady", FiredAt: firedAt}},
			wantIDs:         []string{"a"},
		},
		{
			name:            "alert in the namespace of another HCP",
			clusterLocation: "westus3",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Namespace: "elsewhere", AlertName: "KubePodNotReady", FiredAt: firedAt}},
			wantIDs:         []string{},
		},
		{
			name:            "alert naming the HCP without a namespace",
			clusterLocation: "westus3",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Owner: thisHCP, AlertName: "KubePodNotReady", FiredAt: firedAt}},
			wantIDs:         []string{"a"},
		},
		{
			name:            "alert naming the HCP in one of its namespaces",
			clusterLocation: "westus3",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Owner: thisHCP, Namespace: "hosted", AlertName: "KubePodNotReady", FiredAt: firedAt}},
			wantIDs:         []string{"a"},
		},
		{
			name:            "alert naming the HCP in the namespace of another HCP",
			clusterLocation: "westus3",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Owner: thisHCP, Namespace: "elsewhere", AlertName: "KubePodNotReady", FiredAt: firedAt}},
			wantIDs:         []string{},
		},
		{
			name:            "alert naming another HCP in a namespace of this HCP",
			clusterLocation: "westus3",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Owner: anotherHCP, Namespace: "cp", AlertName: "KubePodNotReady", FiredAt: firedAt}},
			wantIDs:         []string{},
		},
		{
			name:            "resolved alert",
			clusterLocation: "westus3",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Namespace: "cp", AlertName: "KubePodNotReady", FiredAt: firedAt, ResolvedAt: firedAt.Add(time.Minute)}},
			wantIDs:         []string{},
		},
		{
			name:            "alerts are ordered by their ID",
			clusterLocation: "westus3",
			rows: []alertEpisodeRow{
				{ID: alertPrefix + "b", Namespace: "cp", AlertName: "KubePodNotReady", FiredAt: firedAt},
				{ID: alertPrefix + "a", Namespace: "hosted", AlertName: "KubePodCrashLooping", FiredAt: firedAt},
			},
			wantIDs: []string{"a", "b"},
		},
		{
			name:            "firing alert replaces the stored one",
			storedIDs:       []string{"old"},
			clusterLocation: "westus3",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Namespace: "cp", AlertName: "KubePodNotReady", FiredAt: firedAt}},
			wantIDs:         []string{"a"},
		},
		{
			name:            "stored alert without an episode is removed",
			storedIDs:       []string{"old"},
			clusterLocation: "westus3",
			wantIDs:         []string{},
		},
		{
			name:            "HCP in another region keeps its status",
			storedIDs:       []string{"old"},
			clusterLocation: "eastus",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Namespace: "cp", AlertName: "KubePodNotReady", FiredAt: firedAt}},
			wantIDs:         []string{"old"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), logr.Discard())
			hcp := metadataapi.Must(azcorearm.ParseResourceID(thisHCP))
			spc := &coreapi.ServiceProviderCluster{
				CosmosMetadata: coreapi.CosmosMetadata{
					ResourceID:   metadataapi.Must(azcorearm.ParseResourceID(thisHCP + "/" + coreapi.ServiceProviderClusterResourceTypeName + "/" + coreapi.ServiceProviderClusterResourceName)),
					PartitionKey: "sub",
				},
				Status: coreapi.ServiceProviderClusterStatus{ControlPlaneNamespace: "cp", HostedClusterNamespace: "hosted"},
			}
			for _, id := range tc.storedIDs {
				spc.Status.Alerts.Firing = append(spc.Status.Alerts.Firing, coreapi.FiringAlert{
					AlertResourceID: metadataapi.Must(azcorearm.ParseResourceID(alertPrefix + id)),
					AlertName:       "KubePodNotReady",
					FiredAt:         metav1.NewTime(firedAt.Add(-time.Hour)),
				})
			}
			db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{spc})
			require.NoError(t, err)
			cachedReader := &CachedReader{region: "westus3"}
			cachedReader.replace(ctx, tc.rows, firedAt.Add(time.Hour))
			syncer := &hcpAlertEpisodesSyncer{
				cachedReader:                 cachedReader,
				resourcesDBClient:            db,
				clusterLister:                &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{coreapi.NewDefaultCluster(hcp, tc.clusterLocation)}},
				serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: db},
			}

			require.NoError(t, syncer.SyncOnce(ctx, controllerutils.HCPClusterKey{SubscriptionID: "sub", ResourceGroupName: "rg", HCPClusterName: "customer"}))

			got, err := db.ServiceProviderClusters("sub", "rg", "customer").Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, err)
			gotIDs := []string{}
			for _, alert := range got.Status.Alerts.Firing {
				gotIDs = append(gotIDs, alert.AlertResourceID.Name)
			}
			assert.Equal(t, tc.wantIDs, gotIDs)
		})
	}
}

// The stored firing time has second precision. An alert that is already stored must not be
// written again, because every write wakes the controllers that watch the ServiceProviderCluster.
func TestHCPAlertEpisodesSyncer_SyncOnce_NoWriteWhenAlertsMatch(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), logr.Discard())
	hcp := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/customer"))
	spc := &coreapi.ServiceProviderCluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   metadataapi.Must(azcorearm.ParseResourceID(hcp.String() + "/" + coreapi.ServiceProviderClusterResourceTypeName + "/" + coreapi.ServiceProviderClusterResourceName)),
			PartitionKey: "sub",
		},
		Status: coreapi.ServiceProviderClusterStatus{
			ControlPlaneNamespace:  "cp",
			HostedClusterNamespace: "hosted",
			Alerts: coreapi.ServiceProviderClusterAlertStatus{Firing: []coreapi.FiringAlert{{
				AlertResourceID: metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/providers/Microsoft.AlertsManagement/alerts/a")),
				AlertName:       "KubePodNotReady",
				FiredAt:         metav1.NewTime(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)),
			}}},
		},
	}
	db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{spc})
	require.NoError(t, err)
	storage := db.ServiceProviderClusters("sub", "rg", "customer")
	before, err := storage.Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	cachedReader := &CachedReader{region: "westus3"}
	cachedReader.replace(ctx, []alertEpisodeRow{{
		ID:        "/subscriptions/sub/providers/Microsoft.AlertsManagement/alerts/a",
		Namespace: "cp",
		AlertName: "KubePodNotReady",
		FiredAt:   time.Date(2026, 1, 1, 12, 0, 0, 123456000, time.UTC),
	}}, time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC))
	syncer := &hcpAlertEpisodesSyncer{
		cachedReader:                 cachedReader,
		resourcesDBClient:            db,
		clusterLister:                &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{coreapi.NewDefaultCluster(hcp, "westus3")}},
		serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: db},
	}

	require.NoError(t, syncer.SyncOnce(ctx, controllerutils.HCPClusterKey{SubscriptionID: "sub", ResourceGroupName: "rg", HCPClusterName: "customer"}))

	after, err := storage.Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	assert.Equal(t, before.CosmosETag, after.CosmosETag)
}

func TestHCPAlertEpisodesSyncer_SyncOnce_KeepsTheNewestAlerts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		alerts     int
		wantCount  int
		wantOldest string
	}{
		{name: "at the limit every alert is kept", alerts: 100, wantCount: 100, wantOldest: "alert-000"},
		{name: "over the limit the oldest alert is left out", alerts: 101, wantCount: 100, wantOldest: "alert-001"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), logr.Discard())
			hcp := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/customer"))
			spc := &coreapi.ServiceProviderCluster{
				CosmosMetadata: coreapi.CosmosMetadata{
					ResourceID:   metadataapi.Must(azcorearm.ParseResourceID(hcp.String() + "/" + coreapi.ServiceProviderClusterResourceTypeName + "/" + coreapi.ServiceProviderClusterResourceName)),
					PartitionKey: "sub",
				},
				Status: coreapi.ServiceProviderClusterStatus{ControlPlaneNamespace: "cp", HostedClusterNamespace: "hosted"},
			}
			db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{spc})
			require.NoError(t, err)
			// Alert numbers rise with the firing time.
			var rows []alertEpisodeRow
			for i := range tc.alerts {
				rows = append(rows, alertEpisodeRow{
					ID:        fmt.Sprintf("/subscriptions/sub/providers/Microsoft.AlertsManagement/alerts/alert-%03d", i),
					Namespace: "cp",
					AlertName: "KubePodNotReady",
					FiredAt:   time.Date(2026, 1, 1, 12, 0, i, 0, time.UTC),
				})
			}
			cachedReader := &CachedReader{region: "westus3"}
			cachedReader.replace(ctx, rows, time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC))
			syncer := &hcpAlertEpisodesSyncer{
				cachedReader:                 cachedReader,
				resourcesDBClient:            db,
				clusterLister:                &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{coreapi.NewDefaultCluster(hcp, "westus3")}},
				serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: db},
			}

			require.NoError(t, syncer.SyncOnce(ctx, controllerutils.HCPClusterKey{SubscriptionID: "sub", ResourceGroupName: "rg", HCPClusterName: "customer"}))

			got, err := db.ServiceProviderClusters("sub", "rg", "customer").Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, err)
			assert.Equal(t, tc.wantCount, len(got.Status.Alerts.Firing))
			assert.Equal(t, tc.wantOldest, got.Status.Alerts.Firing[0].AlertResourceID.Name)
		})
	}
}

func TestCachedReaderReplace(t *testing.T) {
	const alertPrefix = "/subscriptions/sub/providers/Microsoft.AlertsManagement/alerts/"
	firedAt := time.Date(2026, 1, 1, 12, 0, 0, 123456000, time.UTC)
	usable := alertEpisodeRow{ID: alertPrefix + "usable", Namespace: "cp", AlertName: "KubePodNotReady", FiredAt: firedAt}
	onlyTheUsable := map[string][]episode{"cp": {{
		FiringAlert: coreapi.FiringAlert{AlertResourceID: metadataapi.Must(azcorearm.ParseResourceID(alertPrefix + "usable")), AlertName: "KubePodNotReady", FiredAt: metav1.NewTime(firedAt)},
	}}}
	for _, tc := range []struct {
		name            string
		rows            []alertEpisodeRow
		wantByNamespace map[string][]episode
		wantByOwner     map[string][]episode
	}{
		{
			name: "alert in a namespace",
			rows: []alertEpisodeRow{{ID: alertPrefix + "a", Namespace: "cp", AlertName: "KubePodNotReady", FiredAt: firedAt, Eligible: true, Hold: "PT5M"}},
			wantByNamespace: map[string][]episode{"cp": {{
				FiringAlert:     coreapi.FiringAlert{AlertResourceID: metadataapi.Must(azcorearm.ParseResourceID(alertPrefix + "a")), AlertName: "KubePodNotReady", FiredAt: metav1.NewTime(firedAt)},
				upgradeEligible: true,
				activation:      time.Date(2026, 1, 1, 11, 55, 0, 123456000, time.UTC),
			}}},
			wantByOwner: map[string][]episode{},
		},
		{
			name: "resolved alert",
			rows: []alertEpisodeRow{{ID: alertPrefix + "a", Namespace: "cp", AlertName: "KubePodNotReady", FiredAt: firedAt, ResolvedAt: time.Date(2026, 1, 1, 12, 1, 0, 0, time.UTC), Eligible: true, Hold: "PT5M"}},
			wantByNamespace: map[string][]episode{"cp": {{
				FiringAlert:     coreapi.FiringAlert{AlertResourceID: metadataapi.Must(azcorearm.ParseResourceID(alertPrefix + "a")), AlertName: "KubePodNotReady", FiredAt: metav1.NewTime(firedAt)},
				resolvedAt:      time.Date(2026, 1, 1, 12, 1, 0, 0, time.UTC),
				upgradeEligible: true,
				activation:      time.Date(2026, 1, 1, 11, 55, 0, 123456000, time.UTC),
			}}},
			wantByOwner: map[string][]episode{},
		},
		{
			name: "alert naming an HCP in a namespace",
			rows: []alertEpisodeRow{{ID: alertPrefix + "a", Namespace: "cp", Owner: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/customer", AlertName: "KubePodNotReady", FiredAt: firedAt}},
			wantByNamespace: map[string][]episode{"cp": {{
				FiringAlert: coreapi.FiringAlert{AlertResourceID: metadataapi.Must(azcorearm.ParseResourceID(alertPrefix + "a")), AlertName: "KubePodNotReady", FiredAt: metav1.NewTime(firedAt)},
				owner:       "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/customer",
			}}},
			wantByOwner: map[string][]episode{},
		},
		{
			name:            "alert naming an HCP without a namespace",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Owner: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/customer", AlertName: "KubePodNotReady", FiredAt: firedAt}},
			wantByNamespace: map[string][]episode{},
			wantByOwner: map[string][]episode{"/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/customer": {{
				FiringAlert: coreapi.FiringAlert{AlertResourceID: metadataapi.Must(azcorearm.ParseResourceID(alertPrefix + "a")), AlertName: "KubePodNotReady", FiredAt: metav1.NewTime(firedAt)},
				owner:       "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/customer",
			}}},
		},
		{
			name: "firing time in another time zone",
			rows: []alertEpisodeRow{{ID: alertPrefix + "a", Namespace: "cp", AlertName: "KubePodNotReady", FiredAt: time.Date(2026, 1, 1, 14, 0, 0, 123456000, time.FixedZone("", 2*60*60))}},
			wantByNamespace: map[string][]episode{"cp": {{
				FiringAlert: coreapi.FiringAlert{AlertResourceID: metadataapi.Must(azcorearm.ParseResourceID(alertPrefix + "a")), AlertName: "KubePodNotReady", FiredAt: metav1.NewTime(firedAt)},
			}}},
			wantByOwner: map[string][]episode{},
		},
		{
			name:            "invalid alert resource ID is skipped",
			rows:            []alertEpisodeRow{{ID: "not-a-resource-id", Namespace: "cp", AlertName: "KubePodNotReady", FiredAt: firedAt}, usable},
			wantByNamespace: onlyTheUsable,
			wantByOwner:     map[string][]episode{},
		},
		{
			name:            "alert with neither namespace nor resource ID is skipped",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", AlertName: "KubePodNotReady", FiredAt: firedAt}, usable},
			wantByNamespace: onlyTheUsable,
			wantByOwner:     map[string][]episode{},
		},
		{
			name:            "alert without a name is skipped",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Namespace: "cp", FiredAt: firedAt}, usable},
			wantByNamespace: onlyTheUsable,
			wantByOwner:     map[string][]episode{},
		},
		{
			name:            "alert without a firing time is skipped",
			rows:            []alertEpisodeRow{{ID: alertPrefix + "a", Namespace: "cp", AlertName: "KubePodNotReady"}, usable},
			wantByNamespace: onlyTheUsable,
			wantByOwner:     map[string][]episode{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), logr.Discard())
			cachedReader := &CachedReader{region: "westus3"}

			cachedReader.replace(ctx, tc.rows, time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC))

			observed := cachedReader.episodes.Load()
			assert.Equal(t, time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC), observed.refreshedAt)
			assert.Equal(t, tc.wantByNamespace, observed.byNamespace)
			assert.Equal(t, tc.wantByOwner, observed.byOwner)
		})
	}
}

func TestActivationTime(t *testing.T) {
	fired := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		hold string
		want time.Time
	}{
		{name: "minutes", hold: "PT5M", want: time.Date(2026, 1, 1, 11, 55, 0, 0, time.UTC)},
		{name: "hours and minutes", hold: "PT1H30M", want: time.Date(2026, 1, 1, 10, 30, 0, 0, time.UTC)},
		{name: "fractional seconds", hold: "PT1M30.5S", want: time.Date(2026, 1, 1, 11, 58, 29, 500000000, time.UTC)},
		{name: "no pending duration", hold: "PT0S", want: fired},
		{name: "missing", hold: "", want: time.Time{}},
		{name: "empty duration", hold: "PT", want: time.Time{}},
		{name: "days are not a time duration", hold: "P1D", want: time.Time{}},
		{name: "not a duration", hold: "unknown", want: time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, activationTime(fired, tc.hold))
		})
	}
}
