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

package v20240610preview

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/internal/api/coreapi"
	"github.com/Azure/ARO-HCP/internal/api/metadataapi"
)

// TestClusterZeroValueRoundTripThroughJSON verifies that explicit zero values
// for autoscaling fields survive a GET-then-PUT round-trip through JSON.
//
// SetDefaultValuesCluster replaces an omitted maxPodGracePeriodSeconds,
// maxNodeProvisionTimeSeconds, or podPriorityThreshold with a non-zero default.
// Outbound conversion must emit the zero so a later PUT does not replace it.
//
// Round-trip: internal -> external -> JSON -> external -> defaults -> internal
func TestClusterZeroValueRoundTripThroughJSON(t *testing.T) {
	tests := []struct {
		name  string
		setup func() *coreapi.Cluster
		check func(t *testing.T, result *coreapi.Cluster)
	}{
		{
			name: "MaxPodGracePeriodSeconds zero must survive round-trip",
			setup: func() *coreapi.Cluster {
				c := newBaselineInternalCluster()
				c.CustomerProperties.Autoscaling.MaxPodGracePeriodSeconds = 0
				return c
			},
			check: func(t *testing.T, c *coreapi.Cluster) {
				if c.CustomerProperties.Autoscaling.MaxPodGracePeriodSeconds != 0 {
					t.Errorf("MaxPodGracePeriodSeconds: got %d, want 0",
						c.CustomerProperties.Autoscaling.MaxPodGracePeriodSeconds)
				}
			},
		},
		{
			name: "MaxNodeProvisionTimeSeconds zero must survive round-trip",
			setup: func() *coreapi.Cluster {
				c := newBaselineInternalCluster()
				c.CustomerProperties.Autoscaling.MaxNodeProvisionTimeSeconds = 0
				return c
			},
			check: func(t *testing.T, c *coreapi.Cluster) {
				if c.CustomerProperties.Autoscaling.MaxNodeProvisionTimeSeconds != 0 {
					t.Errorf("MaxNodeProvisionTimeSeconds: got %d, want 0",
						c.CustomerProperties.Autoscaling.MaxNodeProvisionTimeSeconds)
				}
			},
		},
		{
			name: "PodPriorityThreshold zero must survive round-trip",
			setup: func() *coreapi.Cluster {
				c := newBaselineInternalCluster()
				c.CustomerProperties.Autoscaling.PodPriorityThreshold = 0
				return c
			},
			check: func(t *testing.T, c *coreapi.Cluster) {
				if c.CustomerProperties.Autoscaling.PodPriorityThreshold != 0 {
					t.Errorf("PodPriorityThreshold: got %d, want 0",
						c.CustomerProperties.Autoscaling.PodPriorityThreshold)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := tt.setup()
			result := jsonRoundTripCluster(t, original)
			tt.check(t, result)
		})
	}
}

// jsonRoundTripCluster simulates a GET-then-PUT cycle through JSON.
// This is the path where PtrOrNil data loss manifests:
//
//	internal -> NewCluster -> JSON marshal ->
//	JSON unmarshal -> SetDefaultValuesCluster -> ConvertToInternal
func jsonRoundTripCluster(t *testing.T, original *coreapi.Cluster) *coreapi.Cluster {
	t.Helper()
	v := version{}
	ext := v.NewCluster(original)

	jsonBytes, err := json.Marshal(ext)
	require.NoError(t, err)

	newExt := &HcpOpenShiftCluster{}
	require.NoError(t, json.Unmarshal(jsonBytes, newExt))
	SetDefaultValuesCluster(newExt)

	result, err := newExt.ConvertToInternal(nil)
	require.NoError(t, err, "failed to convert round-tripped cluster to internal")
	return result
}

// newBaselineInternalCluster creates a cluster this API version can convert.
// Test cases mutate specific autoscaling fields to zero before round-tripping.
func newBaselineInternalCluster() *coreapi.Cluster {
	return &coreapi.Cluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID: metadataapi.Must(azcorearm.ParseResourceID(strings.ToLower("/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/myRg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/myCluster"))),
		},
		TrackedResource: coreapi.TrackedResource{
			Resource: coreapi.Resource{
				ID:   metadataapi.Must(azcorearm.ParseResourceID(strings.ToLower("/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/myRg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/myCluster"))),
				Name: "myCluster",
				Type: "Microsoft.RedHatOpenShift/hcpOpenShiftClusters",
			},
			Location: "eastus",
		},
		CustomerProperties: coreapi.ClusterCustomerProperties{
			Version: coreapi.VersionProfile{
				ID:           "4.15.1",
				ChannelGroup: "stable",
			},
			Network: coreapi.NetworkProfile{
				NetworkType: metadataapi.NetworkTypeOVNKubernetes,
				PodCIDR:     "10.128.0.0/14",
				ServiceCIDR: "172.30.0.0/16",
				MachineCIDR: "10.0.0.0/16",
				HostPrefix:  23,
			},
			API: coreapi.CustomerAPIProfile{
				Visibility: metadataapi.VisibilityPublic,
			},
			Platform: coreapi.CustomerPlatformProfile{
				OutboundType: metadataapi.OutboundTypeLoadBalancer,
				SubnetID:     metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/myRg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/subnet")),
			},
			Autoscaling: coreapi.ClusterAutoscalingProfile{
				MaxNodesTotal:               100,
				MaxPodGracePeriodSeconds:    600,
				MaxNodeProvisionTimeSeconds: 900,
				PodPriorityThreshold:        -10,
			},
			NodeDrainTimeoutMinutes: 30,
			Etcd: coreapi.EtcdProfile{
				DataEncryption: coreapi.EtcdDataEncryptionProfile{
					KeyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypePlatformManaged,
				},
			},
			ClusterImageRegistry: coreapi.ClusterImageRegistryProfile{
				State: metadataapi.ClusterImageRegistryStateEnabled,
			},
		},
	}
}
