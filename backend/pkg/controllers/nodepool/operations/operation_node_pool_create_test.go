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
	"testing"
	"time"

	"github.com/blang/semver/v4"
	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/json"
	utilsclock "k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"

	arohcpv1alpha1 "github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1"
	"github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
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

const (
	testNodePoolVersion = "4.20.8"
)

func TestNodePoolCreateStatusHandlesClearedClusterServiceID(t *testing.T) {
	t.Parallel()
	fixture := operationtesting.NewNodePoolTestFixture()
	nodePool := fixture.NewNodePool()
	// Deletion can clear the ID after SynchronizeOperation validates its snapshot.
	nodePool.ServiceProviderProperties.ClusterServiceID = nil
	check := &nodePoolCreateClusterServiceCheck{
		nodePoolLister: &corelistertesting.SliceNodePoolLister{NodePools: []*coreapi.NodePool{nodePool}},
		// A cleared ID must prevent any further Cluster Service calls.
		clusterServiceClient: ocm.NewMockClusterServiceClientSpec(gomock.NewController(t)),
	}
	state, err := check.CalculateOperationStatus(t.Context(), fixture.NewOperation(cosmosstorageutils.OperationRequestCreate), struct{}{})
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, coreapi.ProvisioningStateProvisioning, state.ProvisioningState)
	assert.Contains(t, state.Message, "node pool cluster service id is not set")
}

func TestOperationNodePoolCreate_SynchronizeOperation(t *testing.T) {
	defaultNodePool := func(fixture *operationtesting.NodePoolTestFixture) *coreapi.NodePool {
		return newNodePoolWithVersion(fixture, testNodePoolVersion)
	}

	nodePoolWithoutCSID := func(fixture *operationtesting.NodePoolTestFixture) *coreapi.NodePool {
		np := newNodePoolWithVersion(fixture, testNodePoolVersion)
		np.ServiceProviderProperties.ClusterServiceID = nil
		return np
	}

	nodePoolWithDeletionTimestamp := func(fixture *operationtesting.NodePoolTestFixture) *coreapi.NodePool {
		np := newNodePoolWithVersion(fixture, testNodePoolVersion)
		np.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		return np
	}

	nodePoolWithMismatchedActiveOperationID := func(fixture *operationtesting.NodePoolTestFixture) *coreapi.NodePool {
		np := newNodePoolWithVersion(fixture, testNodePoolVersion)
		np.ServiceProviderProperties.ActiveOperationID = "other-operation"
		return np
	}

	nodePoolWithEmptyActiveOperationID := func(fixture *operationtesting.NodePoolTestFixture) *coreapi.NodePool {
		np := newNodePoolWithVersion(fixture, testNodePoolVersion)
		np.ServiceProviderProperties.ActiveOperationID = ""
		return np
	}

	nodePoolWithZeroReplicas := func(fixture *operationtesting.NodePoolTestFixture) *coreapi.NodePool {
		np := newNodePoolWithVersion(fixture, testNodePoolVersion)
		np.Properties.Replicas = 0
		np.Properties.AutoScaling = nil
		return np
	}

	nodePoolWithTwoReplicas := func(fixture *operationtesting.NodePoolTestFixture) *coreapi.NodePool {
		np := newNodePoolWithVersion(fixture, testNodePoolVersion)
		np.Properties.Replicas = 2
		return np
	}

	setupCSNodePoolStatus := func(t *testing.T, mock *ocm.MockClusterServiceClientSpec, fixture *operationtesting.NodePoolTestFixture, state, msg string) {
		t.Helper()
		nodePoolStatusBuilder := arohcpv1alpha1.NewNodePoolStatus().
			State(arohcpv1alpha1.NewNodePoolState().NodePoolStateValue(state))
		if msg != "" {
			nodePoolStatusBuilder = nodePoolStatusBuilder.Message(msg)
		}
		nodePoolStatus, err := nodePoolStatusBuilder.Build()
		require.NoError(t, err)
		mock.EXPECT().
			GetNodePoolStatus(gomock.Any(), fixture.NodePoolInternalID).
			Return(nodePoolStatus, nil)
	}

	fixture := operationtesting.NewNodePoolTestFixture()

	// newHypershiftNodePoolReadDesire builds the mirrored Hypershift NodePool; AllMachinesReady is
	// True unless allMachinesReadyMessage is set, in which case it is False with that message.
	newHypershiftNodePoolReadDesire := func(nodePool *coreapi.NodePool, allMachinesReadyMessage string) *kubeapplierapi.ReadDesire {
		readDesire := newNodePoolReadDesire(t, nodePool, fixture.NewCluster())
		if allMachinesReadyMessage == "" {
			return readDesire
		}
		hsNodePool := &v1beta1.NodePool{}
		require.NoError(t, json.Unmarshal(readDesire.Status.KubeContent.Raw, hsNodePool))
		for i := range hsNodePool.Status.Conditions {
			if hsNodePool.Status.Conditions[i].Type == v1beta1.NodePoolAllMachinesReadyConditionType {
				hsNodePool.Status.Conditions[i].Status = corev1.ConditionFalse
				hsNodePool.Status.Conditions[i].Reason = "NotReady"
				hsNodePool.Status.Conditions[i].Message = allMachinesReadyMessage
			}
		}
		raw, err := json.Marshal(hsNodePool)
		require.NoError(t, err)
		readDesire.Status.KubeContent.Raw = raw
		return readDesire
	}

	defaultDesiredVersionSetter := func(spnp *coreapi.ServiceProviderNodePool) {
		semverVersion := semver.MustParse(testNodePoolVersion)
		spnp.Spec.NodePoolVersion.DesiredVersion = &semverVersion
	}

	preconditionExistingOperation := fixture.NewOperation(cosmosstorageutils.OperationRequestCreate)
	preconditionListerOperation := fixture.NewOperation(cosmosstorageutils.OperationRequestCreate)
	preconditionListerOperation.CosmosETag = "stale-etag"
	// Not seeded to Cosmos, so PrepareForCreate never runs. operationbase.UpdateOperationStatus still
	// requires a non-zero InstanceVersion before it will attempt the etag-checked replace.
	preconditionListerOperation.InstanceVersion = 1

	tests := []struct {
		name              string
		clock             utilsclock.PassiveClock
		nodePool          func(fixture *operationtesting.NodePoolTestFixture) *coreapi.NodePool
		setupCSMock       func(t *testing.T, mock *ocm.MockClusterServiceClientSpec, fixture *operationtesting.NodePoolTestFixture)
		existingOperation *coreapi.Operation
		// cachedNodePoolReadDesire is the mirrored Hypershift NodePool the hypershiftNodePoolOperationState
		// source reads. When nil, the readDesireLister reports nothing cached, i.e. "not observed yet".
		cachedNodePoolReadDesire *kubeapplierapi.ReadDesire
		// serviceProviderNodePool for desired version validation testing.
		serviceProviderNodePool *coreapi.ServiceProviderNodePool
		// controllerDoc for version validation testing.
		controllerDoc *coreapi.Controller
		// When not set, the controller uses an active operations lister that contains the existingOperation
		activeOperationsLister corelisters.ActiveOperationLister
		expectError            bool
		verifyDB               func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient)
	}{
		{
			name:                     "node pool ready transitions to succeeded",
			nodePool:                 defaultNodePool,
			existingOperation:        fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			cachedNodePoolReadDesire: newHypershiftNodePoolReadDesire(fixture.NewNodePool(), ""),
			serviceProviderNodePool:  newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:            fixture.NewNodePoolVersionController([]metav1.Condition{}),
			setupCSMock: func(t *testing.T, mock *ocm.MockClusterServiceClientSpec, fixture *operationtesting.NodePoolTestFixture) {
				setupCSNodePoolStatus(t, mock, fixture, string(operationbase.NodePoolStateReady), "")
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateSucceeded, op.Status)

				nodePool, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).NodePools(operationtesting.TestClusterName).Get(ctx, operationtesting.TestNodePoolName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateSucceeded, nodePool.Properties.ProvisioningState)
				assert.Empty(t, nodePool.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:                     "node pool with zero replicas skips AllMachinesReady check",
			nodePool:                 nodePoolWithZeroReplicas,
			existingOperation:        fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			cachedNodePoolReadDesire: newHypershiftNodePoolReadDesire(nodePoolWithZeroReplicas(fixture), "NodePool set to no replicas"),
			serviceProviderNodePool:  newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:            fixture.NewNodePoolVersionController([]metav1.Condition{}),
			setupCSMock: func(t *testing.T, mock *ocm.MockClusterServiceClientSpec, fixture *operationtesting.NodePoolTestFixture) {
				setupCSNodePoolStatus(t, mock, fixture, string(operationbase.NodePoolStateReady), "")
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateSucceeded, op.Status)
			},
		},
		{
			name:                    "node pool installing transitions to provisioning",
			nodePool:                defaultNodePool,
			existingOperation:       fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			serviceProviderNodePool: newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:           fixture.NewNodePoolVersionController([]metav1.Condition{}),
			setupCSMock: func(t *testing.T, mock *ocm.MockClusterServiceClientSpec, fixture *operationtesting.NodePoolTestFixture) {
				setupCSNodePoolStatus(t, mock, fixture, string(operationbase.NodePoolStateInstalling), "")
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateProvisioning, op.Status)

				nodePool, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).NodePools(operationtesting.TestClusterName).Get(ctx, operationtesting.TestNodePoolName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateProvisioning, nodePool.Properties.ProvisioningState)
				assert.Equal(t, operationtesting.TestOperationName, nodePool.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:                    "node pool error transitions to failed",
			nodePool:                defaultNodePool,
			existingOperation:       fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			serviceProviderNodePool: newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:           fixture.NewNodePoolVersionController([]metav1.Condition{}),
			setupCSMock: func(t *testing.T, mock *ocm.MockClusterServiceClientSpec, fixture *operationtesting.NodePoolTestFixture) {
				setupCSNodePoolStatus(t, mock, fixture, string(operationbase.NodePoolStateError), "node pool creation failed")
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status)
				assert.NotNil(t, op.Error)
				assert.Equal(t, "[clusterServiceNodePoolStatus] node pool creation failed", op.Error.Message)

				nodePool, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).NodePools(operationtesting.TestClusterName).Get(ctx, operationtesting.TestNodePoolName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, nodePool.Properties.ProvisioningState)
				assert.Empty(t, nodePool.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			// Cluster Service reports Pending (Accepted-mapped), but the hypershift NodePool mirror
			// has not been cached yet either, and that source now correctly reports Provisioning
			// (not Accepted) while waiting -- so the merged worst state is Provisioning.
			name:                    "node pool pending shows provisioning while hypershift mirror not cached",
			nodePool:                defaultNodePool,
			existingOperation:       fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			serviceProviderNodePool: newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:           fixture.NewNodePoolVersionController([]metav1.Condition{}),
			setupCSMock: func(t *testing.T, mock *ocm.MockClusterServiceClientSpec, fixture *operationtesting.NodePoolTestFixture) {
				setupCSNodePoolStatus(t, mock, fixture, string(operationbase.NodePoolStatePending), "")
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateProvisioning, op.Status)
			},
		},
		{
			name:                    "node pool validating shows provisioning while hypershift mirror not cached",
			nodePool:                defaultNodePool,
			existingOperation:       fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			serviceProviderNodePool: newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:           fixture.NewNodePoolVersionController([]metav1.Condition{}),
			setupCSMock: func(t *testing.T, mock *ocm.MockClusterServiceClientSpec, fixture *operationtesting.NodePoolTestFixture) {
				setupCSNodePoolStatus(t, mock, fixture, string(operationbase.NodePoolStateValidating), "")
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateProvisioning, op.Status)
			},
		},
		{
			name:                    "ClusterServiceID nil remains provisioning",
			nodePool:                nodePoolWithoutCSID,
			existingOperation:       fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			serviceProviderNodePool: newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:           fixture.NewNodePoolVersionController([]metav1.Condition{}),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateProvisioning, op.Status)
			},
		},
		{
			name:                    "ActiveOperationID mismatch skips reconciliation",
			nodePool:                nodePoolWithMismatchedActiveOperationID,
			existingOperation:       fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			serviceProviderNodePool: newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:           fixture.NewNodePoolVersionController([]metav1.Condition{}),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
			},
		},
		{
			name:                    "empty ActiveOperationID skips reconciliation",
			nodePool:                nodePoolWithEmptyActiveOperationID,
			existingOperation:       fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			serviceProviderNodePool: newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:           fixture.NewNodePoolVersionController([]metav1.Condition{}),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
			},
		},
		{
			name:                    "DeletionTimestamp set skips reconciliation",
			nodePool:                nodePoolWithDeletionTimestamp,
			existingOperation:       fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			serviceProviderNodePool: newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:           fixture.NewNodePoolVersionController([]metav1.Condition{}),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
			},
		},
		{
			name:  "deadline exceeded marks operation as failed",
			clock: clocktesting.NewFakePassiveClock(operationtesting.MustParseTime("2025-01-15T12:00:00Z")),
			nodePool: func(fixture *operationtesting.NodePoolTestFixture) *coreapi.NodePool {
				np := newNodePoolWithVersion(fixture, testNodePoolVersion)
				deadline := metav1.NewTime(operationtesting.MustParseTime("2025-01-15T11:30:00Z"))
				np.ServiceProviderProperties.CreateOperationCompletionDeadline = &deadline
				return np
			},
			existingOperation:       fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			serviceProviderNodePool: newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:           fixture.NewNodePoolVersionController([]metav1.Condition{}),
			setupCSMock: func(t *testing.T, mock *ocm.MockClusterServiceClientSpec, fixture *operationtesting.NodePoolTestFixture) {
				setupCSNodePoolStatus(t, mock, fixture, string(operationbase.NodePoolStateInstalling), "")
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status)
				require.NotNil(t, op.Error)
				assert.Equal(t, coreapi.CloudErrorCodeDeadlineExceeded, op.Error.Code)
				assert.Contains(t, op.Error.Message, "node pool creation did not complete before the deadline")
				assert.Contains(t, op.Error.Message, "cluster service node pool is installing")
			},
		},
		{
			// Cluster Service reports no message. Once the deadline is exceeded, the error keeps
			// the deadline sentence and appends the Hypershift NodePool AllMachinesReady message.
			name:  "deadline exceeded surfaces hypershift AllMachinesReady message",
			clock: clocktesting.NewFakePassiveClock(operationtesting.MustParseTime("2025-01-15T12:00:00Z")),
			nodePool: func(fixture *operationtesting.NodePoolTestFixture) *coreapi.NodePool {
				np := nodePoolWithTwoReplicas(fixture)
				deadline := metav1.NewTime(operationtesting.MustParseTime("2025-01-15T11:30:00Z"))
				np.ServiceProviderProperties.CreateOperationCompletionDeadline = &deadline
				return np
			},
			existingOperation:        fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			cachedNodePoolReadDesire: newHypershiftNodePoolReadDesire(nodePoolWithTwoReplicas(fixture), "1 of 1 machines are not ready\nMachine test-nodepool-abcde: Failed: virtualmachine failed to create or update. ERROR CODE: RequestDisallowedByPolicy"),
			serviceProviderNodePool:  newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:            fixture.NewNodePoolVersionController([]metav1.Condition{}),
			setupCSMock: func(t *testing.T, mock *ocm.MockClusterServiceClientSpec, fixture *operationtesting.NodePoolTestFixture) {
				setupCSNodePoolStatus(t, mock, fixture, string(operationbase.NodePoolStateInstalling), "")
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status)
				require.NotNil(t, op.Error)
				assert.Equal(t, coreapi.CloudErrorCodeDeadlineExceeded, op.Error.Code)
				assert.Contains(t, op.Error.Message, "node pool creation did not complete before the deadline")
				assert.Contains(t, op.Error.Message, "AllMachinesReady")
				assert.Contains(t, op.Error.Message, "RequestDisallowedByPolicy")
			},
		},
		{
			name:  "deadline not yet exceeded continues with provisioning",
			clock: clocktesting.NewFakePassiveClock(operationtesting.MustParseTime("2025-01-15T11:00:00Z")),
			nodePool: func(fixture *operationtesting.NodePoolTestFixture) *coreapi.NodePool {
				np := newNodePoolWithVersion(fixture, testNodePoolVersion)
				deadline := metav1.NewTime(operationtesting.MustParseTime("2025-01-15T11:30:00Z"))
				np.ServiceProviderProperties.CreateOperationCompletionDeadline = &deadline
				return np
			},
			existingOperation:       fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			serviceProviderNodePool: newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:           fixture.NewNodePoolVersionController([]metav1.Condition{}),
			setupCSMock: func(t *testing.T, mock *ocm.MockClusterServiceClientSpec, fixture *operationtesting.NodePoolTestFixture) {
				setupCSNodePoolStatus(t, mock, fixture, string(operationbase.NodePoolStateInstalling), "")
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateProvisioning, op.Status)
			},
		},
		{
			name:                    "precondition failed on status update is ignored",
			nodePool:                defaultNodePool,
			existingOperation:       preconditionExistingOperation,
			serviceProviderNodePool: newServiceProviderNodePool(fixture, defaultDesiredVersionSetter), controllerDoc: fixture.NewNodePoolVersionController([]metav1.Condition{}),
			activeOperationsLister: &corelistertesting.SliceActiveOperationLister{
				Operations: []*coreapi.Operation{preconditionListerOperation},
			},
			setupCSMock: func(t *testing.T, mock *ocm.MockClusterServiceClientSpec, fixture *operationtesting.NodePoolTestFixture) {
				setupCSNodePoolStatus(t, mock, fixture, string(operationbase.NodePoolStateReady), "")
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status, "operation should be unchanged after optimistic concurrency conflict")
			},
		},
		{
			name:     "version validation in progress operation proceeds to check other states",
			nodePool: nodePoolWithoutCSID,
			serviceProviderNodePool: newServiceProviderNodePool(fixture, func(spnp *coreapi.ServiceProviderNodePool) {
				spnp.Spec.NodePoolVersion.DesiredVersion = nil
			}),
			controllerDoc:     fixture.NewNodePoolVersionController([]metav1.Condition{}),
			existingOperation: fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				// Version validation returns Accepted ("Waiting for version to be accepted")
				// Hypershift check returns Provisioning ("Waiting for Hypershift node pool object to be created")
				// SummarizeOperationStates picks Provisioning as the more progressed state
				assert.Equal(t, coreapi.ProvisioningStateProvisioning, op.Status, "operation should be in Provisioning while waiting for resources")
				assert.Nil(t, op.Error, "operation should have no error")
			},
		},
		{
			name:     "version validation failed transitions operation to Failed",
			nodePool: nodePoolWithoutCSID,
			serviceProviderNodePool: newServiceProviderNodePool(fixture, func(spnp *coreapi.ServiceProviderNodePool) {
				spnp.Spec.NodePoolVersion.DesiredVersion = nil
			}),
			controllerDoc: fixture.NewNodePoolVersionController([]metav1.Condition{
				{
					Type:    coreapi.ControllerConditionTypeIntentFailed,
					Status:  metav1.ConditionTrue,
					Reason:  coreapi.VersionUpgradeNotAcceptedReason,
					Message: "Version 4.20.8 not found",
				},
			}),
			existingOperation: fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status, "operation should transition to Failed when version validation fails")
				assert.Equal(t, coreapi.CloudErrorCodeInvalidRequestContent, op.Error.Code)
				assert.Contains(t, op.Error.Message, "Version 4.20.8 not found")
			},
		},
		{
			name:     "version mismatch fails operation with InternalServerError",
			nodePool: nodePoolWithoutCSID,
			serviceProviderNodePool: newServiceProviderNodePool(fixture, func(spnp *coreapi.ServiceProviderNodePool) {
				semverVersion := semver.MustParse("4.20.9") // Different from customer desiredversion
				spnp.Spec.NodePoolVersion.DesiredVersion = &semverVersion
			}),
			controllerDoc:     fixture.NewNodePoolVersionController([]metav1.Condition{}),
			existingOperation: fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status, "operation should fail when desired version doesn't match customer version")
				assert.Equal(t, coreapi.CloudErrorCodeInternalServerError, op.Error.Code)
				assert.Contains(t, op.Error.Message, "Could not resolve version 4.20.8")
			},
		},
		{
			// The NodePoolVersion controller writes its document on its first sync, which races
			// this one on the same informer event. Its absence must read as "not reported yet",
			// not as an observation error that fails the reconcile on every fresh create.
			name:     "missing NodePoolVersion controller document waits instead of erroring",
			nodePool: nodePoolWithoutCSID,
			serviceProviderNodePool: newServiceProviderNodePool(fixture, func(spnp *coreapi.ServiceProviderNodePool) {
				spnp.Spec.NodePoolVersion.DesiredVersion = nil
			}),
			controllerDoc:     nil,
			existingOperation: fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateProvisioning, op.Status, "operation should keep waiting while the version controller has not reported")
				assert.Nil(t, op.Error, "a not-yet-written controller document is not an operation error")
			},
		},
		{
			name: "unparseable customer version fails operation with InvalidRequestContent",
			nodePool: func(fixture *operationtesting.NodePoolTestFixture) *coreapi.NodePool {
				np := nodePoolWithoutCSID(fixture)
				np.Properties.Version.ID = "not-a-semver"
				return np
			},
			serviceProviderNodePool: newServiceProviderNodePool(fixture, defaultDesiredVersionSetter),
			controllerDoc:           fixture.NewNodePoolVersionController([]metav1.Condition{}),
			existingOperation:       fixture.NewOperation(cosmosstorageutils.OperationRequestCreate),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status, "an unparseable version cannot be resolved by retrying")
				assert.Equal(t, coreapi.CloudErrorCodeInvalidRequestContent, op.Error.Code)
				assert.Contains(t, op.Error.Message, `Invalid version format "not-a-semver"`)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ctx = utils.ContextWithLogger(ctx, testr.New(t))
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			cluster := fixture.NewCluster()
			nodePool := tt.nodePool(fixture)

			// Seed the optional documents only when supplied: a nil pointer in the slice is a
			// typed nil, which still matches its case in addResource and is dereferenced there.
			resources := []any{cluster, nodePool, tt.existingOperation}
			if tt.serviceProviderNodePool != nil {
				resources = append(resources, tt.serviceProviderNodePool)
			}
			if tt.controllerDoc != nil {
				resources = append(resources, tt.controllerDoc)
			}
			mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, resources)
			require.NoError(t, err)

			activeOperationsLister := tt.activeOperationsLister
			if activeOperationsLister == nil {
				activeOperationsLister = &corelistertesting.DBActiveOperationLister{ResourcesDBClient: mockResourcesDBClient}
			}

			mockCSClient := ocm.NewMockClusterServiceClientSpec(ctrl)
			if tt.setupCSMock != nil {
				tt.setupCSMock(t, mockCSClient, fixture)
			}

			testClock := tt.clock
			if testClock == nil {
				testClock = utilsclock.RealClock{}
			}
			readDesireLister := &kubeapplierlistertesting.SliceReadDesireLister{}
			if tt.cachedNodePoolReadDesire != nil {
				readDesireLister.Desires = []*kubeapplierapi.ReadDesire{tt.cachedNodePoolReadDesire}
			}
			serviceProviderNodePoolLister := &corelistertesting.SliceServiceProviderNodePoolLister{}
			if tt.serviceProviderNodePool != nil {
				serviceProviderNodePoolLister.ServiceProviderNodePools = []*coreapi.ServiceProviderNodePool{tt.serviceProviderNodePool}
			}
			controller := &operationNodePoolCreate{
				clock:                         testClock,
				resourcesDBClient:             mockResourcesDBClient,
				activeOperationsLister:        activeOperationsLister,
				nodePoolLister:                &corelistertesting.DBNodePoolLister{ResourcesDBClient: mockResourcesDBClient},
				subscriptionLister:            &corelistertesting.DBSubscriptionLister{ResourcesDBClient: mockResourcesDBClient},
				serviceProviderNodePoolLister: serviceProviderNodePoolLister,
				readDesireLister:              readDesireLister,
				clusterServiceClient:          mockCSClient,
				notificationClient:            nil,
			}
			controller.statusCalculators, err = controller.newStatusCalculators()
			require.NoError(t, err)

			err = controller.SynchronizeOperation(ctx, fixture.OperationKey())
			if tt.expectError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			if tt.verifyDB != nil {
				tt.verifyDB(t, ctx, mockResourcesDBClient)
			}
		})
	}
}

func newNodePoolWithVersion(fixture *operationtesting.NodePoolTestFixture, version string) *coreapi.NodePool {
	np := fixture.NewNodePool()
	np.Properties.Version = coreapi.NodePoolVersionProfile{
		ID:           version,
		ChannelGroup: "stable",
	}
	return np
}

func newServiceProviderNodePool(fixture *operationtesting.NodePoolTestFixture, modifier func(*coreapi.ServiceProviderNodePool)) *coreapi.ServiceProviderNodePool {
	spnp := fixture.NewServiceProviderNodePool()
	if modifier != nil {
		modifier(spnp)
	}
	return spnp
}
