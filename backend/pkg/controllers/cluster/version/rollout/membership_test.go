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

package rollout

import (
	"context"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
)

// sortedNames returns the ServiceProviderCluster names sorted, so assertions do not depend on the
// membership iteration order.
func sortedNames(clusters []*coreapi.ServiceProviderCluster) []string {
	names := make([]string, 0, len(clusters))
	for _, c := range clusters {
		names = append(names, serviceProviderClusterName(c))
	}
	sort.Strings(names)
	return names
}

// TestFilterServiceProviderClustersForChannel_AttributesEUSBridgeToDestination verifies that an EUS
// cluster bridging up (requested 4.22, still stepping through 4.20) is attributed to its destination
// channel (eus-4.22), not an intermediate one. In its destination channel it stays in accounting (as a
// bridging cluster, so a stall trips the destination budget) but is excluded from assignment, so
// progressive z-stream rollout does not compete with the minor-upgrade controller for it. It must not
// appear in the lower channel (eus-4.20) at all; a cluster genuinely requesting 4.20 stays a member there.
func TestFilterServiceProviderClustersForChannel_AttributesEUSBridgeToDestination(t *testing.T) {
	ctx := context.Background()
	clusters := []*coreapi.Cluster{
		newTestCluster("stepping", metadataapi.ChannelGroupEus, "4.22"),
		newTestCluster("settled", metadataapi.ChannelGroupEus, "4.20"),
	}
	serviceProviderClusters := []*coreapi.ServiceProviderCluster{
		newTestServiceProviderCluster("stepping", v("4.20.49"), nil, nil),
		newTestServiceProviderCluster("settled", v("4.20.49"), nil, nil),
	}

	matched, assignable, bridging, err := filterServiceProviderClustersForChannel(ctx, clusters, serviceProviderClusters, "eus-4.20")
	require.NoError(t, err, "filtering eus-4.20 membership should not error")
	require.Equal(t, []string{"settled"}, sortedNames(matched), "only the cluster requesting 4.20 belongs to eus-4.20; the one bridging to 4.22 is attributed to its destination channel")
	require.Equal(t, []string{"settled"}, sortedNames(assignable), "the settled 4.20 cluster is assignable in eus-4.20")
	require.Empty(t, sortedNames(bridging), "no cluster is bridging within eus-4.20")

	matched, assignable, bridging, err = filterServiceProviderClustersForChannel(ctx, clusters, serviceProviderClusters, "eus-4.22")
	require.NoError(t, err, "filtering eus-4.22 membership should not error")
	require.Equal(t, []string{"stepping"}, sortedNames(matched), "the cluster bridging to 4.22 is in its destination channel's accounting membership so a stalled bridge trips the destination budget")
	require.Empty(t, sortedNames(assignable), "a cluster still bridging up to 4.22 must be excluded from eus-4.22 assignment")
	require.Equal(t, []string{"stepping"}, sortedNames(bridging), "the bridging cluster is reported so its failure folds into the destination best version")
}

// TestFilterServiceProviderClustersForChannel_IncludesEUSClusterAtRequestedMinor verifies that once a
// cluster's control plane has reached the requested minor (the final EUS minor), it is a normal member
// of that channel's z-stream rollout.
func TestFilterServiceProviderClustersForChannel_IncludesEUSClusterAtRequestedMinor(t *testing.T) {
	ctx := context.Background()
	clusters := []*coreapi.Cluster{
		newTestCluster("arrived", metadataapi.ChannelGroupEus, "4.22"),
	}
	serviceProviderClusters := []*coreapi.ServiceProviderCluster{
		newTestServiceProviderCluster("arrived", v("4.22.25"), []coreapi.ServiceProviderClusterActiveVersion{completed("4.22.25")}, nil),
	}

	matched, assignable, bridging, err := filterServiceProviderClustersForChannel(ctx, clusters, serviceProviderClusters, "eus-4.22")
	require.NoError(t, err, "filtering eus-4.22 membership should not error")

	require.Equal(t, []string{"arrived"}, sortedNames(matched), "a cluster at its requested eus minor is in accounting membership")
	require.Equal(t, []string{"arrived"}, sortedNames(assignable), "a cluster at its requested eus minor is a normal z-stream member of that channel")
	require.Empty(t, sortedNames(bridging), "a cluster at its requested eus minor is not bridging")
}

// TestFilterServiceProviderClustersForChannel_ExcludesEUSBridgeEntryHopInFlight is a regression for the
// handoff timing into the target channel. A cluster matched to eus-4.22 by its desired version (4.22.1)
// whose control plane has completed only 4.21.45 is still finishing the bridge entry hop into 4.22;
// admitting it to eus-4.22's progressive rollout would let that rollout overwrite the in-flight hop with
// the channel best (4.22.3) and skip the selected bridge edge. It must be excluded until the control
// plane completes a 4.22 release, at which point it rejoins the channel normally.
func TestFilterServiceProviderClustersForChannel_ExcludesEUSBridgeEntryHopInFlight(t *testing.T) {
	ctx := context.Background()
	clusters := []*coreapi.Cluster{
		newTestCluster("entering", metadataapi.ChannelGroupEus, "4.22"),
		newTestCluster("completed-target-minor", metadataapi.ChannelGroupEus, "4.22"),
	}
	serviceProviderClusters := []*coreapi.ServiceProviderCluster{
		// Desired 4.22.1 matches eus-4.22, but the completed control plane is still 4.21.45: the entry
		// hop into 4.22 is in flight.
		newTestServiceProviderCluster("entering", v("4.22.1"), []coreapi.ServiceProviderClusterActiveVersion{completed("4.21.45")}, nil),
		// Completed 4.22.1: the entry hop finished, so this cluster is a normal member.
		newTestServiceProviderCluster("completed-target-minor", v("4.22.1"), []coreapi.ServiceProviderClusterActiveVersion{completed("4.22.1")}, nil),
	}

	matched, assignable, bridging, err := filterServiceProviderClustersForChannel(ctx, clusters, serviceProviderClusters, "eus-4.22")
	require.NoError(t, err, "filtering eus-4.22 membership should not error")

	require.Equal(t, []string{"completed-target-minor", "entering"}, sortedNames(matched), "both clusters stay in eus-4.22 accounting membership so a stalled bridge entry hop still trips the failure budget")
	require.Equal(t, []string{"completed-target-minor"}, sortedNames(assignable), "a cluster still completing the bridge entry hop into 4.22 must be excluded from eus-4.22 assignment; one that has completed a 4.22 release is assignable")
	require.Equal(t, []string{"entering"}, sortedNames(bridging), "the entry-hop cluster is reported as bridging so its failure folds into the destination best version")
}
