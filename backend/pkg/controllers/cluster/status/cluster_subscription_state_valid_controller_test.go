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

package status

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/statusutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
)

// newTestClusterNamed builds a minimal Cluster in the shared test subscription
// so the fan-out can be exercised with more than one cluster.
func newTestClusterNamed(resourceGroupName, clusterName string, opts ...func(*coreapi.Cluster)) *coreapi.Cluster {
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + statusutils.TestSubscriptionID +
			"/resourceGroups/" + resourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + clusterName,
	))
	cluster := &coreapi.Cluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
		TrackedResource: coreapi.TrackedResource{
			Resource: coreapi.Resource{
				ID:   resourceID,
				Name: clusterName,
				Type: resourceID.ResourceType.String(),
			},
		},
	}
	for _, opt := range opts {
		opt(cluster)
	}
	return cluster
}

func newTestSubscription(state coreapi.SubscriptionState) *coreapi.Subscription {
	resourceID := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + statusutils.TestSubscriptionID))
	return &coreapi.Subscription{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(statusutils.TestSubscriptionID),
		},
		State: state,
	}
}

// newTestSubscriptionStateValidController wires the syncer against a mock Cosmos DB
// seeded with the given documents.
func newTestSubscriptionStateValidController(ctx context.Context, t *testing.T, seed []any) (*clusterSubscriptionStateValidController, *corecosmosstoragetesting.MockResourcesDBClient) {
	t.Helper()
	mockDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, seed)
	require.NoError(t, err)

	return &clusterSubscriptionStateValidController{
		subscriptionLister: &corelistertesting.DBSubscriptionLister{ResourcesDBClient: mockDB},
		clusterLister:      &corelistertesting.DBClusterLister{ResourcesDBClient: mockDB},
		resourcesDBClient:  mockDB,
	}, mockDB
}

func TestClusterSubscriptionStateValidController_SyncOnce(t *testing.T) {
	deletingNow := metav1.Now()

	tests := []struct {
		name  string
		state coreapi.SubscriptionState
		// noSubscriptionDoc omits the subscription document entirely.
		noSubscriptionDoc bool
		cluster           *coreapi.Cluster
		// wantStatus and wantReason describe the expected SubscriptionStateValid
		// condition. An empty wantReason means the condition must remain absent.
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name:       "Registered marks the cluster valid",
			state:      coreapi.SubscriptionStateRegistered,
			cluster:    newTestClusterNamed(statusutils.TestResourceGroupName, statusutils.TestClusterName),
			wantStatus: metav1.ConditionTrue,
			wantReason: statusutils.SubscriptionStateValidConditionReasonValid,
		},
		{
			name:       "Suspended marks the cluster invalid",
			state:      coreapi.SubscriptionStateSuspended,
			cluster:    newTestClusterNamed(statusutils.TestResourceGroupName, statusutils.TestClusterName),
			wantStatus: metav1.ConditionFalse,
			wantReason: statusutils.SubscriptionStateValidConditionReasonSuspended,
		},
		{
			name:       "Warned marks the cluster invalid",
			state:      coreapi.SubscriptionStateWarned,
			cluster:    newTestClusterNamed(statusutils.TestResourceGroupName, statusutils.TestClusterName),
			wantStatus: metav1.ConditionFalse,
			wantReason: statusutils.SubscriptionStateValidConditionReasonWarned,
		},
		{
			name:       "Unregistered marks the cluster invalid",
			state:      coreapi.SubscriptionStateUnregistered,
			cluster:    newTestClusterNamed(statusutils.TestResourceGroupName, statusutils.TestClusterName),
			wantStatus: metav1.ConditionFalse,
			wantReason: statusutils.SubscriptionStateValidConditionReasonUnregistered,
		},
		{
			name:       "Deleted marks the cluster invalid",
			state:      coreapi.SubscriptionStateDeleted,
			cluster:    newTestClusterNamed(statusutils.TestResourceGroupName, statusutils.TestClusterName),
			wantStatus: metav1.ConditionFalse,
			wantReason: statusutils.SubscriptionStateValidConditionReasonDeleted,
		},
		{
			name:       "unobserved state marks the cluster unknown",
			state:      "",
			cluster:    newTestClusterNamed(statusutils.TestResourceGroupName, statusutils.TestClusterName),
			wantStatus: metav1.ConditionUnknown,
			wantReason: statusutils.SubscriptionStateValidConditionReasonStateUnknown,
		},
		{
			name:              "missing subscription document writes nothing",
			noSubscriptionDoc: true,
			cluster:           newTestClusterNamed(statusutils.TestResourceGroupName, statusutils.TestClusterName),
			wantReason:        "",
		},
		{
			name:  "deleting cluster is skipped",
			state: coreapi.SubscriptionStateSuspended,
			cluster: newTestClusterNamed(statusutils.TestResourceGroupName, statusutils.TestClusterName, func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.DeletionTimestamp = &deletingNow
			}),
			wantReason: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			seed := []any{tc.cluster}
			if !tc.noSubscriptionDoc {
				seed = append(seed, newTestSubscription(tc.state))
			}
			syncer, mockDB := newTestSubscriptionStateValidController(ctx, t, seed)

			err := syncer.SyncOnce(ctx, controllerutils.SubscriptionKey{SubscriptionID: statusutils.TestSubscriptionID})
			require.NoError(t, err)

			updated, err := mockDB.HCPClusters(statusutils.TestSubscriptionID, statusutils.TestResourceGroupName).Get(ctx, statusutils.TestClusterName)
			require.NoError(t, err)

			cond := apimeta.FindStatusCondition(updated.Status.UserFacingConditions, statusutils.SubscriptionStateValidConditionType)
			if tc.wantReason == "" {
				assert.Nil(t, cond, "SubscriptionStateValid must remain absent")
				return
			}
			require.NotNil(t, cond, "SubscriptionStateValid must be set")
			assert.Equal(t, tc.wantStatus, cond.Status, "status")
			assert.Equal(t, tc.wantReason, cond.Reason, "reason")
		})
	}
}

// TestClusterSubscriptionStateValidController_FansOutToEveryClusterInSubscription covers
// the propagation half: one subscription key must reach every cluster in that
// subscription, across resource groups.
func TestClusterSubscriptionStateValidController_FansOutToEveryClusterInSubscription(t *testing.T) {
	ctx := context.Background()

	clusters := []*coreapi.Cluster{
		newTestClusterNamed("rg-one", "cluster-a"),
		newTestClusterNamed("rg-one", "cluster-b"),
		newTestClusterNamed("rg-two", "cluster-c"),
	}
	seed := []any{newTestSubscription(coreapi.SubscriptionStateSuspended)}
	for _, cluster := range clusters {
		seed = append(seed, cluster)
	}
	syncer, mockDB := newTestSubscriptionStateValidController(ctx, t, seed)

	require.NoError(t, syncer.SyncOnce(ctx, controllerutils.SubscriptionKey{SubscriptionID: statusutils.TestSubscriptionID}))

	for _, cluster := range clusters {
		resourceID := cluster.GetResourceID()
		updated, err := mockDB.HCPClusters(resourceID.SubscriptionID, resourceID.ResourceGroupName).Get(ctx, resourceID.Name)
		require.NoError(t, err, "failed to read back %s", resourceID)

		cond := apimeta.FindStatusCondition(updated.Status.UserFacingConditions, statusutils.SubscriptionStateValidConditionType)
		require.NotNil(t, cond, "%s was not marked", resourceID)
		assert.Equal(t, statusutils.SubscriptionStateValidConditionReasonSuspended, cond.Reason, "reason on %s", resourceID)
	}
}

func TestClusterSubscriptionStateValidController_SuspendRestoreRoundTrip(t *testing.T) {
	ctx := context.Background()

	key := controllerutils.SubscriptionKey{SubscriptionID: statusutils.TestSubscriptionID}
	seed := []any{
		newTestSubscription(coreapi.SubscriptionStateRegistered),
		newTestClusterNamed(statusutils.TestResourceGroupName, statusutils.TestClusterName),
	}
	syncer, mockDB := newTestSubscriptionStateValidController(ctx, t, seed)

	readCondition := func() *metav1.Condition {
		t.Helper()
		updated, err := mockDB.HCPClusters(statusutils.TestSubscriptionID, statusutils.TestResourceGroupName).Get(ctx, statusutils.TestClusterName)
		require.NoError(t, err)
		return apimeta.FindStatusCondition(updated.Status.UserFacingConditions, statusutils.SubscriptionStateValidConditionType)
	}

	setSubscriptionState := func(state coreapi.SubscriptionState) {
		t.Helper()
		subscription, err := mockDB.Subscriptions().Get(ctx, statusutils.TestSubscriptionID)
		require.NoError(t, err)
		subscription.State = state
		_, err = mockDB.Subscriptions().Replace(ctx, subscription, nil)
		require.NoError(t, err)
	}

	require.NoError(t, syncer.SyncOnce(ctx, key))
	cond := readCondition()
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status, "a Registered subscription starts valid")

	setSubscriptionState(coreapi.SubscriptionStateSuspended)
	require.NoError(t, syncer.SyncOnce(ctx, key))
	cond = readCondition()
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status, "suspension must flip the condition")
	assert.Equal(t, statusutils.SubscriptionStateValidConditionReasonSuspended, cond.Reason, "reason after suspension")

	setSubscriptionState(coreapi.SubscriptionStateRegistered)
	require.NoError(t, syncer.SyncOnce(ctx, key))
	cond = readCondition()
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status, "restore must clear the condition with no separate undo path")
	assert.Equal(t, statusutils.SubscriptionStateValidConditionReasonValid, cond.Reason, "reason after restore")
}

// TestClusterSubscriptionStateValidController_LeavesOtherConditionsAlone guards two
// boundaries at once: this controller shares Status.UserFacingConditions with
// ClusterRequirementsValidAggregator and must not disturb its condition, and it
// must leave the internal Status.Conditions — where ClusterDegradedAggregator
// records real, ARO HCP actionable faults — untouched entirely.
func TestClusterSubscriptionStateValidController_LeavesOtherConditionsAlone(t *testing.T) {
	ctx := context.Background()

	degraded := metav1.Condition{
		Type:               statusutils.DegradedConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             "SomeControllerName_ThingBroke",
		Message:            "something is actually broken",
		LastTransitionTime: metav1.NewTime(statusutils.FixedNow),
	}
	requirementsValid := metav1.Condition{
		Type:               statusutils.RequirementsValidConditionType,
		Status:             metav1.ConditionFalse,
		Reason:             statusutils.RequirementsValidConditionReasonDegraded,
		Message:            "AValidation: subnet too small",
		LastTransitionTime: metav1.NewTime(statusutils.FixedNow),
	}
	cluster := newTestClusterNamed(statusutils.TestResourceGroupName, statusutils.TestClusterName, func(c *coreapi.Cluster) {
		c.Status.Conditions = []metav1.Condition{degraded}
		c.Status.UserFacingConditions = []metav1.Condition{requirementsValid}
	})
	syncer, mockDB := newTestSubscriptionStateValidController(ctx, t, []any{
		newTestSubscription(coreapi.SubscriptionStateSuspended),
		cluster,
	})

	require.NoError(t, syncer.SyncOnce(ctx, controllerutils.SubscriptionKey{SubscriptionID: statusutils.TestSubscriptionID}))

	updated, err := mockDB.HCPClusters(statusutils.TestSubscriptionID, statusutils.TestResourceGroupName).Get(ctx, statusutils.TestClusterName)
	require.NoError(t, err)

	require.Len(t, updated.Status.Conditions, 1,
		"the internal conditions are owned by other controllers and must not be written here")
	gotDegraded := updated.Status.Conditions[0]
	assert.Equal(t, degraded.Type, gotDegraded.Type, "Degraded type must be untouched")
	assert.Equal(t, degraded.Status, gotDegraded.Status, "Degraded status must be untouched")
	assert.Equal(t, degraded.Reason, gotDegraded.Reason, "Degraded reason must be untouched")
	assert.Equal(t, degraded.Message, gotDegraded.Message, "Degraded message must be untouched")

	gotRequirementsValid := apimeta.FindStatusCondition(updated.Status.UserFacingConditions, statusutils.RequirementsValidConditionType)
	require.NotNil(t, gotRequirementsValid, "RequirementsValid must survive on the shared user-facing slice")
	assert.Equal(t, requirementsValid.Status, gotRequirementsValid.Status, "RequirementsValid status must be untouched")
	assert.Equal(t, requirementsValid.Reason, gotRequirementsValid.Reason, "RequirementsValid reason must be untouched")
	assert.Equal(t, requirementsValid.Message, gotRequirementsValid.Message, "RequirementsValid message must be untouched")

	gotSubscription := apimeta.FindStatusCondition(updated.Status.UserFacingConditions, statusutils.SubscriptionStateValidConditionType)
	require.NotNil(t, gotSubscription, "SubscriptionStateValid must be added alongside RequirementsValid")
	assert.Equal(t, metav1.ConditionFalse, gotSubscription.Status, "SubscriptionStateValid status")

	assert.Len(t, updated.Status.UserFacingConditions, 2, "exactly the two user-facing conditions, in 2 of the 10 available slots")
}
