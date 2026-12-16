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

package prometheus

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

const (
	clusterAID  = "f04a9ddd-42cc-4f07-9545-adfb65b836ae"
	resourceAID = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg-a/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-a"
	clusterBID  = "0b9c4e1a-7d2f-4f3e-9a6b-5c8d7e6f5a4b"
	resourceBID = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg-b/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-b"

	hostedClusterNamespaceA = "ocm-arohcpci01-aaaa"
	hostedClusterNamespaceB = "ocm-arohcpci01-bbbb"
	controlPlaneNamespaceA  = hostedClusterNamespaceA + "-cluster"
	controlPlaneNamespaceB  = hostedClusterNamespaceB + "-cluster"
)

func series(seriesLabels map[string]string) Result {
	return Result{Metric: seriesLabels}
}

func TestHostedClusterIdentities(t *testing.T) {
	got := HostedClusterIdentities([]Result{
		series(map[string]string{"namespace": hostedClusterNamespaceA, "name": "cluster", "_id": clusterAID, "resource_id": resourceAID}),
		// The same identity from another replica is reported once.
		series(map[string]string{"namespace": hostedClusterNamespaceA, "name": "cluster", "_id": clusterAID, "resource_id": resourceAID, "pod": "other"}),
		// HyperShift replaces the dots of the HostedCluster name.
		series(map[string]string{"namespace": hostedClusterNamespaceB, "name": "my.cluster", "_id": clusterBID, "resource_id": resourceBID}),
		// Incomplete identities are ignored.
		series(map[string]string{"namespace": "ocm-arohcpci01-cccc", "name": "cluster", "_id": "3c1f"}),
		series(map[string]string{"namespace": "ocm-arohcpci01-dddd", "name": "cluster", "resource_id": resourceBID}),
		series(map[string]string{"name": "cluster", "_id": clusterBID, "resource_id": resourceBID}),
	})

	want := map[string][]HCPIdentity{
		controlPlaneNamespaceA:                  {{ClusterID: clusterAID, ResourceID: resourceAID}},
		hostedClusterNamespaceB + "-my-cluster": {{ClusterID: clusterBID, ResourceID: resourceBID}},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("HostedClusterIdentities() mismatch (-want +got):\n%s", diff)
	}
}

func TestCheckHCPIdentities(t *testing.T) {
	hostedClusters := map[string][]HCPIdentity{
		controlPlaneNamespaceA: {{ClusterID: clusterAID, ResourceID: resourceAID}},
		controlPlaneNamespaceB: {{ClusterID: clusterBID, ResourceID: resourceBID}},
	}

	tests := []struct {
		name   string
		series []Result
		want   HCPIdentityCheck
	}{
		{
			name: "series with the identity of its own cluster are verified",
			series: []Result{
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceB, "_id": clusterBID, "resource_id": resourceBID, "status": "True"}),
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceA, "_id": clusterAID, "resource_id": resourceAID, "status": "True"}),
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceA, "_id": clusterAID, "resource_id": resourceAID, "status": "False"}),
			},
			want: HCPIdentityCheck{Verified: []string{controlPlaneNamespaceA, controlPlaneNamespaceB}},
		},
		{
			name: "resource IDs are compared case-insensitively",
			series: []Result{
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceA, "_id": clusterAID,
					"resource_id": "/subscriptions/00000000-0000-0000-0000-000000000000/resourcegroups/rg-a/providers/Microsoft.RedHatOpenshift/hcpOpenShiftClusters/cluster-a"}),
			},
			want: HCPIdentityCheck{Verified: []string{controlPlaneNamespaceA}},
		},
		{
			name: "a series with the identity of another cluster is a mismatch, not a verification",
			series: []Result{
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceA, "_id": clusterBID, "resource_id": resourceBID}),
			},
			want: HCPIdentityCheck{Mismatches: []string{
				`hostedcontrolplane "` + controlPlaneNamespaceA + `" has _id="` + clusterBID + `" resource_id="` + resourceBID +
					`", its HostedCluster has _id="` + clusterAID + `" resource_id="` + resourceAID + `"`,
			}},
		},
		{
			name: "a series with one label of another cluster is a mismatch",
			series: []Result{
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceA, "_id": clusterAID, "resource_id": resourceBID}),
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceA, "_id": clusterBID}),
			},
			want: HCPIdentityCheck{Mismatches: []string{
				`hostedcontrolplane "` + controlPlaneNamespaceA + `" has _id="` + clusterBID + `" resource_id=""` +
					`, its HostedCluster has _id="` + clusterAID + `" resource_id="` + resourceAID + `"`,
				`hostedcontrolplane "` + controlPlaneNamespaceA + `" has _id="` + clusterAID + `" resource_id="` + resourceBID +
					`", its HostedCluster has _id="` + clusterAID + `" resource_id="` + resourceAID + `"`,
			}},
		},
		{
			name: "series without a complete identity are incomplete",
			series: []Result{
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceA}),
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceA, "_id": clusterAID}),
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceB, "resource_id": resourceBID}),
			},
			want: HCPIdentityCheck{Incomplete: 3},
		},
		{
			name: "series of a cluster without a HostedCluster identity are unknown",
			series: []Result{
				series(map[string]string{"hostedcontrolplane": "ocm-arohcpci01-cccc-cluster", "_id": clusterAID, "resource_id": resourceAID}),
				series(map[string]string{"hostedcontrolplane": "ocm-arohcpci01-cccc-cluster"}),
			},
			want: HCPIdentityCheck{Unknown: 2},
		},
		{
			name: "a mismatch is reported alongside verified clusters",
			series: []Result{
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceA, "_id": clusterAID, "resource_id": resourceAID}),
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceB, "_id": clusterAID, "resource_id": resourceAID}),
				series(map[string]string{"hostedcontrolplane": controlPlaneNamespaceB, "_id": clusterAID, "resource_id": resourceAID, "status": "False"}),
			},
			want: HCPIdentityCheck{
				Verified: []string{controlPlaneNamespaceA},
				Mismatches: []string{
					`hostedcontrolplane "` + controlPlaneNamespaceB + `" has _id="` + clusterAID + `" resource_id="` + resourceAID +
						`", its HostedCluster has _id="` + clusterBID + `" resource_id="` + resourceBID + `"`,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CheckHCPIdentities(tt.series, hostedClusters)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("CheckHCPIdentities() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
