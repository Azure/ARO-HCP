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

package admission

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/blang/semver/v4"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/api/operation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	utilsclock "k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestAdmitNodePoolNotDeleting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		op       operation.Type
		deleting bool
	}{
		{name: "create", op: operation.Create},
		{name: "failed update", op: operation.Update},
		{name: "failed deletion update", op: operation.Update, deleting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var oldObj *coreapi.NodePool
			if tc.op == operation.Update {
				oldObj = &coreapi.NodePool{Properties: coreapi.NodePoolProperties{ProvisioningState: coreapi.ProvisioningStateFailed}}
				if tc.deleting {
					oldObj.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				}
			}
			// The stored object, not the incoming object, carries deletion intent.
			errs := AdmitNodePool(t.Context(), &NodePoolAdmissionContext{Cluster: &coreapi.Cluster{}}, operation.Operation{Type: tc.op}, &coreapi.NodePool{}, oldObj)
			if tc.deleting {
				require.Equal(t, field.ErrorList{field.Forbidden(field.NewPath(""), "node pool is being deleted and cannot be updated")}, errs)
			} else {
				require.Empty(t, errs)
			}
		})
	}
}

func TestMutateNodePool(t *testing.T) {
	const (
		clusterSubnet  = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/cluster-vnet/subnets/cluster-subnet"
		nodePoolSubnet = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/np-vnet/subnets/np-subnet"
	)

	parseID := func(s string) *azcorearm.ResourceID {
		return metadataapi.Must(azcorearm.ParseResourceID(s))
	}

	admissionContextWithClusterSubnet := func(subnetID string) *NodePoolAdmissionContext {
		c := &coreapi.Cluster{}
		if subnetID != "" {
			c.CustomerProperties.Platform.SubnetID = parseID(subnetID)
		}
		return &NodePoolAdmissionContext{Clock: utilsclock.RealClock{}, Cluster: c}
	}

	nodePoolWithSubnet := func(subnetID string) *coreapi.NodePool {
		np := &coreapi.NodePool{}
		if subnetID != "" {
			np.Properties.Platform.SubnetID = parseID(subnetID)
		}
		return np
	}

	tests := []struct {
		name             string
		op               operation.Type
		admissionContext *NodePoolAdmissionContext
		oldObj           *coreapi.NodePool // nil for create
		newObj           *coreapi.NodePool
		expected         *coreapi.NodePool
	}{
		{
			name:             "create: nil nodepool subnet defaults to cluster subnet",
			op:               operation.Create,
			admissionContext: admissionContextWithClusterSubnet(clusterSubnet),
			oldObj:           nil,
			newObj:           nodePoolWithSubnet(""),
			expected:         nodePoolWithSubnet(clusterSubnet),
		},
		{
			name:             "create: nodepool subnet preserved when set",
			op:               operation.Create,
			admissionContext: admissionContextWithClusterSubnet(clusterSubnet),
			oldObj:           nil,
			newObj:           nodePoolWithSubnet(nodePoolSubnet),
			expected:         nodePoolWithSubnet(nodePoolSubnet),
		},
		{
			name:             "update: nil nodepool subnet not defaulted",
			op:               operation.Update,
			admissionContext: admissionContextWithClusterSubnet(clusterSubnet),
			oldObj:           nodePoolWithSubnet(clusterSubnet),
			newObj:           nodePoolWithSubnet(""),
			expected:         nodePoolWithSubnet(""),
		},
		{
			name:             "update: nodepool subnet preserved when set",
			op:               operation.Update,
			admissionContext: admissionContextWithClusterSubnet(clusterSubnet),
			oldObj:           nodePoolWithSubnet(nodePoolSubnet),
			newObj:           nodePoolWithSubnet(nodePoolSubnet),
			expected:         nodePoolWithSubnet(nodePoolSubnet),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := MutateNodePool(
				context.Background(),
				tt.admissionContext,
				operation.Operation{Type: tt.op},
				tt.newObj,
				tt.oldObj,
			)
			require.Empty(t, errs)
			// Clear the deadline before comparison — it's time-dependent and tested separately.
			tt.newObj.ServiceProviderProperties.CreateOperationCompletionDeadline = nil
			tt.newObj.ServiceProviderProperties.UpdateOperationCompletionDeadline = nil
			assertNodePoolEqual(t, tt.expected, tt.newObj)
		})
	}
}

func TestMutateNodePoolCreateOperationCompletionDeadline(t *testing.T) {
	afecRegistered := &coreapi.Subscription{
		Properties: &coreapi.SubscriptionProperties{
			RegisteredFeatures: &[]coreapi.Feature{
				{
					Name:  ptr.To(metadataapi.FeatureExperimentalReleaseFeatures),
					State: ptr.To("Registered"),
				},
			},
		},
	}
	noAFEC := &coreapi.Subscription{
		Properties: &coreapi.SubscriptionProperties{},
	}

	fixedNow, _ := time.Parse(time.RFC3339, "2025-01-15T10:00:00Z")
	fakeClock := clocktesting.NewFakePassiveClock(fixedNow)

	tests := []struct {
		name             string
		subscription     *coreapi.Subscription
		tags             map[string]string
		op               operation.Operation
		expectErrors     []utils.ExpectedError
		expectDeadline   bool
		expectedDuration time.Duration
	}{
		{
			name:             "CREATE defaults to 60 minutes",
			subscription:     noAFEC,
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 60 * time.Minute,
		},
		{
			name:         "UPDATE does not set deadline",
			subscription: noAFEC,
			op:           operation.Operation{Type: operation.Update},
		},
		{
			name:             "AFEC registered with max-creation-duration tag overrides default",
			subscription:     afecRegistered,
			tags:             map[string]string{metadataapi.TagNodePoolMaxCreationDuration: "19m"},
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 19 * time.Minute,
		},
		{
			name:             "AFEC registered without tag uses default",
			subscription:     afecRegistered,
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 60 * time.Minute,
		},
		{
			name:             "no AFEC ignores max-creation-duration tag, uses default",
			subscription:     noAFEC,
			tags:             map[string]string{metadataapi.TagNodePoolMaxCreationDuration: "19m"},
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 60 * time.Minute,
		},
		{
			name:         "AFEC registered with invalid duration value",
			subscription: afecRegistered,
			tags:         map[string]string{metadataapi.TagNodePoolMaxCreationDuration: "not-a-duration"},
			op:           operation.Operation{Type: operation.Create},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "tags", Message: "must be a valid Go duration string"},
			},
		},
		{
			name:             "AFEC registered with unrecognized experimental nodepool tag",
			subscription:     afecRegistered,
			tags:             map[string]string{"aro-hcp.experimental.nodepool.unknown": "value"},
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 60 * time.Minute,
			expectErrors: []utils.ExpectedError{
				{FieldPath: "tags", Message: "unrecognized experimental tag"},
			},
		},
		{
			name:             "nil subscription still sets default deadline",
			subscription:     nil,
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 60 * time.Minute,
		},
		{
			name:             "AFEC registered with empty string tag uses default",
			subscription:     afecRegistered,
			tags:             map[string]string{metadataapi.TagNodePoolMaxCreationDuration: ""},
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 60 * time.Minute,
		},
		{
			name:             "AFEC registered with case insensitive tag key",
			subscription:     afecRegistered,
			tags:             map[string]string{"ARO-HCP.Experimental.Nodepool.Max-Creation-Duration": "25m"},
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 25 * time.Minute,
		},
		{
			name:             "AFEC registered with compound duration",
			subscription:     afecRegistered,
			tags:             map[string]string{metadataapi.TagNodePoolMaxCreationDuration: "1h30m"},
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 90 * time.Minute,
		},
		{
			name:             "AFEC registered with unrecognized experimental tag in mixed case",
			subscription:     afecRegistered,
			tags:             map[string]string{"ARO-HCP.Experimental.Nodepool.Unknown-Feature": "value"},
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 60 * time.Minute,
			expectErrors: []utils.ExpectedError{
				{FieldPath: "tags", Message: "unrecognized experimental tag"},
			},
		},
		{
			name:             "non-experimental tags are ignored",
			subscription:     afecRegistered,
			tags:             map[string]string{"environment": "dev", "team": "platform"},
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 60 * time.Minute,
		},
		{
			name:             "valid tag alongside unrecognized experimental tag fails",
			subscription:     afecRegistered,
			tags:             map[string]string{metadataapi.TagNodePoolMaxCreationDuration: "19m", "aro-hcp.experimental.nodepool.unknown": "value"},
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 19 * time.Minute,
			expectErrors: []utils.ExpectedError{
				{FieldPath: "tags", Message: "unrecognized experimental tag"},
			},
		},
		{
			name:             "no AFEC ignores unrecognized experimental nodepool tags",
			subscription:     noAFEC,
			tags:             map[string]string{"aro-hcp.experimental.nodepool.unknown": "value"},
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 60 * time.Minute,
		},
		{
			name:         "AFEC registered with duration less than one minute is rejected",
			subscription: afecRegistered,
			tags:         map[string]string{metadataapi.TagNodePoolMaxCreationDuration: "30s"},
			op:           operation.Operation{Type: operation.Create},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "tags", Message: "must be at least 1m0s"},
			},
		},
		{
			name:         "AFEC registered with zero duration is rejected",
			subscription: afecRegistered,
			tags:         map[string]string{metadataapi.TagNodePoolMaxCreationDuration: "0s"},
			op:           operation.Operation{Type: operation.Create},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "tags", Message: "must be at least 1m0s"},
			},
		},
		{
			name:         "AFEC registered with negative duration is rejected",
			subscription: afecRegistered,
			tags:         map[string]string{metadataapi.TagNodePoolMaxCreationDuration: "-5m"},
			op:           operation.Operation{Type: operation.Create},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "tags", Message: "must be at least 1m0s"},
			},
		},
		{
			name:             "AFEC registered with exactly one minute is accepted",
			subscription:     afecRegistered,
			tags:             map[string]string{metadataapi.TagNodePoolMaxCreationDuration: "1m"},
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: time.Minute,
		},
		{
			name:             "AFEC registered with disk encryption set permissions validation tag on create is recognized",
			subscription:     afecRegistered,
			tags:             map[string]string{metadataapi.TagNodePoolValidateDiskEncryptionSetPermissions: "true"},
			op:               operation.Operation{Type: operation.Create},
			expectDeadline:   true,
			expectedDuration: 60 * time.Minute,
		},
		{
			name:         "AFEC registered with disk encryption set permissions validation tag on update is recognized",
			subscription: afecRegistered,
			tags:         map[string]string{metadataapi.TagNodePoolValidateDiskEncryptionSetPermissions: "true"},
			op:           operation.Operation{Type: operation.Update},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodePool := &coreapi.NodePool{
				TrackedResource: coreapi.TrackedResource{
					Tags: tt.tags,
				},
			}
			admissionContext := &NodePoolAdmissionContext{
				Clock:            fakeClock,
				Subscription:     tt.subscription,
				OriginalNodePool: nodePool.DeepCopy(),
				Cluster:          &coreapi.Cluster{},
			}
			errs := MutateNodePool(context.Background(), admissionContext, tt.op, nodePool, nil)

			utils.VerifyErrorsMatch(t, tt.expectErrors, errs)

			if !tt.expectDeadline {
				if nodePool.ServiceProviderProperties.CreateOperationCompletionDeadline != nil {
					t.Errorf("expected no deadline, got %v", nodePool.ServiceProviderProperties.CreateOperationCompletionDeadline)
				}
				return
			}

			deadline := nodePool.ServiceProviderProperties.CreateOperationCompletionDeadline
			if deadline == nil {
				t.Fatal("expected deadline to be set, got nil")
			}

			expected := fixedNow.Add(tt.expectedDuration)
			if !deadline.Time.Equal(expected) {
				t.Errorf("expected deadline %v, got %v", expected, deadline.Time)
			}
		})
	}
}

func TestMutateNodePoolMarketplaceImage(t *testing.T) {
	afecRegistered := &coreapi.Subscription{
		Properties: &coreapi.SubscriptionProperties{
			RegisteredFeatures: &[]coreapi.Feature{
				{
					Name:  ptr.To(metadataapi.FeatureExperimentalReleaseFeatures),
					State: ptr.To("Registered"),
				},
			},
		},
	}
	noAFEC := &coreapi.Subscription{
		Properties: &coreapi.SubscriptionProperties{},
	}

	const validURN = "azureopenshift:aro4:aro_5-0_x64_gen2:10.2.20260423"

	fixedNow, _ := time.Parse(time.RFC3339, "2025-01-15T10:00:00Z")
	fakeClock := clocktesting.NewFakePassiveClock(fixedNow)

	tests := []struct {
		name         string
		subscription *coreapi.Subscription
		tags         map[string]string
		op           operation.Operation
		expectErrors []utils.ExpectedError
		expected     *coreapi.MarketplaceImage
	}{
		{
			name:         "CREATE with AFEC and a valid URN sets the image",
			subscription: afecRegistered,
			tags:         map[string]string{metadataapi.TagNodePoolMarketplaceImage: validURN},
			op:           operation.Operation{Type: operation.Create},
			expected: &coreapi.MarketplaceImage{
				Publisher: "azureopenshift",
				Offer:     "aro4",
				SKU:       "aro_5-0_x64_gen2",
				Version:   "10.2.20260423",
			},
		},
		{
			name:         "CREATE without AFEC ignores the tag",
			subscription: noAFEC,
			tags:         map[string]string{metadataapi.TagNodePoolMarketplaceImage: validURN},
			op:           operation.Operation{Type: operation.Create},
		},
		{
			name:         "CREATE with a nil subscription ignores the tag",
			subscription: nil,
			tags:         map[string]string{metadataapi.TagNodePoolMarketplaceImage: validURN},
			op:           operation.Operation{Type: operation.Create},
		},
		{
			name:         "UPDATE ignores the tag",
			subscription: afecRegistered,
			tags:         map[string]string{metadataapi.TagNodePoolMarketplaceImage: validURN},
			op:           operation.Operation{Type: operation.Update},
		},
		{
			name:         "CREATE with AFEC and no tag leaves the image nil",
			subscription: afecRegistered,
			op:           operation.Operation{Type: operation.Create},
		},
		{
			name:         "CREATE with AFEC and an empty tag value leaves the image nil",
			subscription: afecRegistered,
			tags:         map[string]string{metadataapi.TagNodePoolMarketplaceImage: ""},
			op:           operation.Operation{Type: operation.Create},
		},
		{
			name:         "CREATE with AFEC and a case insensitive tag key sets the image",
			subscription: afecRegistered,
			tags:         map[string]string{"ARO-HCP.Experimental.Nodepool.Marketplace-Image": validURN},
			op:           operation.Operation{Type: operation.Create},
			expected: &coreapi.MarketplaceImage{
				Publisher: "azureopenshift",
				Offer:     "aro4",
				SKU:       "aro_5-0_x64_gen2",
				Version:   "10.2.20260423",
			},
		},
		{
			name:         "CREATE with AFEC and a URN with fewer than four segments is rejected",
			subscription: afecRegistered,
			tags:         map[string]string{metadataapi.TagNodePoolMarketplaceImage: "azureopenshift:aro4:aro_5-0_x64_gen2"},
			op:           operation.Operation{Type: operation.Create},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "tags", Message: "must be a valid marketplace image URN"},
			},
		},
		{
			name:         "CREATE with AFEC and an empty version segment is rejected",
			subscription: afecRegistered,
			tags:         map[string]string{metadataapi.TagNodePoolMarketplaceImage: "azureopenshift:aro4:aro_5-0_x64_gen2:"},
			op:           operation.Operation{Type: operation.Create},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "tags", Message: "must be a valid marketplace image URN"},
			},
		},
		{
			name:         "CREATE with AFEC and too many segments is rejected",
			subscription: afecRegistered,
			tags:         map[string]string{metadataapi.TagNodePoolMarketplaceImage: validURN + ":extra"},
			op:           operation.Operation{Type: operation.Create},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "tags", Message: "must be a valid marketplace image URN"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodePool := &coreapi.NodePool{
				TrackedResource: coreapi.TrackedResource{
					Tags: tt.tags,
				},
			}
			admissionContext := &NodePoolAdmissionContext{
				Clock:            fakeClock,
				Subscription:     tt.subscription,
				OriginalNodePool: nodePool.DeepCopy(),
				Cluster:          &coreapi.Cluster{},
			}
			errs := MutateNodePool(context.Background(), admissionContext, tt.op, nodePool, nil)

			utils.VerifyErrorsMatch(t, tt.expectErrors, errs)

			got := nodePool.ServiceProviderProperties.MarketplaceImage
			if tt.expected == nil {
				if got != nil {
					t.Fatalf("expected no marketplace image, got %#v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("expected a marketplace image, got nil")
			}
			if diff := cmp.Diff(tt.expected, got); diff != "" {
				t.Errorf("marketplace image mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestAdmitNodePool_SubnetVNet(t *testing.T) {
	const (
		clusterSubnet       = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/cluster-vnet/subnets/cluster-subnet"
		sameVNetSubnet      = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/cluster-vnet/subnets/np-subnet"
		differentVNetSubnet = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/other-vnet/subnets/np-subnet"
	)

	parseID := func(s string) *azcorearm.ResourceID {
		return metadataapi.Must(azcorearm.ParseResourceID(s))
	}

	cluster := &coreapi.Cluster{
		CustomerProperties: coreapi.ClusterCustomerProperties{
			Platform: coreapi.CustomerPlatformProfile{SubnetID: parseID(clusterSubnet)},
			Version:  coreapi.VersionProfile{ChannelGroup: "stable"},
		},
	}

	nodePoolWithSubnet := func(subnetID string) *coreapi.NodePool {
		np := &coreapi.NodePool{
			Properties: coreapi.NodePoolProperties{
				Version: coreapi.NodePoolVersionProfile{ChannelGroup: "stable"},
			},
		}
		if subnetID != "" {
			np.Properties.Platform.SubnetID = parseID(subnetID)
		}
		return np
	}

	newAdmissionContext := func(withServiceProvider bool) *NodePoolAdmissionContext {
		admissionContext := &NodePoolAdmissionContext{
			Cluster: cluster,
		}
		if withServiceProvider {
			version := semver.MustParse("4.14.0")
			admissionContext.ServiceProviderNodePool = &coreapi.ServiceProviderNodePool{
				Spec: coreapi.ServiceProviderNodePoolSpec{
					NodePoolVersion: coreapi.ServiceProviderNodePoolSpecVersion{
						DesiredVersion: &version,
					},
				},
				Status: coreapi.ServiceProviderNodePoolStatus{
					NodePoolVersion: coreapi.ServiceProviderNodePoolStatusVersion{
						ActiveVersions: []coreapi.ServiceProviderNodePoolActiveVersion{
							{Version: &version},
						},
					},
				},
			}
			admissionContext.ServiceProviderCluster = &coreapi.ServiceProviderCluster{
				Status: coreapi.ServiceProviderClusterStatus{
					ControlPlaneVersion: coreapi.ServiceProviderClusterStatusVersion{
						ActiveVersions: []coreapi.ServiceProviderClusterActiveVersion{
							{Version: &version},
						},
					},
				},
			}
		}
		return admissionContext
	}

	tests := []struct {
		name             string
		op               operation.Type
		newObj           *coreapi.NodePool
		oldObj           *coreapi.NodePool
		admissionContext *NodePoolAdmissionContext
		expectErrors     []utils.ExpectedError
	}{
		{
			name:             "create: subnet matches cluster subnet (same cluster reuse allowed)",
			op:               operation.Create,
			newObj:           nodePoolWithSubnet(clusterSubnet),
			admissionContext: newAdmissionContext(false),
			expectErrors:     []utils.ExpectedError{},
		},
		{
			name:             "create: subnet in same VNet allowed",
			op:               operation.Create,
			newObj:           nodePoolWithSubnet(sameVNetSubnet),
			admissionContext: newAdmissionContext(false),
			expectErrors:     []utils.ExpectedError{},
		},
		{
			name:             "create: subnet in different VNet rejected",
			op:               operation.Create,
			newObj:           nodePoolWithSubnet(differentVNetSubnet),
			admissionContext: newAdmissionContext(false),
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.platform.subnetId", Message: "must belong to the same VNet as the parent cluster VNet"},
			},
		},
		{
			name:             "update: unchanged subnet in different VNet not re-validated",
			op:               operation.Update,
			oldObj:           nodePoolWithSubnet(differentVNetSubnet),
			newObj:           nodePoolWithSubnet(differentVNetSubnet),
			admissionContext: newAdmissionContext(true),
			expectErrors:     []utils.ExpectedError{},
		},
		{
			name:             "update: subnet changed to different VNet rejected",
			op:               operation.Update,
			oldObj:           nodePoolWithSubnet(sameVNetSubnet),
			newObj:           nodePoolWithSubnet(differentVNetSubnet),
			admissionContext: newAdmissionContext(true),
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.platform.subnetId", Message: "must belong to the same VNet as the parent cluster VNet"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := AdmitNodePool(context.Background(), tt.admissionContext, operation.Operation{Type: tt.op}, tt.newObj, tt.oldObj)
			utils.VerifyErrorsMatch(t, tt.expectErrors, errs)
		})
	}
}

func TestAdmitNodePool_OSDiskEncryptionSet(t *testing.T) {
	const (
		managedResourceGroup    = "managed-rg"
		encryptionSetOutsideMRG = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Compute/diskEncryptionSets/des1"
		encryptionSetInsideMRG  = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/managed-rg/providers/Microsoft.Compute/diskEncryptionSets/des2"
	)

	parseID := func(s string) *azcorearm.ResourceID {
		return metadataapi.Must(azcorearm.ParseResourceID(s))
	}

	cluster := &coreapi.Cluster{
		CustomerProperties: coreapi.ClusterCustomerProperties{
			Platform: coreapi.CustomerPlatformProfile{ManagedResourceGroup: managedResourceGroup},
			Version:  coreapi.VersionProfile{ChannelGroup: "stable"},
		},
	}

	nodePoolWithEncryptionSetID := func(encryptionSetID string) *coreapi.NodePool {
		np := &coreapi.NodePool{
			Properties: coreapi.NodePoolProperties{
				Version: coreapi.NodePoolVersionProfile{ChannelGroup: "stable"},
			},
		}
		if encryptionSetID != "" {
			np.Properties.Platform.OSDisk.EncryptionSetID = parseID(encryptionSetID)
		}
		return np
	}

	admissionContext := &NodePoolAdmissionContext{Cluster: cluster}

	tests := []struct {
		name         string
		op           operation.Type
		newObj       *coreapi.NodePool
		oldObj       *coreapi.NodePool
		expectErrors []utils.ExpectedError
	}{
		{
			name:         "create: no encryption set is valid",
			op:           operation.Create,
			newObj:       nodePoolWithEncryptionSetID(""),
			expectErrors: []utils.ExpectedError{},
		},
		{
			name:         "create: encryption set outside managed resource group allowed",
			op:           operation.Create,
			newObj:       nodePoolWithEncryptionSetID(encryptionSetOutsideMRG),
			expectErrors: []utils.ExpectedError{},
		},
		{
			name:   "create: encryption set in managed resource group rejected",
			op:     operation.Create,
			newObj: nodePoolWithEncryptionSetID(encryptionSetInsideMRG),
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.platform.osDisk.encryptionSetId", Message: "must not be the same resource group name"},
			},
		},
		{
			name:         "update: unchanged encryption set outside managed resource group allowed",
			op:           operation.Update,
			oldObj:       nodePoolWithEncryptionSetID(encryptionSetOutsideMRG),
			newObj:       nodePoolWithEncryptionSetID(encryptionSetOutsideMRG),
			expectErrors: []utils.ExpectedError{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := AdmitNodePool(context.Background(), admissionContext, operation.Operation{Type: tt.op}, tt.newObj, tt.oldObj)
			utils.VerifyErrorsMatch(t, tt.expectErrors, errs)
		})
	}
}

// assertNodePoolEqual compares node pools via their JSON representations so
// that pointers to types with unexported fields (e.g. *azcorearm.ResourceID)
// are compared by their externally-visible state.
func assertNodePoolEqual(t *testing.T, expected, actual *coreapi.NodePool) {
	t.Helper()
	expectedJSON, err := json.MarshalIndent(expected, "", "  ")
	require.NoError(t, err)
	actualJSON, err := json.MarshalIndent(actual, "", "  ")
	require.NoError(t, err)
	assert.Equal(t, string(expectedJSON), string(actualJSON))
}

func TestAdmitNodePool_VersionValidation(t *testing.T) {
	tests := []struct {
		name            string
		newVersion      string
		activeVersions  []string // current active versions in ServiceProviderNodePool (first is highest)
		clusterVersions []string // active versions in ServiceProviderCluster (first is highest)
		desiredVersion  string   // desired version in ServiceProviderNodePool.Spec
		expectErrors    []utils.ExpectedError
	}{
		{
			name:            "valid z-stream upgrade",
			activeVersions:  []string{"4.17.0"},
			newVersion:      "4.17.1",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "4.17.0",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "valid y-stream upgrade",
			activeVersions:  []string{"4.17.0"},
			newVersion:      "4.18.0",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "4.17.0",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "same version as desired skips validation",
			activeVersions:  []string{"4.17.0"},
			newVersion:      "4.17.0",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "4.17.0",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "z-stream downgrade within skew succeeds",
			activeVersions:  []string{"4.18.5"},
			newVersion:      "4.18.2",
			clusterVersions: []string{"4.18.5"},
			desiredVersion:  "4.18.5",
		},
		{
			name:            "y-stream downgrade succeeds",
			activeVersions:  []string{"4.18.0"},
			newVersion:      "4.17.0",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "4.18.0",
		},
		{
			name:            "cross-major downgrade succeeds without AFEC",
			activeVersions:  []string{"5.0.1"},
			newVersion:      "4.22.0",
			clusterVersions: []string{"5.0.1"},
			desiredVersion:  "5.0.1",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "cross-major downgrade to unsupported minor fails",
			activeVersions:  []string{"5.0.1"},
			newVersion:      "4.20.0",
			clusterVersions: []string{"5.0.1"},
			desiredVersion:  "5.0.1",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "not allowed to coexist with a different-major control plane"},
			},
		},
		{
			name:            "cross-major downgrade to incompatible CP minor fails",
			activeVersions:  []string{"5.0.1"},
			newVersion:      "4.23.0",
			clusterVersions: []string{"5.0.1"},
			desiredVersion:  "5.0.1",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "cannot coexist with control plane version"},
			},
		},
		{
			name:            "downgrade at N-2 boundary succeeds (4.21 to 4.19)",
			activeVersions:  []string{"4.21.5"},
			newVersion:      "4.19.0",
			clusterVersions: []string{"4.21.5"},
			desiredVersion:  "4.21.5",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "downgrade beyond N-2 fails",
			activeVersions:  []string{"4.21.5"},
			newVersion:      "4.18.0",
			clusterVersions: []string{"4.21.5"},
			desiredVersion:  "4.21.5",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "must be within 2 minor versions"},
			},
		},
		{
			name:            "major version change allowed without AFEC",
			activeVersions:  []string{"4.22.0"},
			newVersion:      "5.0.0",
			clusterVersions: []string{"5.0.0"},
			desiredVersion:  "4.22.0",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "valid major upgrade 4.23 to 5.1",
			activeVersions:  []string{"4.23.0"},
			newVersion:      "5.1.0",
			clusterVersions: []string{"5.1.0"},
			desiredVersion:  "4.23.0",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "invalid major upgrade 4.22 to 5.1",
			activeVersions:  []string{"4.22.0"},
			newVersion:      "5.1.0",
			clusterVersions: []string{"5.1.0"},
			desiredVersion:  "4.22.0",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "4.22 can only upgrade to 5.0"},
			},
		},
		{
			name:            "invalid major upgrade 4.23 to 5.0",
			activeVersions:  []string{"4.23.0"},
			newVersion:      "5.0.0",
			clusterVersions: []string{"5.0.0"},
			desiredVersion:  "4.23.0",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "4.23 can only upgrade to 5.1"},
			},
		},
		{
			name:            "invalid major upgrade 4.20 not supported",
			activeVersions:  []string{"4.20.0"},
			newVersion:      "5.0.0",
			clusterVersions: []string{"5.0.0"},
			desiredVersion:  "4.20.0",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "major version upgrades are not supported"},
			},
		},
		{
			name:            "y-stream upgrade skipping two minor versions is allowed",
			activeVersions:  []string{"4.16.0"},
			newVersion:      "4.18.0",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "4.16.0",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "y-stream upgrade skipping three minor versions is rejected",
			activeVersions:  []string{"4.16.0"},
			newVersion:      "4.19.0",
			clusterVersions: []string{"4.19.0"},
			desiredVersion:  "4.16.0",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "skipping more than 2 minor versions"},
			},
		},
		{
			name:            "cannot exceed cluster version",
			activeVersions:  []string{"4.17.0"},
			newVersion:      "4.18.0",
			clusterVersions: []string{"4.17.5"},
			desiredVersion:  "4.17.0",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "cannot exceed control plane version"},
			},
		},
		{
			name:            "empty active versions allows any valid new version",
			activeVersions:  []string{},
			newVersion:      "4.18.0",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "empty active versions still validates against cluster",
			activeVersions:  []string{},
			newVersion:      "4.19.0",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "cannot exceed control plane version"},
			},
		},
		{
			name:            "empty new version skips validation",
			activeVersions:  []string{"4.17.0"},
			newVersion:      "",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "4.17.0",
			expectErrors:    []utils.ExpectedError{},
		},
		// Multi-element activeVersions tests
		{
			name:            "multi-active: upgrade skip uses lowest - fail",
			activeVersions:  []string{"4.18.0", "4.20.0"},
			newVersion:      "4.21.0",
			clusterVersions: []string{"4.21.0"},
			desiredVersion:  "4.18.0",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "skipping more than 2 minor versions"},
			},
		},
		{
			name:            "multi-active: upgrade within +2 of lowest - pass",
			activeVersions:  []string{"4.18.0", "4.20.0"},
			newVersion:      "4.20.5",
			clusterVersions: []string{"4.20.5"},
			desiredVersion:  "4.18.0",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "multi-active: mid-upgrade downgrade beyond N-2 - fail",
			activeVersions:  []string{"4.18.0", "4.20.0"},
			newVersion:      "4.17.0",
			clusterVersions: []string{"4.20.0"},
			desiredVersion:  "4.18.0",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "must be within 2 minor versions of control plane"},
			},
		},
		{
			name:            "multi-active: mid-upgrade downgrade within N-2 - pass",
			activeVersions:  []string{"4.18.0", "4.20.0"},
			newVersion:      "4.18.5",
			clusterVersions: []string{"4.20.0"},
			desiredVersion:  "4.18.0",
			expectErrors:    []utils.ExpectedError{},
		},
		// Cross-major downgrade: additional skew map entries
		{
			name:            "valid major downgrade 5.0 to 4.21",
			activeVersions:  []string{"5.0.1"},
			newVersion:      "4.21.0",
			clusterVersions: []string{"5.0.1"},
			desiredVersion:  "5.0.1",
			expectErrors:    []utils.ExpectedError{},
		},
		// Cross-major skew: same-major NP change when CP is different major
		{
			name:            "same-major NP change with cross-major CP - invalid skew",
			activeVersions:  []string{"4.22.0"},
			newVersion:      "4.15.0",
			clusterVersions: []string{"5.0.1"},
			desiredVersion:  "4.22.0",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "not allowed to coexist with a different-major control plane"},
			},
		},
		{
			name:            "same-major NP change with cross-major CP - allowed without AFEC",
			activeVersions:  []string{"4.22.0"},
			newVersion:      "4.21.0",
			clusterVersions: []string{"5.0.1"},
			desiredVersion:  "4.22.0",
			expectErrors:    []utils.ExpectedError{},
		},
		// Multi-version CP: N-2 skew uses highest CP version
		{
			name:            "multi-CP: N-2 skew checked against highest CP version",
			activeVersions:  []string{"4.21.0"},
			newVersion:      "4.18.0",
			clusterVersions: []string{"4.20.0", "4.21.0"},
			desiredVersion:  "4.21.0",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "must be within 2 minor versions"},
			},
		},
		{
			name:            "multi-CP: N-2 boundary passes against highest CP version",
			activeVersions:  []string{"4.21.0"},
			newVersion:      "4.19.0",
			clusterVersions: []string{"4.20.0", "4.21.0"},
			desiredVersion:  "4.21.0",
			expectErrors:    []utils.ExpectedError{},
		},
		// Empty activeVersions with desired below CP
		{
			name:            "empty active versions with desired below CP - pass",
			activeVersions:  []string{},
			newVersion:      "4.17.0",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "version already in active versions skips validation",
			activeVersions:  []string{"4.18.0", "4.17.0"},
			newVersion:      "4.18.0",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "4.18.0",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "X.Y format without patch is rejected",
			activeVersions:  []string{"4.17.0"},
			newVersion:      "4.18",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "4.17.0",
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "invalid node pool version format"},
			},
		},
		{
			name:            "prerelease version upgrade is valid",
			activeVersions:  []string{"4.17.0"},
			newVersion:      "4.18.0-rc.1",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "4.17.0",
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "nightly version upgrade is valid",
			activeVersions:  []string{"4.17.0"},
			newVersion:      "4.18.0-0.nightly-2024-01-15-123456",
			clusterVersions: []string{"4.18.0"},
			desiredVersion:  "4.17.0",
			expectErrors:    []utils.ExpectedError{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newNodePool := &coreapi.NodePool{
				Properties: coreapi.NodePoolProperties{
					Version: coreapi.NodePoolVersionProfile{
						ID:           tt.newVersion,
						ChannelGroup: "stable",
					},
				},
			}
			oldNodePool := &coreapi.NodePool{
				Properties: coreapi.NodePoolProperties{
					Version: coreapi.NodePoolVersionProfile{
						ID: func() string {
							if len(tt.activeVersions) > 0 {
								return tt.activeVersions[0]
							}
							return ""
						}(),
						ChannelGroup: "stable",
					},
				},
			}

			// Use cluster version from test case's clusterVersions if cross-major upgrade
			clusterVersion := "4.18"
			if len(tt.clusterVersions) > 0 {
				clusterVersion = tt.clusterVersions[0]
			}

			cluster := &coreapi.Cluster{
				CustomerProperties: coreapi.ClusterCustomerProperties{
					Version: coreapi.VersionProfile{
						ID:           clusterVersion,
						ChannelGroup: "stable",
					},
				},
			}

			op := operation.Operation{Type: operation.Update}

			// Build ServiceProviderNodePool with active versions
			var activeVersions []coreapi.ServiceProviderNodePoolActiveVersion
			for _, v := range tt.activeVersions {
				ver := semver.MustParse(v)
				activeVersions = append(activeVersions, coreapi.ServiceProviderNodePoolActiveVersion{Version: &ver})
			}
			var desiredVer *semver.Version
			if tt.desiredVersion != "" {
				v := semver.MustParse(tt.desiredVersion)
				desiredVer = &v
			}
			spNodePool := &coreapi.ServiceProviderNodePool{
				Spec: coreapi.ServiceProviderNodePoolSpec{
					NodePoolVersion: coreapi.ServiceProviderNodePoolSpecVersion{
						DesiredVersion: desiredVer,
					},
				},
				Status: coreapi.ServiceProviderNodePoolStatus{
					NodePoolVersion: coreapi.ServiceProviderNodePoolStatusVersion{
						ActiveVersions: activeVersions,
					},
				},
			}

			// Build ServiceProviderCluster with active versions
			var clusterActiveVersions []coreapi.ServiceProviderClusterActiveVersion
			for _, v := range tt.clusterVersions {
				ver := semver.MustParse(v)
				clusterActiveVersions = append(clusterActiveVersions, coreapi.ServiceProviderClusterActiveVersion{Version: &ver})
			}
			spCluster := &coreapi.ServiceProviderCluster{
				Status: coreapi.ServiceProviderClusterStatus{
					ControlPlaneVersion: coreapi.ServiceProviderClusterStatusVersion{
						ActiveVersions: clusterActiveVersions,
					},
				},
			}

			errs := AdmitNodePool(context.Background(), &NodePoolAdmissionContext{
				Cluster:                 cluster,
				ServiceProviderNodePool: spNodePool,
				ServiceProviderCluster:  spCluster,
			}, op, newNodePool, oldNodePool)
			utils.VerifyErrorsMatch(t, tt.expectErrors, errs)
		})
	}
}

func TestAdmitNodePool_VersionValidationOnCreate(t *testing.T) {
	tests := []struct {
		name            string
		newVersion      string
		clusterVersions []string
		expectErrors    []utils.ExpectedError
	}{
		{
			name:            "valid version within N-2 skew",
			newVersion:      "4.21.5",
			clusterVersions: []string{"4.22.0"},
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "cannot exceed control plane version",
			newVersion:      "4.23.0",
			clusterVersions: []string{"4.22.0"},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "cannot exceed control plane version"},
			},
		},
		{
			name:            "N-2 skew violation",
			newVersion:      "4.19.0",
			clusterVersions: []string{"4.22.0"},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "must be within 2 minor versions of control plane version"},
			},
		},
		{
			name:            "cross-major valid skew without AFEC",
			newVersion:      "4.22.0",
			clusterVersions: []string{"5.0.1"},
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "OpenShift 5.0 node pool create without AFEC",
			newVersion:      "5.0.0",
			clusterVersions: []string{"5.0.1"},
			expectErrors:    []utils.ExpectedError{},
		},
		{
			name:            "cross-major invalid skew",
			newVersion:      "4.20.0",
			clusterVersions: []string{"5.0.1"},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "not allowed to coexist with a different-major control plane"},
			},
		},
		{
			name:            "cross-major incompatible CP minor",
			newVersion:      "4.23.0",
			clusterVersions: []string{"5.0.1"},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.version.id", Message: "cannot coexist with control plane version"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newNodePool := &coreapi.NodePool{
				Properties: coreapi.NodePoolProperties{
					Version: coreapi.NodePoolVersionProfile{
						ID:           tt.newVersion,
						ChannelGroup: "stable",
					},
				},
			}

			clusterVersion := "4.22"
			if len(tt.clusterVersions) > 0 {
				clusterVersion = tt.clusterVersions[0]
			}

			cluster := &coreapi.Cluster{
				CustomerProperties: coreapi.ClusterCustomerProperties{
					Version: coreapi.VersionProfile{
						ID:           clusterVersion,
						ChannelGroup: "stable",
					},
				},
			}

			op := operation.Operation{Type: operation.Create}

			spCluster := serviceProviderClusterWithVersions(t, tt.clusterVersions)

			errs := AdmitNodePool(context.Background(), &NodePoolAdmissionContext{
				Cluster:                cluster,
				ServiceProviderCluster: spCluster,
			}, op, newNodePool, nil)
			utils.VerifyErrorsMatch(t, tt.expectErrors, errs)
		})
	}
}

func TestAdmitNodePool_AllowsDifferentChannelGroupClusterAndNodePool(t *testing.T) {
	newNodePool := &coreapi.NodePool{
		Properties: coreapi.NodePoolProperties{
			Version: coreapi.NodePoolVersionProfile{
				ID:           "4.17.0",
				ChannelGroup: "fast",
			},
		},
	}
	cluster := &coreapi.Cluster{
		CustomerProperties: coreapi.ClusterCustomerProperties{
			Version: coreapi.VersionProfile{
				ID:           "4.18",
				ChannelGroup: "stable",
			},
		},
	}

	ver := semver.MustParse("4.17.0")
	spNodePool := &coreapi.ServiceProviderNodePool{
		Spec: coreapi.ServiceProviderNodePoolSpec{
			NodePoolVersion: coreapi.ServiceProviderNodePoolSpecVersion{
				DesiredVersion: &ver,
			},
		},
		Status: coreapi.ServiceProviderNodePoolStatus{
			NodePoolVersion: coreapi.ServiceProviderNodePoolStatusVersion{
				ActiveVersions: []coreapi.ServiceProviderNodePoolActiveVersion{{Version: &ver}},
			},
		},
	}

	clusterVer := semver.MustParse("4.18.0")
	spCluster := &coreapi.ServiceProviderCluster{
		Status: coreapi.ServiceProviderClusterStatus{
			ControlPlaneVersion: coreapi.ServiceProviderClusterStatusVersion{
				ActiveVersions: []coreapi.ServiceProviderClusterActiveVersion{{Version: &clusterVer}},
			},
		},
	}

	op := operation.Operation{Type: operation.Create}

	errs := AdmitNodePool(context.Background(), &NodePoolAdmissionContext{
		Cluster:                 cluster,
		ServiceProviderNodePool: spNodePool,
		ServiceProviderCluster:  spCluster,
	}, op, newNodePool, nil)

	require.Empty(t, errs)
}

func TestAdmitNodePoolOnDelete(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clusterResourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster"))

	makeTestNodePool := func(name string) *coreapi.NodePool {
		nodePoolResourceID := metadataapi.Must(azcorearm.ParseResourceID(clusterResourceID.String() + "/nodePools/" + name))
		return &coreapi.NodePool{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID: nodePoolResourceID,
			},
			TrackedResource: coreapi.NewTrackedResource(nodePoolResourceID, "eastus"),
		}
	}

	makeDeletingNodePool := func(name string) *coreapi.NodePool {
		nodePool := makeTestNodePool(name)
		nodePool.Properties.ProvisioningState = coreapi.ProvisioningStateDeleting
		nodePool.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: time.Now().UTC()}
		return nodePool
	}

	tests := []struct {
		name                 string
		existingNodePools    []*coreapi.NodePool
		nodePoolBeingDeleted *coreapi.NodePool
		expectErrors         []utils.ExpectedError
	}{
		{
			name:                 "allows delete when another node pool exists",
			existingNodePools:    []*coreapi.NodePool{makeTestNodePool("workers"), makeTestNodePool("infra")},
			nodePoolBeingDeleted: makeTestNodePool("workers"),
			expectErrors:         []utils.ExpectedError{},
		},
		{
			name: "allows delete when another active node pool exists alongside one already being deleted",
			existingNodePools: []*coreapi.NodePool{
				makeTestNodePool("workers"),
				makeTestNodePool("infra"),
				makeDeletingNodePool("spot"),
			},
			nodePoolBeingDeleted: makeTestNodePool("workers"),
			expectErrors:         []utils.ExpectedError{},
		},
		{
			name: "rejects delete when the only other remaining node pool is already being deleted",
			existingNodePools: []*coreapi.NodePool{
				makeDeletingNodePool("workers"),
				makeTestNodePool("infra"),
			},
			nodePoolBeingDeleted: makeTestNodePool("infra"),
			expectErrors: []utils.ExpectedError{
				{FieldPath: "name", Message: "The last node pool can not be deleted from a cluster."},
			},
		},
		{
			name:                 "rejects delete of last node pool",
			existingNodePools:    []*coreapi.NodePool{makeTestNodePool("workers")},
			nodePoolBeingDeleted: makeTestNodePool("workers"),
			expectErrors: []utils.ExpectedError{
				{FieldPath: "name", Message: "The last node pool can not be deleted from a cluster."},
			},
		},
		{
			// A retried DELETE call can observe the node pool it is deleting with its own
			// DeletionTimestamp already set by the first request. The deletion was already
			// accepted and is already underway, so the retry is accepted idempotently without
			// re-running the last-node-pool count.
			name: "allows retried delete of a node pool that already has its own DeletionTimestamp set",
			existingNodePools: []*coreapi.NodePool{
				makeDeletingNodePool("workers"),
				makeTestNodePool("infra"),
			},
			nodePoolBeingDeleted: makeDeletingNodePool("workers"),
			expectErrors:         []utils.ExpectedError{},
		},
		{
			// Even when it is the only node pool left, a retried delete of a node pool that
			// already has its own DeletionTimestamp set is accepted idempotently: the deletion
			// is already underway (e.g. via cluster cascade delete, which never runs this check)
			// and will proceed regardless of this request's outcome.
			name:                 "allows retried delete of the last node pool which already has its own DeletionTimestamp set",
			existingNodePools:    []*coreapi.NodePool{makeDeletingNodePool("workers")},
			nodePoolBeingDeleted: makeDeletingNodePool("workers"),
			expectErrors:         []utils.ExpectedError{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			admissionContext := &NodePoolDeleteAdmissionContext{
				NodePools: tt.existingNodePools,
			}

			errs := AdmitNodePoolOnDelete(ctx, admissionContext, tt.nodePoolBeingDeleted)
			utils.VerifyErrorsMatch(t, tt.expectErrors, errs)
		})
	}
}

func serviceProviderClusterWithVersions(t *testing.T, versions []string) *coreapi.ServiceProviderCluster {
	t.Helper()
	var active []coreapi.ServiceProviderClusterActiveVersion
	for _, s := range versions {
		v := semver.MustParse(s)
		active = append(active, coreapi.ServiceProviderClusterActiveVersion{Version: &v})
	}
	return &coreapi.ServiceProviderCluster{
		Status: coreapi.ServiceProviderClusterStatus{
			ControlPlaneVersion: coreapi.ServiceProviderClusterStatusVersion{
				ActiveVersions: active,
			},
		},
	}
}

// TestAdmitNodePool_ReplicasZeroFloor covers admitReplicas: an update must not
// take the cluster to a forced zero worker nodes. Only a fixed replicas=0 pool is
// a forced zero; autoscaling pools (max>0) always count as worker capacity, even
// at min=0, because the cluster autoscaler keeps nodes that workloads need and can
// scale up from zero. See https://redhat.atlassian.net/browse/OCPBUGS-85364.
func TestAdmitNodePool_ReplicasZeroFloor(t *testing.T) {
	t.Parallel()

	clusterResourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster"))

	// makeNodePool builds a node pool with a stable ID derived from name so that
	// admitReplicas can match the pool under update against its stored copy in the
	// NodePools list. A non-nil autoScaling means replicas is 0 (mirroring static
	// validation, which forbids replicas>0 when autoscaling is enabled).
	makeNodePool := func(name string, replicas int32, autoScaling *coreapi.NodePoolAutoScaling) *coreapi.NodePool {
		id := metadataapi.Must(azcorearm.ParseResourceID(clusterResourceID.String() + "/nodePools/" + name))
		return &coreapi.NodePool{
			CosmosMetadata:  coreapi.CosmosMetadata{ResourceID: id},
			TrackedResource: coreapi.NewTrackedResource(id, "eastus"),
			Properties: coreapi.NodePoolProperties{
				Replicas:    replicas,
				AutoScaling: autoScaling,
			},
		}
	}

	fixed := func(replicas int32) *coreapi.NodePool { return makeNodePool("workers", replicas, nil) }
	autoscaling := func(min, max int32) *coreapi.NodePool {
		return makeNodePool("workers", 0, &coreapi.NodePoolAutoScaling{Min: min, Max: max})
	}
	makeDeletingNodePool := func(name string, replicas int32) *coreapi.NodePool {
		np := makeNodePool(name, replicas, nil)
		// Use time.Now() and wrap in metav1.Time
		now := time.Now()
		np.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: now}
		return np
	}

	forbidden := []utils.ExpectedError{
		{FieldPath: "properties.replicas", Message: "cannot scale this node pool down to zero replicas"},
	}

	tests := []struct {
		name string
		op   operation.Type
		// newObj/oldObj are the incoming and stored states of the pool under change.
		newObj *coreapi.NodePool
		oldObj *coreapi.NodePool
		// clusterNodePools is every node pool for the cluster (including the stored
		// copy of the one under change), as the frontend passes it to admission.
		clusterNodePools []*coreapi.NodePool
		expectErrors     []utils.ExpectedError
	}{
		{
			name:             "update: last fixed node pool downgraded 3->0 rejected",
			op:               operation.Update,
			oldObj:           fixed(3),
			newObj:           fixed(0),
			clusterNodePools: []*coreapi.NodePool{fixed(3)},
			expectErrors:     forbidden,
		},
		{
			name:             "update: last node pool converted from autoscaling to fixed 0 rejected",
			op:               operation.Update,
			oldObj:           autoscaling(0, 5),
			newObj:           fixed(0),
			clusterNodePools: []*coreapi.NodePool{autoscaling(0, 5)},
			expectErrors:     forbidden,
		},
		{
			name:             "update: downgrade 3->0 allowed when a sibling node pool keeps replicas",
			op:               operation.Update,
			oldObj:           fixed(3),
			newObj:           fixed(0),
			clusterNodePools: []*coreapi.NodePool{fixed(3), makeNodePool("infra", 2, nil)},
			expectErrors:     []utils.ExpectedError{},
		},
		{
			name:             "update: downgrade 3->0 allowed when the only sibling is autoscaling min=0 (scale-from-zero)",
			op:               operation.Update,
			oldObj:           fixed(3),
			newObj:           fixed(0),
			clusterNodePools: []*coreapi.NodePool{fixed(3), makeNodePool("infra", 0, &coreapi.NodePoolAutoScaling{Min: 0, Max: 10})},
			expectErrors:     []utils.ExpectedError{},
		},
		{
			name:             "update: last nodepool converted from fixed to autoscaling min=0 allowed",
			op:               operation.Update,
			oldObj:           fixed(2),
			newObj:           autoscaling(0, 5),
			clusterNodePools: []*coreapi.NodePool{fixed(2)},
			expectErrors:     []utils.ExpectedError{},
		},
		{
			name:             "update: last autoscaling nodepool min lowered 2->0 allowed",
			op:               operation.Update,
			oldObj:           autoscaling(2, 5),
			newObj:           autoscaling(0, 5),
			clusterNodePools: []*coreapi.NodePool{autoscaling(2, 5)},
			expectErrors:     []utils.ExpectedError{},
		},
		{
			name:             "update: non-reducing edit on an already-zero cluster allowed",
			op:               operation.Update,
			oldObj:           fixed(0),
			newObj:           fixed(0),
			clusterNodePools: []*coreapi.NodePool{fixed(0)},
			expectErrors:     []utils.ExpectedError{},
		},
		{
			name:             "update: raising replicas 0->2 allowed",
			op:               operation.Update,
			oldObj:           fixed(0),
			newObj:           fixed(2),
			clusterNodePools: []*coreapi.NodePool{fixed(0)},
			expectErrors:     []utils.ExpectedError{},
		},
		{
			name:         "create: zero-replica node pool allowed (additive, cannot reduce existing capacity)",
			op:           operation.Create,
			newObj:       fixed(0),
			expectErrors: []utils.ExpectedError{},
		},
		{
			name:             "update: last nodepool marked for deletion does not count as available capacity",
			op:               operation.Update,
			oldObj:           fixed(3),
			newObj:           fixed(0),
			clusterNodePools: []*coreapi.NodePool{fixed(3), makeDeletingNodePool("infra", 5)},
			expectErrors:     forbidden,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			admissionContext := &NodePoolAdmissionContext{
				// Empty cluster keeps the subnet VNet check inert (both subnets nil).
				Cluster:          &coreapi.Cluster{},
				OriginalNodePool: tt.newObj,
				ClusterNodePools: tt.clusterNodePools,
			}
			errs := AdmitNodePool(context.Background(), admissionContext, operation.Operation{Type: tt.op}, tt.newObj, tt.oldObj)
			utils.VerifyErrorsMatch(t, tt.expectErrors, errs)
		})
	}
}

func TestAdmitNodePool_ClusterComputeNodeCapacity(t *testing.T) {
	t.Parallel()

	clusterResourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster"))

	// makeNodePool builds a node pool with a stable ID derived from name so that
	// admitClusterComputeNodeCapacity can match the pool under update against its
	// stored copy in the ClusterNodePools list.
	makeNodePool := func(name string, replicas int32, autoScaling *coreapi.NodePoolAutoScaling) *coreapi.NodePool {
		id := metadataapi.Must(azcorearm.ParseResourceID(clusterResourceID.String() + "/nodePools/" + name))
		return &coreapi.NodePool{
			CosmosMetadata:  coreapi.CosmosMetadata{ResourceID: id},
			TrackedResource: coreapi.NewTrackedResource(id, "eastus"),
			Properties: coreapi.NodePoolProperties{
				Replicas:    replicas,
				AutoScaling: autoScaling,
			},
		}
	}

	fixed := func(name string, replicas int32) *coreapi.NodePool { return makeNodePool(name, replicas, nil) }
	autoscaling := func(name string, min, max int32) *coreapi.NodePool {
		return makeNodePool(name, 0, &coreapi.NodePoolAutoScaling{Min: min, Max: max})
	}
	// makeDeletingNodePool returns a pool whose Cluster Service cleanup is complete:
	// deletion requested, CS delete recorded, and ClusterServiceID cleared.
	makeDeletingNodePool := func(name string, replicas int32) *coreapi.NodePool {
		np := fixed(name, replicas)
		now := time.Now()
		np.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: now}
		np.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: now}
		return np
	}
	// makeDrainingNodePool returns a pool whose deletion was requested and issued to
	// Cluster Service, which still has it (ClusterServiceID not yet cleared) and so
	// still counts its capacity.
	makeDrainingNodePool := func(name string, replicas int32) *coreapi.NodePool {
		np := makeDeletingNodePool(name, replicas)
		np.ServiceProviderProperties.ClusterServiceID = ptr.To(metadataapi.Must(metadataapi.NewInternalID("/api/aro_hcp/v1alpha1/clusters/cluster/node_pools/" + name)))
		return np
	}
	// makeDeleteRequestedNodePool returns a pool with only DeletionTimestamp set: the
	// CS delete has not been dispatched yet, so Cluster Service still counts it.
	makeDeleteRequestedNodePool := func(name string, replicas int32) *coreapi.NodePool {
		np := fixed(name, replicas)
		np.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		return np
	}

	// withClusterAutoscaler returns a cluster configured with a cluster-wide
	// autoscaler cap, mirroring Cluster Service's Autoscaler.ResourceLimits.MaxNodesTotal.
	withClusterAutoscaler := func(maxNodesTotal int32) *coreapi.Cluster {
		return &coreapi.Cluster{
			CustomerProperties: coreapi.ClusterCustomerProperties{
				Autoscaling: coreapi.ClusterAutoscalingProfile{MaxNodesTotal: maxNodesTotal},
			},
		}
	}

	tests := []struct {
		name string
		op   operation.Type
		// newObj/oldObj are the incoming and stored states of the pool under change.
		newObj *coreapi.NodePool
		oldObj *coreapi.NodePool
		// clusterNodePools is every node pool for the cluster (including the stored
		// copy of the one under change on UPDATE), as the frontend passes it to
		// admission.
		clusterNodePools []*coreapi.NodePool
		// cluster overrides the default empty cluster; used to exercise the
		// cluster-wide autoscaler (CustomerProperties.Autoscaling.MaxNodesTotal) path.
		cluster      *coreapi.Cluster
		expectErrors []utils.ExpectedError
	}{
		{
			name:         "create: single node pool well under the limit allowed",
			op:           operation.Create,
			newObj:       fixed("workers", 3),
			expectErrors: []utils.ExpectedError{},
		},
		{
			name:             "create: new node pool pushes cluster-wide total over the limit rejected",
			op:               operation.Create,
			newObj:           fixed("workers2", 20),
			clusterNodePools: []*coreapi.NodePool{fixed("workers1", 490)},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.replicas", Message: "default cluster compute node limit"},
			},
		},
		{
			name:             "create: new node pool exactly at the limit allowed",
			op:               operation.Create,
			newObj:           fixed("workers2", 10),
			clusterNodePools: []*coreapi.NodePool{fixed("workers1", 490)},
			expectErrors:     []utils.ExpectedError{},
		},
		{
			name:             "create: autoscaling max counted instead of replicas",
			op:               operation.Create,
			newObj:           autoscaling("workers2", 0, 20),
			clusterNodePools: []*coreapi.NodePool{fixed("workers1", 490)},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.autoScaling.max", Message: "default cluster compute node limit"},
			},
		},
		{
			name:   "create: node pool whose Cluster Service cleanup completed does not count toward the total",
			op:     operation.Create,
			newObj: fixed("workers2", 20),
			clusterNodePools: []*coreapi.NodePool{
				fixed("workers1", 470),
				makeDeletingNodePool("stale", 100),
			},
			expectErrors: []utils.ExpectedError{},
		},
		{
			name:   "create: node pool being deleted but still held by Cluster Service counts toward the total",
			op:     operation.Create,
			newObj: fixed("workers2", 20),
			clusterNodePools: []*coreapi.NodePool{
				fixed("workers1", 470),
				makeDrainingNodePool("draining", 100),
			},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.replicas", Message: "default cluster compute node limit"},
			},
		},
		{
			name:   "create: node pool with deletion requested but not yet dispatched to Cluster Service counts toward the total",
			op:     operation.Create,
			newObj: fixed("workers2", 20),
			clusterNodePools: []*coreapi.NodePool{
				fixed("workers1", 470),
				makeDeleteRequestedNodePool("pending", 100),
			},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.replicas", Message: "default cluster compute node limit"},
			},
		},
		{
			name:             "update: raising replicas on an existing pool pushes the total over the limit rejected",
			op:               operation.Update,
			oldObj:           fixed("workers", 50),
			newObj:           fixed("workers", 520),
			clusterNodePools: []*coreapi.NodePool{fixed("workers", 50)},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.replicas", Message: "default cluster compute node limit"},
			},
		},
		{
			name:             "update: the pool's own stored state is not double-counted",
			op:               operation.Update,
			oldObj:           fixed("workers", 450),
			newObj:           fixed("workers", 500),
			clusterNodePools: []*coreapi.NodePool{fixed("workers", 450)},
			expectErrors:     []utils.ExpectedError{},
		},
		{
			// Every mutating request re-validates the resulting total, matching
			// Cluster Service: an update that improves on (but does not fully fix)
			// an already-over-limit cluster is still rejected until the total is
			// back at or under the limit.
			name:             "update: still over the limit after a reduction is rejected",
			op:               operation.Update,
			oldObj:           fixed("workers", 520),
			newObj:           fixed("workers", 510),
			clusterNodePools: []*coreapi.NodePool{fixed("workers", 520), fixed("infra", 20)},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.replicas", Message: "default cluster compute node limit"},
			},
		},
		{
			// The guaranteed floor (fixed replicas + every autoscaling pool's Min)
			// is rejected even though it is naturally <= the ceiling check: an
			// autoscaling pool always keeps at least Min nodes running, so a floor
			// this high can never be satisfied within the limit regardless of Max.
			name:   "create: autoscaling min alone exceeds the limit rejected on the floor check",
			op:     operation.Create,
			newObj: autoscaling("workers", 600, 700),
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.autoScaling.min", Message: "default cluster compute node limit"},
			},
		},
		{
			// Without a cluster-wide autoscaler, each pool's own Max is summed
			// independently, so two pools with Max=400 each would exceed 500.
			name:   "create: without a cluster-wide autoscaler, per-pool max sums are rejected",
			op:     operation.Create,
			newObj: autoscaling("workers2", 10, 400),
			clusterNodePools: []*coreapi.NodePool{
				autoscaling("workers1", 10, 400),
			},
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.autoScaling.max", Message: "default cluster compute node limit"},
			},
		},
		{
			// A pool Max must be reachable while every other pool is also at
			// its Max. Two pools of Max=400 sum to 800, which exceeds
			// maxNodesTotal=300, so the request is rejected even though the
			// autoscaler would stop at 300.
			name:   "create: cluster-wide autoscaler cap rejects per-pool max sums above the cap",
			op:     operation.Create,
			newObj: autoscaling("workers2", 10, 400),
			clusterNodePools: []*coreapi.NodePool{
				autoscaling("workers1", 10, 400),
			},
			cluster: withClusterAutoscaler(300),
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.autoScaling.max", Message: "cluster autoscaler maxNodesTotal"},
			},
		},
		{
			// Fixed-size replicas count toward the same limit as autoscaling
			// Max values. 20 + 400 + 400 exceeds maxNodesTotal=490.
			name:   "create: cluster-wide autoscaler cap includes fixed replicas, rejected",
			op:     operation.Create,
			newObj: autoscaling("workers2", 10, 400),
			clusterNodePools: []*coreapi.NodePool{
				autoscaling("workers1", 10, 400),
				fixed("infra", 20),
			},
			cluster: withClusterAutoscaler(490),
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.autoScaling.max", Message: "cluster autoscaler maxNodesTotal"},
			},
		},
		{
			// A single pool of max=100 is well under maxNodesTotal=500. The
			// cap is a limit, not extra capacity stacked on the minimum
			// (which would have been 10+500=510).
			name:         "create: per-pool max under cluster autoscaler cap allowed",
			op:           operation.Create,
			newObj:       autoscaling("workers", 10, 100),
			cluster:      withClusterAutoscaler(500),
			expectErrors: []utils.ExpectedError{},
		},
		{
			// The guaranteed floor already exceeds maxNodesTotal, so the
			// request is rejected on the minimum even though it is under 500.
			name:    "create: autoscaling min exceeds cluster autoscaler cap rejected on the floor check",
			op:      operation.Create,
			newObj:  autoscaling("workers", 400, 450),
			cluster: withClusterAutoscaler(100),
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.autoScaling.min", Message: "cluster autoscaler maxNodesTotal"},
			},
		},
		{
			// maxNodesTotal above the platform limit is still clamped to 500.
			name:    "create: cluster autoscaler cap above the platform limit rejected",
			op:      operation.Create,
			newObj:  autoscaling("workers", 1, 600),
			cluster: withClusterAutoscaler(501),
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.autoScaling.max", Message: "default cluster compute node limit"},
			},
		},
		{
			// Two existing pools at max=200 plus a new pool at max=60 is 460,
			// which exceeds maxNodesTotal=410.
			name:   "create: new pool max pushes the sum of pool maxes over maxNodesTotal rejected",
			op:     operation.Create,
			newObj: autoscaling("workers3", 50, 60),
			clusterNodePools: []*coreapi.NodePool{
				autoscaling("workers1", 100, 200),
				autoscaling("workers2", 100, 200),
			},
			cluster: withClusterAutoscaler(410),
			expectErrors: []utils.ExpectedError{
				{FieldPath: "properties.autoScaling.max", Message: "cluster autoscaler maxNodesTotal"},
			},
		},
		{
			// The same two pools plus a new pool of max=10 sit exactly at
			// maxNodesTotal=410, so every pool can reach its Max together.
			name:   "create: sum of pool maxes exactly at maxNodesTotal allowed",
			op:     operation.Create,
			newObj: autoscaling("workers3", 10, 10),
			clusterNodePools: []*coreapi.NodePool{
				autoscaling("workers1", 100, 200),
				autoscaling("workers2", 100, 200),
			},
			cluster:      withClusterAutoscaler(410),
			expectErrors: []utils.ExpectedError{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cluster := tt.cluster
			if cluster == nil {
				// Empty cluster keeps the subnet VNet check inert (both subnets nil)
				// and disables the cluster-wide autoscaler cap.
				cluster = &coreapi.Cluster{}
			}
			admissionContext := &NodePoolAdmissionContext{
				Cluster:          cluster,
				OriginalNodePool: tt.newObj,
				ClusterNodePools: tt.clusterNodePools,
			}
			errs := AdmitNodePool(context.Background(), admissionContext, operation.Operation{Type: tt.op}, tt.newObj, tt.oldObj)
			utils.VerifyErrorsMatch(t, tt.expectErrors, errs)
		})
	}
}
