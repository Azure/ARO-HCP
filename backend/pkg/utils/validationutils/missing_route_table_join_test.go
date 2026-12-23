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

package validationutils

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/internal/azure"
)

func TestRecordMissingRouteTableJoin(t *testing.T) {
	start := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	resource := func(suffix string) *azcorearm.ResourceID {
		return metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/network/providers/Microsoft.Network/" + suffix))
	}
	previous := &coreapi.MissingRouteTableJoin{
		OperationID: "op", TenantID: "tenant",
		IdentityResourceID: resource("identities/ccm"), SubnetResourceID: resource("virtualNetworks/net/subnets/nodes"), RouteTableResourceID: resource("routeTables/routes"),
		SoleMissingPermission: true,
		FirstObservedTime:     metav1.NewTime(start.Add(-5 * time.Minute)), LastObservedTime: metav1.NewTime(start),
	}
	for _, tc := range []struct {
		name        string
		gap         time.Duration
		mutate      func(*coreapi.MissingRouteTableJoin)
		wantRestart bool
	}{
		{name: "same grant at the longest allowed gap", gap: 2 * time.Minute},
		{name: "another permission is also missing", gap: time.Minute, mutate: func(r *coreapi.MissingRouteTableJoin) { r.SoleMissingPermission = false }},
		{name: "missed recheck", gap: 2*time.Minute + time.Second, wantRestart: true},
		{name: "clock moved back", gap: -time.Second, wantRestart: true},
		{name: "new operation", gap: time.Minute, wantRestart: true, mutate: func(r *coreapi.MissingRouteTableJoin) { r.OperationID = "retry" }},
		{name: "new tenant", gap: time.Minute, wantRestart: true, mutate: func(r *coreapi.MissingRouteTableJoin) { r.TenantID = "other" }},
		{name: "new identity", gap: time.Minute, wantRestart: true, mutate: func(r *coreapi.MissingRouteTableJoin) { r.IdentityResourceID = resource("identities/new") }},
		{name: "new subnet", gap: time.Minute, wantRestart: true, mutate: func(r *coreapi.MissingRouteTableJoin) {
			r.SubnetResourceID = resource("virtualNetworks/net/subnets/new")
		}},
		{name: "new route table", gap: time.Minute, wantRestart: true, mutate: func(r *coreapi.MissingRouteTableJoin) { r.RouteTableResourceID = resource("routeTables/new") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := previous.DeepCopy()
			current.FirstObservedTime = metav1.NewTime(start.Add(tc.gap))
			current.LastObservedTime = current.FirstObservedTime
			if tc.mutate != nil {
				tc.mutate(current)
			}
			want := current.DeepCopy()
			if !tc.wantRestart {
				want.FirstObservedTime = previous.FirstObservedTime
			}
			result := ValidationResult{missingRouteTableJoin: current}
			status := &coreapi.ServiceProviderClusterStatus{MissingRouteTableJoin: previous.DeepCopy()}
			(&ControlPlaneIdentitiesPermissionsClusterValidation{}).RecordResult(result, status)
			require.Nil(t, status.MissingRouteTableJoin, "a check while recording is off breaks the streak")
			status.MissingRouteTableJoin = previous.DeepCopy()
			(&ControlPlaneIdentitiesPermissionsClusterValidation{recordMissingRouteTableJoin: true}).RecordResult(result, status)
			require.Equal(t, want, status.MissingRouteTableJoin)
		})
	}
}

func TestMissingRouteTableJoinConfirmed(t *testing.T) {
	const grace = 10 * time.Minute
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	resource := func(suffix string) *azcorearm.ResourceID {
		return metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/customer/providers/" + suffix))
	}
	for _, tc := range []struct {
		name     string
		lasted   time.Duration
		age      time.Duration
		deleting bool
		want     bool
	}{
		{name: "whole grace period", lasted: grace, want: true},
		{name: "one second short of the grace period", lasted: grace - time.Second},
		{name: "oldest usable check", lasted: grace, age: 2 * time.Minute, want: true},
		{name: "check too old", lasted: grace, age: 2*time.Minute + time.Second},
		{name: "check from the future", lasted: grace, age: -time.Second},
		{name: "cluster deletion requested", lasted: grace, deleting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &coreapi.Cluster{}
			cluster.ID = resource("Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster")
			platform := &cluster.CustomerProperties.Platform
			platform.ManagedResourceGroup = "managed"
			platform.SubnetID = resource("Microsoft.Network/virtualNetworks/net/subnets/nodes")
			identities := &platform.OperatorsAuthentication.UserAssignedIdentities
			identities.ServiceManagedIdentity = resource("Microsoft.ManagedIdentity/userAssignedIdentities/service")
			ccm := resource("Microsoft.ManagedIdentity/userAssignedIdentities/ccm")
			identities.ControlPlaneOperators = map[string]*azcorearm.ResourceID{string(azure.ClusterOperatorIdentifierCloudControllerManager): ccm}
			if tc.deleting {
				cluster.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: now}
			}
			op := &coreapi.Operation{
				OperationID: metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/providers/Microsoft.RedHatOpenShift/locations/test/hcpOperationStatuses/op")),
				ExternalID:  cluster.ID, TenantID: "tenant",
			}
			record := &coreapi.MissingRouteTableJoin{
				OperationID: "op", TenantID: "tenant", IdentityResourceID: ccm, SubnetResourceID: platform.SubnetID,
				RouteTableResourceID: resource("Microsoft.Network/routeTables/routes"), SoleMissingPermission: true,
				FirstObservedTime: metav1.NewTime(now.Add(-tc.lasted)), LastObservedTime: metav1.NewTime(now.Add(-tc.age)),
			}
			require.Equal(t, tc.want, MissingRouteTableJoinConfirmed(record, op, cluster, now, grace))
		})
	}
}
