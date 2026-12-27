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

package operations

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/blang/semver/v4"
	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/lru"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	arohcpv1alpha1 "github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1"
	"github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	operationtesting "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils/operationtesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestClusterUpdateStatusHandlesClearedClusterServiceID(t *testing.T) {
	t.Parallel()
	fixture := operationtesting.NewClusterTestFixture()
	cluster := fixture.NewCluster(nil)
	// Deletion can clear the ID after SynchronizeOperation validates its snapshot.
	cluster.ServiceProviderProperties.ClusterServiceID = nil
	csCluster, err := arohcpv1alpha1.NewCluster().Build()
	require.NoError(t, err)
	check := &clusterUpdateClusterServiceStatusCheck{
		clusterLister: &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}},
		// A cleared ID must prevent any further Cluster Service calls.
		clusterServiceClient: ocm.NewMockClusterServiceClientSpec(gomock.NewController(t)),
	}
	state, err := check.CalculateOperationStatus(
		t.Context(),
		fixture.NewOperation(cosmosstorageutils.OperationRequestUpdate),
		clusterUpdateOperationStatusInput{
			ClusterServiceOnceGetter: func(ctx context.Context, clusterServiceID *metadataapi.InternalID) (*arohcpv1alpha1.Cluster, error) {
				return csCluster, nil
			},
		},
	)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, coreapi.ProvisioningStateUpdating, state.ProvisioningState)
	assert.Contains(t, state.Message, "cluster service ID is not set")
}

// spcListerForCluster returns a ServiceProviderCluster slice lister keyed so that
// it resolves for the given cluster. The check reads the ServiceProviderCluster
// from this lister (not from the operation status input), so its resource ID must
// be the ServiceProviderCluster child of the cluster's resource ID.
func spcListerForCluster(clusterID *azcorearm.ResourceID, spc *coreapi.ServiceProviderCluster) *corelistertesting.SliceServiceProviderClusterLister {
	if spc == nil {
		return &corelistertesting.SliceServiceProviderClusterLister{}
	}
	spc.ResourceID = metadataapi.Must(azcorearm.ParseResourceID(fmt.Sprintf("%s/%s/%s",
		clusterID.String(),
		coreapi.ServiceProviderClusterResourceTypeName,
		coreapi.ServiceProviderClusterResourceName,
	)))
	return &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: []*coreapi.ServiceProviderCluster{spc}}
}

func TestDesiredVersionResolutionUsesRolloutAssignments(t *testing.T) {
	for _, tc := range []struct {
		name, desired, pin, exact string
		want                      coreapi.ProvisioningState
	}{
		{name: "initial assignment pending", want: coreapi.ProvisioningStateAccepted},
		{name: "minor assignment pending", desired: "4.21.6", want: coreapi.ProvisioningStateAccepted},
		{name: "requested minor resolved", desired: "4.22.8", want: coreapi.ProvisioningStateSucceeded},
		{name: "incompatible pin fails immediately", desired: "4.21.6", pin: "4.21.6", want: coreapi.ProvisioningStateFailed},
		{name: "incompatible exact override fails immediately", desired: "4.21.6", exact: "4.21.6", want: coreapi.ProvisioningStateFailed},
		{name: "pin takes precedence over experimental override", desired: "4.22.8", pin: "4.22.8", exact: "4.21.6", want: coreapi.ProvisioningStateSucceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := operationtesting.NewClusterTestFixture()
			cluster := fixture.NewCluster(nil)
			cluster.CustomerProperties.Version.ID = "4.22"
			spc := &coreapi.ServiceProviderCluster{}
			if tc.desired != "" {
				spc.Spec.ControlPlaneVersion.DesiredVersion = ptr.To(semver.MustParse(tc.desired))
			}
			if tc.pin != "" {
				spc.Spec.PinnedVersion.ExactVersion = ptr.To(semver.MustParse(tc.pin))
			}
			if tc.exact != "" {
				cluster.ServiceProviderProperties.ExperimentalFeatures.ControlPlaneExactVersion = ptr.To(semver.MustParse(tc.exact))
			}
			// No DB client: resolution must not read or create a legacy controller
			// document now that the rollout controllers own desired versions.
			syncer := &clusterUpdateDesiredVersionCheck{
				clusterLister:                   &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}},
				serviceProviderClusterLister:    spcListerForCluster(cluster.ID, spc),
				clock:                           clocktesting.NewFakeClock(time.Now()),
				desiredVersionMismatchFirstSeen: lru.New(10),
			}
			state, err := syncer.CalculateOperationStatus(context.Background(), fixture.NewOperation(cosmosstorageutils.OperationRequestUpdate), clusterUpdateOperationStatusInput{})
			require.NoError(t, err)
			require.Equal(t, tc.want, state.ProvisioningState)
		})
	}
}

// TestDesiredVersionResolutionEUSBridgeUsesUpgradeTimeout verifies that while an EUS
// two-minor upgrade resolves to its intermediate bridge minor (4.21 before 4.22), the
// desired-version check reports in-progress rather than failing on the assignment-resolution
// timeout. The overall update deadline, not this check, bounds the bridge.
func TestDesiredVersionResolutionEUSBridgeUsesUpgradeTimeout(t *testing.T) {
	t.Parallel()
	fixture := operationtesting.NewClusterTestFixture()
	cluster := fixture.NewCluster(nil)
	cluster.CustomerProperties.Version.ID = "4.22"
	cluster.CustomerProperties.Version.ChannelGroup = metadataapi.ChannelGroupEus
	spc := &coreapi.ServiceProviderCluster{}
	spc.Spec.ControlPlaneVersion.DesiredVersion = ptr.To(semver.MustParse("4.21.6"))

	clock := clocktesting.NewFakeClock(time.Now())
	syncer := &clusterUpdateDesiredVersionCheck{
		clusterLister:                   &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}},
		serviceProviderClusterLister:    spcListerForCluster(cluster.ID, spc),
		clock:                           clock,
		desiredVersionMismatchFirstSeen: lru.New(10),
	}
	operation := fixture.NewOperation(cosmosstorageutils.OperationRequestUpdate)

	state, err := syncer.CalculateOperationStatus(context.Background(), operation, clusterUpdateOperationStatusInput{})
	require.NoError(t, err)
	require.Equal(t, coreapi.ProvisioningStateUpdating, state.ProvisioningState)
	// The bridge must not be tracked for the assignment-resolution timeout.
	_, tracked := syncer.desiredVersionMismatchFirstSeen.Get(operation.ResourceID.String())
	require.False(t, tracked)

	// Even past the resolution timeout, a healthy bridge stays in-progress rather than failing.
	clock.Step(operationbase.DesiredVersionResolutionTimeout + time.Minute)
	state, err = syncer.CalculateOperationStatus(context.Background(), operation, clusterUpdateOperationStatusInput{})
	require.NoError(t, err)
	require.Equal(t, coreapi.ProvisioningStateUpdating, state.ProvisioningState)
}

func TestOperationClusterUpdate_SynchronizeOperation(t *testing.T) {
	testClockNow := operationtesting.MustParseTime("2024-06-01T12:00:00Z")
	fixture := operationtesting.NewClusterTestFixture()

	newClusterWithCustomerVersion := func(versionID string, mutate ...func(*coreapi.Cluster)) *coreapi.Cluster {
		cluster := fixture.NewCluster(nil)
		cluster.CustomerProperties.Version.ID = versionID
		for _, fn := range mutate {
			if fn != nil {
				fn(cluster)
			}
		}
		return cluster
	}

	pinExactControlPlaneVersion := func(version string) func(*coreapi.Cluster) {
		parsedVersion, err := semver.ParseTolerant(version)
		require.NoError(t, err)
		return func(cluster *coreapi.Cluster) {
			cluster.ServiceProviderProperties.ExperimentalFeatures.ControlPlaneExactVersion = ptr.To(parsedVersion)
		}
	}

	newCSClusterWithState := func(state arohcpv1alpha1.ClusterState, code ...string) *arohcpv1alpha1.Cluster {
		allowAccess := arohcpv1alpha1.NewCIDRBlockAllowAccess().Mode(ocm.CSCIDRBlockAllowAccessModeAllowAll)
		status := arohcpv1alpha1.NewClusterStatus().State(state)
		if len(code) > 0 {
			status.ProvisionErrorCode(code[0])
		}
		csCluster, err := arohcpv1alpha1.NewCluster().
			API(arohcpv1alpha1.NewClusterAPI().
				CIDRBlockAccess(arohcpv1alpha1.NewCIDRBlockAccess().
					Allow(allowAccess))).
			Status(status).
			Build()
		require.NoError(t, err)
		return csCluster
	}

	newCSClusterReadyWithNodeDrainMinutes := func(minutes int32) *arohcpv1alpha1.Cluster {
		allowAccess := arohcpv1alpha1.NewCIDRBlockAllowAccess().Mode(ocm.CSCIDRBlockAllowAccessModeAllowAll)
		csCluster, err := arohcpv1alpha1.NewCluster().
			NodeDrainGracePeriod(arohcpv1alpha1.NewValue().
				Unit("minutes").
				Value(float64(minutes))).
			API(arohcpv1alpha1.NewClusterAPI().
				CIDRBlockAccess(arohcpv1alpha1.NewCIDRBlockAccess().
					Allow(allowAccess))).
			Status(arohcpv1alpha1.NewClusterStatus().State(arohcpv1alpha1.ClusterStateReady)).
			Build()
		require.NoError(t, err)
		return csCluster
	}

	newOperationAccepted := func() *coreapi.Operation {
		return fixture.NewOperation(cosmosstorageutils.OperationRequestUpdate)
	}

	newServiceProviderClusterWithSpecControlPlaneVersion := func(version string) *coreapi.ServiceProviderCluster {
		resourceID := metadataapi.Must(azcorearm.ParseResourceID(fmt.Sprintf("%s/%s/%s",
			fixture.ClusterResourceID.String(),
			coreapi.ServiceProviderClusterResourceTypeName,
			coreapi.ServiceProviderClusterResourceName,
		)))
		parsedVersion, err := semver.ParseTolerant(version)
		require.NoError(t, err)
		activeVersions := []coreapi.ServiceProviderClusterActiveVersion{{Version: ptr.To(parsedVersion)}}
		return &coreapi.ServiceProviderCluster{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: strings.ToLower(resourceID.SubscriptionID)},
			Spec: coreapi.ServiceProviderClusterSpec{
				ControlPlaneVersion: coreapi.ServiceProviderClusterSpecVersion{
					DesiredVersion: ptr.To(parsedVersion),
				},
			},
			Status: coreapi.ServiceProviderClusterStatus{
				ControlPlaneVersion: coreapi.ServiceProviderClusterStatusVersion{
					ActiveVersions: activeVersions,
				},
			},
		}
	}
	newPassingCachedHostedClusterReadDesire := func() *kubeapplierapi.ReadDesire {
		return operationtesting.NewHostedClusterReadDesire(t, &v1beta1.HostedCluster{
			Spec: operationtesting.ClusterUpdateMatchingHostedClusterSpec(),
		})
	}

	testCases := []struct {
		checkDeadline    bool
		timeoutReason    string
		timeoutErrorCode string
		name             string
		existingCluster  *coreapi.Cluster
		// When not set, the controller uses a cluster lister that contains the existingCluster
		clusterLister     corelisters.ClusterLister
		existingOperation *coreapi.Operation
		// When not set, the controller uses an active operations lister that contains the existingOperation
		activeOperationsLister         corelisters.ActiveOperationLister
		existingServiceProviderCluster *coreapi.ServiceProviderCluster
		// When not set, the controller uses a service provider cluster lister that contains the existingServiceProviderCluster
		serviceProviderClusterLister corelisters.ServiceProviderClusterLister
		// When set, wires a ReadDesireLister containing this cached HostedCluster mirror.
		cachedHostedClusterReadDesire                 *kubeapplierapi.ReadDesire
		cachedControlPlaneClusterAutoscalerReadDesire *kubeapplierapi.ReadDesire
		seedMismatchFirstSeenAt                       time.Time
		setupMockCSClient                             func(*ocm.MockClusterServiceClientSpec)
		wantErr                                       bool
		verifyDB                                      func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient)
	}{

		{
			name: "recent validation failure keeps update provisioning",
			existingCluster: newClusterWithCustomerVersion("4.19", func(cluster *coreapi.Cluster) {
				cluster.ServiceProviderProperties.ProvisioningState = coreapi.ProvisioningStateAccepted
			}),
			existingOperation: func() *coreapi.Operation {
				operation := newOperationAccepted()
				operation.StartTime = testClockNow.Add(-time.Hour)
				return operation
			}(),
			existingServiceProviderCluster: func() *coreapi.ServiceProviderCluster {
				spc := newServiceProviderClusterWithSpecControlPlaneVersion("4.19")
				spc.Status.Validations = []metav1.Condition{{
					Type: "SubnetValidation", Status: metav1.ConditionFalse,
					Reason: "InvalidSubnet", Message: "subnet is unavailable",
					LastTransitionTime: metav1.NewTime(testClockNow.Add(-(4 * time.Minute))),
				}}
				return spc
			}(),
			cachedHostedClusterReadDesire: newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().GetCluster(gomock.Any(), fixture.ClusterInternalID).Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateProvisioning, op.Status)
				assert.Nil(t, op.Error)
				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateProvisioning, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Equal(t, operationtesting.TestOperationName, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:             "old validation failure keeps a new update operation provisioning",
			checkDeadline:    true,
			timeoutReason:    "SubnetValidation: InvalidSubnet: subnet is unavailable",
			timeoutErrorCode: coreapi.CloudErrorCodeInvalidResource,
			existingCluster: newClusterWithCustomerVersion("4.19", func(cluster *coreapi.Cluster) {
				cluster.ServiceProviderProperties.ProvisioningState = coreapi.ProvisioningStateAccepted
			}),
			existingOperation: func() *coreapi.Operation {
				operation := newOperationAccepted()
				operation.StartTime = testClockNow.Add(-4 * time.Minute)
				return operation
			}(),
			existingServiceProviderCluster: func() *coreapi.ServiceProviderCluster {
				spc := newServiceProviderClusterWithSpecControlPlaneVersion("4.19")
				spc.Status.Validations = []metav1.Condition{{
					Type: "SubnetValidation", Status: metav1.ConditionFalse,
					Reason: "InvalidSubnet", Message: "subnet is unavailable",
					LastTransitionTime: metav1.NewTime(testClockNow.Add(-time.Hour)),
				}}
				return spc
			}(),
			cachedHostedClusterReadDesire: newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().GetCluster(gomock.Any(), fixture.ClusterInternalID).Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateProvisioning, op.Status)
				assert.Nil(t, op.Error)
				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateProvisioning, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Equal(t, operationtesting.TestOperationName, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},

		{
			name: "persistent validation failure fails update",
			existingCluster: newClusterWithCustomerVersion("4.19", func(cluster *coreapi.Cluster) {
				cluster.ServiceProviderProperties.ProvisioningState = coreapi.ProvisioningStateAccepted
			}),
			existingOperation: func() *coreapi.Operation {
				operation := newOperationAccepted()
				operation.StartTime = testClockNow.Add(-time.Hour)
				return operation
			}(),
			existingServiceProviderCluster: func() *coreapi.ServiceProviderCluster {
				spc := newServiceProviderClusterWithSpecControlPlaneVersion("4.19")
				spc.Status.Validations = []metav1.Condition{{
					Type: "SubnetValidation", Status: metav1.ConditionFalse,
					Reason: "InvalidSubnet", Message: "subnet is unavailable",
					LastTransitionTime: metav1.NewTime(testClockNow.Add(-(10*time.Minute + time.Second))),
				}}
				return spc
			}(),
			cachedHostedClusterReadDesire: newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().GetCluster(gomock.Any(), fixture.ClusterInternalID).Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status)
				require.NotNil(t, op.Error)
				assert.Equal(t, coreapi.CloudErrorCodeInvalidResource, op.Error.Code)
				assert.Contains(t, op.Error.Message, "SubnetValidation: InvalidSubnet: subnet is unavailable")
				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Empty(t, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:                           "cs cluster ready transitions operation to succeeded",
			checkDeadline:                  true,
			existingCluster:                newClusterWithCustomerVersion("4.19"),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),

			cachedHostedClusterReadDesire: newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateSucceeded, op.Status)

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateSucceeded, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Empty(t, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:                           "cs cluster updating transitions operation to updating",
			checkDeadline:                  true,
			timeoutReason:                  "[clusterServiceClusterStatus] cluster service is updating",
			existingCluster:                newClusterWithCustomerVersion("4.19"),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateUpdating), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateUpdating, op.Status)

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateUpdating, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Equal(t, operationtesting.TestOperationName, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:                           "cs cluster error transitions operation to failed",
			checkDeadline:                  true,
			existingCluster:                newClusterWithCustomerVersion("4.19"),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateError, coreapi.CloudErrorCodeServiceUnavailable), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status)
				require.NotNil(t, op.Error)
				assert.Equal(t, coreapi.CloudErrorCodeServiceUnavailable, op.Error.Code)

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Empty(t, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:                           "cs cluster pending keeps operation accepted",
			existingCluster:                newClusterWithCustomerVersion("4.19"),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStatePending), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
			},
		},
		{
			name: "customer minor mismatch with forced version marks operation failed",
			existingCluster: newClusterWithCustomerVersion("4.20", func(cluster *coreapi.Cluster) {
				cluster.ServiceProviderProperties.ExperimentalFeatures.ControlPlaneExactVersion = ptr.To(semver.MustParse("4.19.6"))
			}),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status)
				require.NotNil(t, op.Error)
				assert.Equal(t, coreapi.CloudErrorCodeInvalidRequestContent, op.Error.Code)
				assert.Contains(t, op.Error.Message, "conflicts with forced control plane version 4.19.6")

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Empty(t, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:                           "cluster service failure outranks an internal desired version resolution failure",
			existingCluster:                newClusterWithCustomerVersion("4.20"),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			seedMismatchFirstSeenAt:        testClockNow.Add(-130 * time.Second),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateError, coreapi.CloudErrorCodeServiceUnavailable), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status)
				require.NotNil(t, op.Error)
				assert.Equal(t, coreapi.CloudErrorCodeServiceUnavailable, op.Error.Code)
				assert.Contains(t, op.Error.Message, "timed out after 129s waiting for resolution of desired version")

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Empty(t, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:                           "customer minor mismatch without ControlPlaneDesiredVersion IntentFailed leaves operation accepted",
			existingCluster:                newClusterWithCustomerVersion("4.20"),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
				assert.Nil(t, op.Error)

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, operationtesting.TestOperationName, cluster.ServiceProviderProperties.ActiveOperationID)
				assert.Empty(t, cluster.ServiceProviderProperties.ProvisioningState)
			},
		},
		{
			name:                           "customer minor mismatch without ControlPlaneDesiredVersion IntentFailed leaves operation accepted when first seen within 129s",
			existingCluster:                newClusterWithCustomerVersion("4.20"),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			seedMismatchFirstSeenAt:        testClockNow.Add(-120 * time.Second),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
				assert.Nil(t, op.Error)

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, operationtesting.TestOperationName, cluster.ServiceProviderProperties.ActiveOperationID)
				assert.Empty(t, cluster.ServiceProviderProperties.ProvisioningState)
			},
		},
		{
			name:                           "customer minor mismatch without IntentFailed fails when mismatch first seen exceeds 129s",
			existingCluster:                newClusterWithCustomerVersion("4.20"),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			seedMismatchFirstSeenAt:        testClockNow.Add(-130 * time.Second),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status)
				require.NotNil(t, op.Error)
				assert.Equal(t, coreapi.CloudErrorCodeInternalServerError, op.Error.Code)

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				wantMessageSubstr := fmt.Sprintf(
					"timed out after 129s waiting for resolution of desired version from '%s' cluster version",
					cluster.CustomerProperties.Version.ID,
				)
				assert.Contains(t, op.Error.Message, wantMessageSubstr)

				assert.Equal(t, coreapi.ProvisioningStateFailed, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Empty(t, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:                           "exact version pin matching the resolved desired version transitions operation to succeeded",
			existingCluster:                newClusterWithCustomerVersion("4.19", pinExactControlPlaneVersion("4.19.7")),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19.7"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateSucceeded, op.Status)
			},
		},
		{
			// version.id is a bare MAJOR.MINOR, so the Major/Minor compare used for unpinned
			// clusters reports Succeeded the moment the pin is edited within a minor, while
			// DesiredVersion still holds the previous z-stream. The pin must be compared exactly.
			name:                           "exact version pin within the same minor as the resolved desired version keeps operation accepted",
			existingCluster:                newClusterWithCustomerVersion("4.19", pinExactControlPlaneVersion("4.19.7")),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19.5"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
				assert.Nil(t, op.Error)
			},
		},
		{
			name:                           "exact version pin mismatch without IntentFailed fails after 129s naming the pin",
			existingCluster:                newClusterWithCustomerVersion("4.19", pinExactControlPlaneVersion("4.19.7")),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19.5"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			seedMismatchFirstSeenAt:        testClockNow.Add(-130 * time.Second),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status)
				require.NotNil(t, op.Error)
				// The failure names the pin, not the release line the customer never touched.
				assert.Contains(t, op.Error.Message,
					"timed out after 129s waiting for resolution of desired version from pinned exact version 4.19.7")
			},
		},
		{
			name: "missing ClusterServiceID waits for creation",
			existingCluster: newClusterWithCustomerVersion("4.19", func(cluster *coreapi.Cluster) {
				cluster.ServiceProviderProperties.ClusterServiceID = nil
			}),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			existingOperation:              newOperationAccepted(),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateUpdating, op.Status)
			},
		},
		{
			name: "shouldReconcile gate not passed when cluster is deleting",
			existingCluster: newClusterWithCustomerVersion("4.19", func(cluster *coreapi.Cluster) {
				cluster.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: testClockNow}
			}),
			existingOperation: newOperationAccepted(),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
			},
		},
		{
			name:              "cluster not in lister cache leaves operation unchanged",
			existingCluster:   newClusterWithCustomerVersion("4.19"),
			existingOperation: newOperationAccepted(),
			clusterLister:     &corelistertesting.SliceClusterLister{},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, operationtesting.TestOperationName, cluster.ServiceProviderProperties.ActiveOperationID)
				assert.Empty(t, cluster.ServiceProviderProperties.ProvisioningState)
			},
		},
		{
			name:          "cs cluster ready with node drain spec mismatch keeps operation updating",
			checkDeadline: true,
			timeoutReason: "[clusterServiceClusterSpec] Cluster Service nodeDrainGracePeriod is 30 minutes, want 60",
			existingCluster: newClusterWithCustomerVersion("4.19", func(cluster *coreapi.Cluster) {
				cluster.CustomerProperties.NodeDrainTimeoutMinutes = 60
			}),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterReadyWithNodeDrainMinutes(30), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateUpdating, op.Status)
				assert.Nil(t, op.Error)

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateUpdating, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Equal(t, operationtesting.TestOperationName, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name: "cs cluster ready with customerManaged KMS etcd key version match transitions operation to succeeded",
			existingCluster: newClusterWithCustomerVersion("4.19", func(cluster *coreapi.Cluster) {
				cluster.CustomerProperties.Etcd = coreapi.EtcdProfile{
					DataEncryption: coreapi.EtcdDataEncryptionProfile{
						KeyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
						CustomerManaged: &coreapi.CustomerManagedEncryptionProfile{
							EncryptionType: metadataapi.CustomerManagedEncryptionTypeKMS,
							Kms: &coreapi.KmsEncryptionProfile{
								Visibility: metadataapi.KeyVaultVisibilityPublic,
								ActiveKey: coreapi.KmsKey{
									Name:      "test-key",
									VaultName: "test-vault",
									Version:   "v1",
								},
							},
						},
					},
				}
			}),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			cachedHostedClusterReadDesire: operationtesting.NewHostedClusterReadDesire(t, &v1beta1.HostedCluster{
				Spec: func() v1beta1.HostedClusterSpec {
					spec := operationtesting.ClusterUpdateMatchingHostedClusterSpec()
					spec.SecretEncryption = &v1beta1.SecretEncryptionSpec{
						Type: v1beta1.KMS,
						KMS: &v1beta1.KMSSpec{
							Azure: &v1beta1.AzureKMSSpec{
								ActiveKey: v1beta1.AzureKMSKey{
									KeyVersion: "v1",
								},
							},
						},
					}
					return spec
				}(),
			}),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateSucceeded, op.Status)
			},
		},
		{
			name: "cs cluster ready with CMK KMS etcd key version mismatch keeps operation updating",
			existingCluster: newClusterWithCustomerVersion("4.19", func(cluster *coreapi.Cluster) {
				cluster.CustomerProperties.Etcd = coreapi.EtcdProfile{
					DataEncryption: coreapi.EtcdDataEncryptionProfile{
						KeyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
						CustomerManaged: &coreapi.CustomerManagedEncryptionProfile{
							EncryptionType: metadataapi.CustomerManagedEncryptionTypeKMS,
							Kms: &coreapi.KmsEncryptionProfile{
								Visibility: metadataapi.KeyVaultVisibilityPublic,
								ActiveKey: coreapi.KmsKey{
									Name:      "test-key",
									VaultName: "test-vault",
									Version:   "v2",
								},
							},
						},
					},
				}
			}),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			cachedHostedClusterReadDesire: operationtesting.NewHostedClusterReadDesire(t, &v1beta1.HostedCluster{
				Spec: func() v1beta1.HostedClusterSpec {
					spec := operationtesting.ClusterUpdateMatchingHostedClusterSpec()
					spec.SecretEncryption = &v1beta1.SecretEncryptionSpec{
						Type: v1beta1.KMS,
						KMS: &v1beta1.KMSSpec{
							Azure: &v1beta1.AzureKMSSpec{
								ActiveKey: v1beta1.AzureKMSKey{
									KeyVersion: "v1",
								},
							},
						},
					}
					return spec
				}(),
			}),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateUpdating, op.Status)
				assert.Nil(t, op.Error)

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateUpdating, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Equal(t, operationtesting.TestOperationName, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name: "cs cluster ready with hypershift autoscaling spec mismatch keeps operation updating",
			existingCluster: newClusterWithCustomerVersion("4.19", func(cluster *coreapi.Cluster) {
				cluster.CustomerProperties.Autoscaling.MaxNodesTotal = 10
			}),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.19"),
			cachedHostedClusterReadDesire: operationtesting.NewHostedClusterReadDesire(t, &v1beta1.HostedCluster{
				Spec: func() v1beta1.HostedClusterSpec {
					spec := operationtesting.ClusterUpdateMatchingHostedClusterSpec()
					spec.Autoscaling.MaxNodesTotal = ptr.To[int32](5)
					return spec
				}(),
			}),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateUpdating, op.Status)
				assert.Nil(t, op.Error)

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateUpdating, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Equal(t, operationtesting.TestOperationName, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:                           "autoscaler all checks pass but autoscaler ReadDesire not cached yet keeps operation updating",
			existingCluster:                newClusterWithCustomerVersion("4.20"),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.20"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateUpdating, op.Status)
				assert.Nil(t, op.Error)

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateUpdating, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Equal(t, operationtesting.TestOperationName, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:                           "autoscaler all checks pass, operation transitions to succeeded",
			existingCluster:                newClusterWithCustomerVersion("4.20"),
			existingOperation:              newOperationAccepted(),
			existingServiceProviderCluster: newServiceProviderClusterWithSpecControlPlaneVersion("4.20"),
			cachedHostedClusterReadDesire:  newPassingCachedHostedClusterReadDesire(),
			cachedControlPlaneClusterAutoscalerReadDesire: newControlPlaneClusterAutoscalerReadDesire(t, readyControlPlaneClusterAutoscaler()),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetCluster(gomock.Any(), fixture.ClusterInternalID).
					Return(newCSClusterWithState(arohcpv1alpha1.ClusterStateReady), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateSucceeded, op.Status)

				cluster, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateSucceeded, cluster.ServiceProviderProperties.ProvisioningState)
				assert.Empty(t, cluster.ServiceProviderProperties.ActiveOperationID)
			},
		},
	}

	// Exercise the same observations before, at, and after the update deadline.
	// Successful and failed observations must retain their original result even
	// after the deadline; pending operations preserve specific error codes on timeout.
	for _, base := range testCases {
		if !base.checkDeadline {
			continue
		}
		for _, offset := range []time.Duration{time.Second, 0, -time.Second} {
			tc := base
			tc.name = fmt.Sprintf("%s/deadline-offset=%s", base.name, offset)
			tc.existingCluster = base.existingCluster.DeepCopy()
			tc.existingOperation = base.existingOperation.DeepCopy()
			tc.existingServiceProviderCluster = base.existingServiceProviderCluster.DeepCopy()
			tc.existingCluster.ServiceProviderProperties.UpdateOperationCompletionDeadline = ptr.To(metav1.NewTime(testClockNow.Add(offset)))
			if offset < 0 && base.timeoutReason != "" {
				tc.verifyDB = func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
					op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
					require.NoError(t, err)
					assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status)
					require.NotNil(t, op.Error)
					wantCode := base.timeoutErrorCode
					if wantCode == "" {
						wantCode = coreapi.CloudErrorCodeDeadlineExceeded
					}
					assert.Equal(t, wantCode, op.Error.Code)
					assert.Contains(t, op.Error.Message, "cluster update did not complete before the deadline")
					assert.Contains(t, op.Error.Message, base.timeoutReason)
					resource, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).Get(ctx, operationtesting.TestClusterName)
					require.NoError(t, err)
					assert.Equal(t, coreapi.ProvisioningStateFailed, resource.ServiceProviderProperties.ProvisioningState)
					assert.Empty(t, resource.ServiceProviderProperties.ActiveOperationID)
				}
			}
			testCases = append(testCases, tc)
		}
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
			ctrl := gomock.NewController(t)

			resources := []any{}
			if tc.existingCluster != nil {
				resources = append(resources, tc.existingCluster)
			}
			if tc.existingOperation != nil {
				resources = append(resources, tc.existingOperation)
			}
			if tc.existingServiceProviderCluster != nil {
				resources = append(resources, tc.existingServiceProviderCluster)
			}

			mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, resources)
			require.NoError(t, err)

			var readDesires []*kubeapplierapi.ReadDesire
			if tc.cachedHostedClusterReadDesire != nil {
				readDesires = append(readDesires, tc.cachedHostedClusterReadDesire)
			}
			if tc.cachedControlPlaneClusterAutoscalerReadDesire != nil {
				readDesires = append(readDesires, tc.cachedControlPlaneClusterAutoscalerReadDesire)
			}

			clusterLister := tc.clusterLister
			if clusterLister == nil {
				clusterLister = &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDBClient}
			}
			activeOperationsLister := tc.activeOperationsLister
			if activeOperationsLister == nil {
				activeOperationsLister = &corelistertesting.DBActiveOperationLister{ResourcesDBClient: mockResourcesDBClient}
			}
			serviceProviderClusterLister := tc.serviceProviderClusterLister
			if serviceProviderClusterLister == nil {
				serviceProviderClusterLister = &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDBClient}
			}

			mockCSClient := ocm.NewMockClusterServiceClientSpec(ctrl)
			if tc.setupMockCSClient != nil {
				tc.setupMockCSClient(mockCSClient)
			}

			fakeClock := clocktesting.NewFakeClock(testClockNow)

			controller := &operationClusterUpdate{
				resourcesDBClient:               mockResourcesDBClient,
				clusterServiceClient:            mockCSClient,
				clusterLister:                   clusterLister,
				activeOperationsLister:          activeOperationsLister,
				serviceProviderClusterLister:    serviceProviderClusterLister,
				readDesireLister:                &kubeapplierlistertesting.SliceReadDesireLister{Desires: readDesires},
				notificationClient:              nil,
				clock:                           fakeClock,
				desiredVersionMismatchFirstSeen: lru.New(100000),
			}
			controller.statusCalculators, err = controller.newStatusCalculators()
			require.NoError(t, err)
			if !tc.seedMismatchFirstSeenAt.IsZero() {
				require.NotNil(t, tc.existingOperation)
				controller.desiredVersionMismatchFirstSeen.Add(tc.existingOperation.ResourceID.String(), tc.seedMismatchFirstSeenAt)
			}

			err = controller.SynchronizeOperation(ctx, fixture.OperationKey())
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			if tc.verifyDB != nil {
				tc.verifyDB(t, ctx, mockResourcesDBClient)
			}
		})
	}
}
