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

package azureresources

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilsclock "k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	azureclient "github.com/Azure/ARO-HCP/backend/pkg/azure/client"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	testSubscriptionID    = "00000000-0000-0000-0000-000000000000"
	testResourceGroupName = "test-rg"
	testClusterName       = "test-cluster"
	testTenantID          = "test-tenant-id"
	testManagedRGName     = "test-managed-rg"
)

// testManagedResourceGroupID returns the resource ID the controller derives from
// the cluster's CustomerProperties.Platform.ManagedResourceGroup.
func testManagedResourceGroupID(t *testing.T) *azcorearm.ResourceID {
	t.Helper()
	return metadataapi.Must(coreapihelpers.ToResourceGroupResourceID(testSubscriptionID, testManagedRGName))
}

// newTestCluster builds a Cluster addressable by the mock
// ResourcesDBClient with the given managed resource group name and deletion state.
func newTestCluster(deleting bool) *coreapi.Cluster {
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName,
	))

	cluster := &coreapi.Cluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
		TrackedResource: coreapi.TrackedResource{
			Resource: coreapi.Resource{
				ID:   resourceID,
				Name: testClusterName,
				Type: resourceID.ResourceType.String(),
			},
		},
	}
	cluster.CustomerProperties.Platform.ManagedResourceGroup = testManagedRGName
	if deleting {
		cluster.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	}
	return cluster
}

// newTestServiceProviderCluster builds a ServiceProviderCluster addressable by the
// mock ResourcesDBClient with the given managed resource group reference.
func newTestServiceProviderCluster(reference coreapi.AzureReference) *coreapi.ServiceProviderCluster {
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName +
			"/" + coreapi.ServiceProviderClusterResourceTypeName +
			"/" + coreapi.ServiceProviderClusterResourceName,
	))

	serviceProviderCluster := &coreapi.ServiceProviderCluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
	}
	serviceProviderCluster.Status.AzureResources.ManagedResourceGroup = reference
	return serviceProviderCluster
}

// newTestSubscription builds a Subscription for the SliceSubscriptionLister with
// the given tenant ID.
func newTestSubscription(tenantID *string) *coreapi.Subscription {
	subscriptionResourceID := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID))
	return &coreapi.Subscription{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   subscriptionResourceID,
			PartitionKey: strings.ToLower(subscriptionResourceID.SubscriptionID),
		},
		Properties: &coreapi.SubscriptionProperties{
			TenantId: tenantID,
		},
	}
}

// resourceGroupNotFoundError returns an *azcore.ResponseError that
// azureclient.IsResourceGroupNotFoundErr recognizes as a missing resource group.
func resourceGroupNotFoundError() *azcore.ResponseError {
	return &azcore.ResponseError{
		ErrorCode:  "ResourceGroupNotFound",
		StatusCode: http.StatusNotFound,
		RawResponse: &http.Response{
			Status:     "404 Not Found",
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"ResourceGroupNotFound","message":"Resource group not found."}}`)),
			Request: &http.Request{
				Method: http.MethodGet,
				URL:    &url.URL{Scheme: "https", Host: "management.azure.com", Path: "/rg"},
			},
		},
	}
}

// resourceGroupPresentResponseWithState returns a Get response describing an existing
// managed resource group whose ManagedBy is set to the given owner resource ID and
// whose provisioning state is the given value.
func resourceGroupPresentResponseWithState(managedBy, provisioningState string) armresources.ResourceGroupsClientGetResponse {
	return armresources.ResourceGroupsClientGetResponse{
		ResourceGroup: armresources.ResourceGroup{
			Name:      ptr.To(testManagedRGName),
			ManagedBy: ptr.To(managedBy),
			Properties: &armresources.ResourceGroupProperties{
				ProvisioningState: ptr.To(provisioningState),
			},
		},
	}
}

// resourceGroupPresentResponse returns a Get response describing an existing managed
// resource group whose ManagedBy is set to the given owner resource ID
// (ProvisioningState=Succeeded).
func resourceGroupPresentResponse(managedBy string) armresources.ResourceGroupsClientGetResponse {
	return resourceGroupPresentResponseWithState(managedBy, "Succeeded")
}

// resourceGroupPresentResponseUnclaimed returns a Get response describing an
// existing managed resource group with no ManagedBy set (unclaimed by any cluster).
func resourceGroupPresentResponseUnclaimed() armresources.ResourceGroupsClientGetResponse {
	return armresources.ResourceGroupsClientGetResponse{
		ResourceGroup: armresources.ResourceGroup{
			Name: ptr.To(testManagedRGName),
			Properties: &armresources.ResourceGroupProperties{
				ProvisioningState: ptr.To("Succeeded"),
			},
		},
	}
}

// resourceGroupCreatedResponseWithState returns a CreateOrUpdate response describing a
// managed resource group owned by the given ManagedBy and in the given provisioning
// state.
func resourceGroupCreatedResponseWithState(managedBy, provisioningState string) armresources.ResourceGroupsClientCreateOrUpdateResponse {
	return armresources.ResourceGroupsClientCreateOrUpdateResponse{
		ResourceGroup: armresources.ResourceGroup{
			Name:      ptr.To(testManagedRGName),
			ManagedBy: ptr.To(managedBy),
			Properties: &armresources.ResourceGroupProperties{
				ProvisioningState: ptr.To(provisioningState),
			},
		},
	}
}

// resourceGroupCreatedResponse returns a successful CreateOrUpdate response for a
// managed resource group owned by the given ManagedBy (ProvisioningState=Succeeded).
func resourceGroupCreatedResponse(managedBy string) armresources.ResourceGroupsClientCreateOrUpdateResponse {
	return resourceGroupCreatedResponseWithState(managedBy, "Succeeded")
}

// fakeAfterEnqueuer records EnqueueAfter calls so tests can assert that the syncer
// scheduled a delayed requeue (and with what delay). It mirrors the fake used by the
// cluster/nodepool validation controllers.
type fakeAfterEnqueuer struct {
	enqueuedKeys      []any
	enqueuedDurations []time.Duration
}

func (f *fakeAfterEnqueuer) EnqueueAfter(keyObj any, duration time.Duration) {
	f.enqueuedKeys = append(f.enqueuedKeys, keyObj)
	f.enqueuedDurations = append(f.enqueuedDurations, duration)
}

// TestManagedResourceGroupSyncerSyncOnce exercises the switch-based reconcile and
// deletion paths end to end through the mock Cosmos DB, listers, and Azure client.
func TestManagedResourceGroupSyncerSyncOnce(t *testing.T) {
	t.Parallel()

	mrgID := testManagedResourceGroupID(t)
	// ownerClusterID is the ManagedBy value that marks the resource group as owned
	// by this cluster.
	ownerClusterID := newTestCluster(false).ID.String()
	// differentOwnerID is a valid but foreign ManagedBy value (owned by a different
	// cluster) used to exercise the "exists but owned by another cluster" error path.
	differentOwnerID := "/subscriptions/" + testSubscriptionID +
		"/resourceGroups/" + testResourceGroupName +
		"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/other-cluster"
	// sameOwnerDifferentCasingID is this cluster's own ID as Azure returns it:
	// identical to ownerClusterID except for the provider-namespace casing
	// ("Microsoft.RedHatOpenshift" vs "Microsoft.RedHatOpenShift"). ARM IDs are
	// case-insensitive, so this must be treated as owned by THIS cluster (regression
	// guard for the observe-controller hot loop).
	sameOwnerDifferentCasingID := strings.Replace(ownerClusterID, "Microsoft.RedHatOpenShift", "Microsoft.RedHatOpenshift", 1)

	testCases := []struct {
		name                 string
		deleting             bool
		initialReference     coreapi.AzureReference
		getResponse          armresources.ResourceGroupsClientGetResponse
		getErr               error
		expectCreateOrUpdate bool
		createResponse       armresources.ResourceGroupsClientCreateOrUpdateResponse
		createErr            error
		expectErr            bool
		expectErrContains    string
		expectAzure          *azcorearm.ResourceID
		expectPending        *azcorearm.ResourceID
		// expectRequeue asserts that the syncer persisted a deadline and scheduled a poll.
		expectRequeue bool
	}{
		{
			// Not found: the controller now CREATES the resource group (claiming
			// ownership via ManagedBy) and, on success, records it as the confirmed
			// AzureResource while clearing the pending marker set before the Get.
			name:                 "not deleting and resource group missing creates it and records confirmed",
			deleting:             false,
			initialReference:     coreapi.AzureReference{},
			getResponse:          armresources.ResourceGroupsClientGetResponse{},
			getErr:               resourceGroupNotFoundError(),
			expectCreateOrUpdate: true,
			createResponse:       resourceGroupCreatedResponse(ownerClusterID),
			expectAzure:          mrgID,
			expectPending:        nil,
		},
		{
			// Create failure: the pending marker recorded before the Get stays in place
			// so a later pass retries, and no actual is set.
			name:                 "not deleting and resource group missing and create fails keeps pending",
			deleting:             false,
			initialReference:     coreapi.AzureReference{},
			getResponse:          armresources.ResourceGroupsClientGetResponse{},
			getErr:               resourceGroupNotFoundError(),
			expectCreateOrUpdate: true,
			createErr:            errors.New("boom"),
			expectErr:            true,
			expectErrContains:    "failed to create managed resource group",
			expectAzure:          nil,
			expectPending:        mrgID,
		},
		{
			// Create returned an in-progress state (Creating): do NOT confirm; schedule a
			// requeue after the provisioning interval and keep the pending marker so a later
			// pass re-checks. No error is returned.
			name:                 "not deleting and resource group missing and create in progress schedules requeue and keeps pending",
			deleting:             false,
			initialReference:     coreapi.AzureReference{},
			getResponse:          armresources.ResourceGroupsClientGetResponse{},
			getErr:               resourceGroupNotFoundError(),
			expectCreateOrUpdate: true,
			createResponse:       resourceGroupCreatedResponseWithState(ownerClusterID, "Creating"),
			expectAzure:          nil,
			expectPending:        mrgID,
			expectRequeue:        true,
		},
		{
			// Create returned a terminal-bad state (Failed): return an error so the sync
			// retries; the pending marker stays in place and no actual is set.
			name:                 "not deleting and resource group missing and create failed state errors",
			deleting:             false,
			initialReference:     coreapi.AzureReference{},
			getResponse:          armresources.ResourceGroupsClientGetResponse{},
			getErr:               resourceGroupNotFoundError(),
			expectCreateOrUpdate: true,
			createResponse:       resourceGroupCreatedResponseWithState(ownerClusterID, "Failed"),
			expectErr:            true,
			expectErrContains:    "provisioning state",
			expectAzure:          nil,
			expectPending:        mrgID,
		},
		{
			// Defensive: if the just-created resource group reports a foreign ManagedBy
			// (e.g. it was created externally in the race window), the ownership guard
			// errors and records nothing; the pending marker stays in place.
			name:                 "not deleting and resource group created but owned by another cluster errors",
			deleting:             false,
			initialReference:     coreapi.AzureReference{},
			getResponse:          armresources.ResourceGroupsClientGetResponse{},
			getErr:               resourceGroupNotFoundError(),
			expectCreateOrUpdate: true,
			createResponse:       resourceGroupCreatedResponse(differentOwnerID),
			expectErr:            true,
			expectErrContains:    "not owned by this cluster",
			expectAzure:          nil,
			expectPending:        mrgID,
		},
		{
			name:             "not deleting and resource group present and owned sets actual and clears pending",
			deleting:         false,
			initialReference: coreapi.AzureReference{},
			getResponse:      resourceGroupPresentResponse(ownerClusterID),
			getErr:           nil,
			expectAzure:      mrgID,
			expectPending:    nil,
		},
		{
			// Exists and owned by this cluster but in an in-progress state (Creating), e.g.
			// another actor is mid-create: the provisioning-state gate does NOT confirm;
			// it schedules a requeue and keeps the pending marker in place, with no error.
			name:             "not deleting and resource group present but in progress schedules requeue and keeps pending",
			deleting:         false,
			initialReference: coreapi.AzureReference{},
			getResponse:      resourceGroupPresentResponseWithState(ownerClusterID, "Creating"),
			getErr:           nil,
			expectAzure:      nil,
			expectPending:    mrgID,
			expectRequeue:    true,
		},
		{
			// Exists but in a terminal-bad state (Failed): the provisioning-state gate returns
			// an error so the sync retries; the pending marker stays in place and no actual
			// is set.
			name:              "not deleting and resource group present but failed state errors",
			deleting:          false,
			initialReference:  coreapi.AzureReference{},
			getResponse:       resourceGroupPresentResponseWithState(ownerClusterID, "Failed"),
			getErr:            nil,
			expectErr:         true,
			expectErrContains: "provisioning state",
			expectAzure:       nil,
			expectPending:     mrgID,
		},
		{
			// An existing resource group with no ManagedBy is NOT adopted: both this
			// controller and Cluster Service stamp ManagedBy, so an unclaimed group was never
			// created for this cluster. We fail closed rather than confirm a group we do not
			// own; the pending marker recorded before the Get remains.
			name:              "not deleting and resource group present and unclaimed errors and does not set actual",
			deleting:          false,
			initialReference:  coreapi.AzureReference{},
			getResponse:       resourceGroupPresentResponseUnclaimed(),
			getErr:            nil,
			expectErr:         true,
			expectErrContains: "not owned by this cluster",
			expectAzure:       nil,
			expectPending:     mrgID,
		},
		{
			// Owned-by-another: returns an error and does NOT set actual; the pending
			// marker recorded before the Get remains.
			name:              "not deleting and resource group owned by another cluster errors and does not set actual",
			deleting:          false,
			initialReference:  coreapi.AzureReference{},
			getResponse:       resourceGroupPresentResponse(differentOwnerID),
			getErr:            nil,
			expectErr:         true,
			expectErrContains: "not owned by this cluster",
			expectAzure:       nil,
			expectPending:     mrgID,
		},
		{
			// Owned-by-this-cluster despite provider-namespace casing differences:
			// Azure returns ManagedBy with "Microsoft.RedHatOpenshift" while this
			// cluster's ID uses "Microsoft.RedHatOpenShift". ARM IDs are
			// case-insensitive, so this is NOT owned by another cluster: actual is
			// set and pending cleared, with no error. Regression guard against the
			// observe-controller hot loop.
			name:             "not deleting and resource group owned by this cluster with different provider casing sets actual and clears pending",
			deleting:         false,
			initialReference: coreapi.AzureReference{},
			getResponse:      resourceGroupPresentResponse(sameOwnerDifferentCasingID),
			getErr:           nil,
			expectAzure:      mrgID,
			expectPending:    nil,
		},
		{
			name:             "deleting and resource group gone clears both",
			deleting:         true,
			initialReference: coreapi.AzureReference{AzureResource: mrgID},
			getResponse:      armresources.ResourceGroupsClientGetResponse{},
			getErr:           resourceGroupNotFoundError(),
			expectAzure:      nil,
			expectPending:    nil,
		},
		{
			// The resource group exists and is owned by THIS cluster: Cluster Service
			// owns its deletion, so the reference is left in place and the deletion gate
			// stays closed until the resource group is actually gone.
			name:             "deleting and resource group present and owned by this cluster leaves reference in place",
			deleting:         true,
			initialReference: coreapi.AzureReference{AzureResource: mrgID},
			getResponse:      resourceGroupPresentResponse(ownerClusterID),
			getErr:           nil,
			expectAzure:      mrgID,
			expectPending:    nil,
			expectRequeue:    true,
		},
		{
			// The resource group exists but is owned by ANOTHER cluster (a foreign /
			// pre-existing resource group Cluster Service will not delete on our behalf).
			// It is not ours to wait on, so both references are cleared to open the
			// deletion gate rather than blocking cluster deletion forever.
			name:             "deleting and resource group owned by another cluster clears both to unblock deletion",
			deleting:         true,
			initialReference: coreapi.AzureReference{AzureResource: mrgID},
			getResponse:      resourceGroupPresentResponse(differentOwnerID),
			getErr:           nil,
			expectAzure:      nil,
			expectPending:    nil,
		},
		{
			// The resource group exists but is unclaimed (empty ManagedBy). Since both this
			// controller and Cluster Service stamp ManagedBy, an unclaimed group is not ours;
			// we must not delete it, and it is not ours to wait on, so both references are
			// cleared to unblock cluster deletion (same handling as a foreign group).
			name:             "deleting and resource group unclaimed clears both to unblock deletion",
			deleting:         true,
			initialReference: coreapi.AzureReference{AzureResource: mrgID},
			getResponse:      resourceGroupPresentResponseUnclaimed(),
			getErr:           nil,
			expectAzure:      nil,
			expectPending:    nil,
		},
	}

	// Additional test cases for orphaned MRG deletion logic will be added in a separate test
	// since they require mocking BeginDelete calls which the table-driven test doesn't handle well

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

			cluster := newTestCluster(tc.deleting)
			serviceProviderCluster := newTestServiceProviderCluster(tc.initialReference)

			mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
			require.NoError(t, err)

			ctrl := gomock.NewController(t)
			mockRGClient := azureclient.NewMockResourceGroupsClient(ctrl)
			mockRGClient.EXPECT().
				Get(gomock.Any(), mrgID.Name, nil).
				Return(tc.getResponse, tc.getErr).
				Times(1)
			if tc.expectCreateOrUpdate {
				mockRGClient.EXPECT().
					CreateOrUpdate(gomock.Any(), mrgID.Name, gomock.Any(), nil).
					DoAndReturn(func(_ context.Context, _ string, parameters armresources.ResourceGroup, _ *armresources.ResourceGroupsClientCreateOrUpdateOptions) (armresources.ResourceGroupsClientCreateOrUpdateResponse, error) {
						assert.Equal(t, ownerClusterID, ptr.Deref(parameters.ManagedBy, ""), "CreateOrUpdate should claim ownership via ManagedBy = this cluster's ID")
						return tc.createResponse, tc.createErr
					}).
					Times(1)
			}
			fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
			fpaClientBuilder.EXPECT().
				ResourceGroupsClient(testTenantID, testSubscriptionID).
				Return(mockRGClient, nil).
				Times(1)

			enqueuer := &fakeAfterEnqueuer{}
			syncer := &managedResourceGroupSyncer{
				resourcesDBClient:            mockResourcesDB,
				clusterLister:                &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDB},
				serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDB},
				subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{newTestSubscription(ptr.To(testTenantID))}},
				azureFPAClientBuilder:        fpaClientBuilder,
				clock:                        clocktesting.NewFakePassiveClock(time.Now()),
				enqueueAfter:                 enqueuer,
			}

			key := controllerutils.HCPClusterKey{
				SubscriptionID:    testSubscriptionID,
				ResourceGroupName: testResourceGroupName,
				HCPClusterName:    testClusterName,
			}

			err = syncer.SyncOnce(ctx, key)
			if tc.expectErr {
				require.Error(t, err)
				if tc.expectErrContains != "" {
					assert.Contains(t, err.Error(), tc.expectErrContains)
				}
			} else {
				require.NoError(t, err)
			}

			updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, err)

			gotReference := updated.Status.AzureResources.ManagedResourceGroup
			assertResourceIDEqual(t, tc.expectAzure, gotReference.AzureResource, "AzureResource")
			assertResourceIDEqual(t, tc.expectPending, gotReference.PendingAzureResource, "PendingAzureResource")

			if tc.expectRequeue {
				require.Len(t, enqueuer.enqueuedKeys, 1, "expected exactly one requeue to be scheduled")
				assert.Equal(t, key, enqueuer.enqueuedKeys[0], "requeue should use the cluster key")
				interval := managedResourceGroupProvisioningRequeueInterval
				if tc.deleting {
					interval = managedResourceGroupDeletionRequeueInterval
				}
				assert.GreaterOrEqual(t, enqueuer.enqueuedDurations[0], interval)
				assert.LessOrEqual(t, enqueuer.enqueuedDurations[0], interval*3/2+time.Second)
				require.NotNil(t, updated.Spec.EarliestRecheckTimesByController[ManagedResourceGroupControllerName])
				// An early informer event in either phase must not make another Azure call.
				require.NoError(t, syncer.SyncOnce(ctx, key))
				require.Len(t, enqueuer.enqueuedKeys, 1, "early reconciliation must not schedule another poll")
				current, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.NoError(t, err)
				assert.Equal(t, updated.GetInstanceVersion(), current.GetInstanceVersion())
			} else {
				assert.Empty(t, enqueuer.enqueuedKeys, "no requeue should be scheduled")
			}
		})
	}
}

// TestManagedResourceGroupSyncerNeedsWork verifies the needsWork short-circuit:
// a not-deleting cluster has work only until the managed resource group is reflected
// as AzureResource; a deleting cluster has work only while a reference is still set.
func TestManagedResourceGroupSyncerNeedsWork(t *testing.T) {
	t.Parallel()

	mrgID := testManagedResourceGroupID(t)

	testCases := []struct {
		name          string
		deleting      bool
		reference     coreapi.AzureReference
		recheckOffset time.Duration
		expect        bool
	}{
		{
			name:      "not deleting and already reflected has no work",
			deleting:  false,
			reference: coreapi.AzureReference{AzureResource: mrgID},
			expect:    false,
		},
		{
			name:      "not deleting and only pending needs work",
			deleting:  false,
			reference: coreapi.AzureReference{PendingAzureResource: mrgID},
			expect:    true,
		},
		{
			name:      "not deleting and empty reference needs work",
			deleting:  false,
			reference: coreapi.AzureReference{},
			expect:    true,
		},
		{
			name:      "deleting and confirmed reference needs work",
			deleting:  true,
			reference: coreapi.AzureReference{AzureResource: mrgID},
			expect:    true,
		},
		{
			name:      "deleting and only pending needs work",
			deleting:  true,
			reference: coreapi.AzureReference{PendingAzureResource: mrgID},
			expect:    true,
		},
		{
			name:      "deleting and empty reference has no work",
			deleting:  true,
			reference: coreapi.AzureReference{},
			expect:    false,
		},
		{
			name:          "provisioning waits for its deadline",
			reference:     coreapi.AzureReference{PendingAzureResource: mrgID},
			recheckOffset: time.Second,
			expect:        false,
		},
		{
			name:          "deleting waits for its deadline",
			deleting:      true,
			reference:     coreapi.AzureReference{AzureResource: mrgID},
			recheckOffset: time.Second,
			expect:        false,
		},
		{
			name:          "deleting ignores a pending reference's provisioning deadline",
			deleting:      true,
			reference:     coreapi.AzureReference{PendingAzureResource: mrgID},
			recheckOffset: time.Second,
			expect:        true,
		},
		{
			name:          "deleting can poll after the deadline",
			deleting:      true,
			reference:     coreapi.AzureReference{AzureResource: mrgID},
			recheckOffset: -time.Second,
			expect:        true,
		},
	}

	now := time.Now()
	syncer := &managedResourceGroupSyncer{clock: clocktesting.NewFakePassiveClock(now)}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cluster := newTestCluster(tc.deleting)
			serviceProviderCluster := newTestServiceProviderCluster(tc.reference)
			if tc.recheckOffset != 0 {
				deadline := metav1.NewTime(now.Add(tc.recheckOffset))
				serviceProviderCluster.Spec.EarliestRecheckTimesByController = map[string]*metav1.Time{ManagedResourceGroupControllerName: &deadline}
			}
			assert.Equal(t, tc.expect, syncer.needsWork(cluster, serviceProviderCluster))
		})
	}
}

// TestManagedResourceGroupSyncerSyncOnceEmptyManagedResourceGroupName verifies that
// a cluster without a managed resource group name is a hard error (a cluster should
// always have one) and that Azure is never queried.
func TestManagedResourceGroupSyncerSyncOnceEmptyManagedResourceGroupName(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	cluster := newTestCluster(false)
	cluster.CustomerProperties.Platform.ManagedResourceGroup = ""
	serviceProviderCluster := newTestServiceProviderCluster(coreapi.AzureReference{})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		ResourceGroupsClient(gomock.Any(), gomock.Any()).
		Times(0)

	syncer := &managedResourceGroupSyncer{
		resourcesDBClient:            mockResourcesDB,
		clusterLister:                &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDB},
		serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDB},
		subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{newTestSubscription(ptr.To(testTenantID))}},
		azureFPAClientBuilder:        fpaClientBuilder,
		clock:                        utilsclock.RealClock{},
		enqueueAfter:                 &fakeAfterEnqueuer{},
	}

	key := controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroupName,
		HCPClusterName:    testClusterName,
	}

	err = syncer.SyncOnce(ctx, key)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "managed resource group name is empty")
}

// TestManagedResourceGroupSyncerSyncOnceSkipsAzureWhenAlreadyReflected verifies
// the needsWork short-circuit end to end: when the cluster is not being deleted and
// the managed resource group is already reflected as AzureResource, the controller
// neither builds the FPA client nor queries Azure, and makes no write.
func TestManagedResourceGroupSyncerSyncOnceSkipsAzureWhenAlreadyReflected(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	mrgID := testManagedResourceGroupID(t)

	cluster := newTestCluster(false)
	serviceProviderCluster := newTestServiceProviderCluster(coreapi.AzureReference{AzureResource: mrgID})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		ResourceGroupsClient(gomock.Any(), gomock.Any()).
		Times(0)

	syncer := &managedResourceGroupSyncer{
		resourcesDBClient:            mockResourcesDB,
		clusterLister:                &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDB},
		serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDB},
		subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{newTestSubscription(ptr.To(testTenantID))}},
		azureFPAClientBuilder:        fpaClientBuilder,
		clock:                        utilsclock.RealClock{},
		enqueueAfter:                 &fakeAfterEnqueuer{},
	}

	key := controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroupName,
		HCPClusterName:    testClusterName,
	}

	require.NoError(t, syncer.SyncOnce(ctx, key))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	gotReference := updated.Status.AzureResources.ManagedResourceGroup
	assertResourceIDEqual(t, mrgID, gotReference.AzureResource, "AzureResource")
	assertResourceIDEqual(t, nil, gotReference.PendingAzureResource, "PendingAzureResource")
}

// TestManagedResourceGroupSyncerSyncOnceDeletingKeepsGateClosedOnGetError verifies
// that during deletion, when a reference already holds the gate closed and the
// Azure Get fails with a non-404 error, the controller returns the error and leaves
// the reference unchanged (the gate stays closed).
func TestManagedResourceGroupSyncerSyncOnceDeletingKeepsGateClosedOnGetError(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	mrgID := testManagedResourceGroupID(t)

	cluster := newTestCluster(true) // deleting
	serviceProviderCluster := newTestServiceProviderCluster(coreapi.AzureReference{AzureResource: mrgID})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRGClient := azureclient.NewMockResourceGroupsClient(ctrl)
	mockRGClient.EXPECT().
		Get(gomock.Any(), mrgID.Name, nil).
		Return(armresources.ResourceGroupsClientGetResponse{}, errors.New("transient azure error")).
		Times(1)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		ResourceGroupsClient(testTenantID, testSubscriptionID).
		Return(mockRGClient, nil).
		Times(1)

	syncer := &managedResourceGroupSyncer{
		resourcesDBClient:            mockResourcesDB,
		clusterLister:                &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDB},
		serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDB},
		subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{newTestSubscription(ptr.To(testTenantID))}},
		azureFPAClientBuilder:        fpaClientBuilder,
		clock:                        utilsclock.RealClock{},
		enqueueAfter:                 &fakeAfterEnqueuer{},
	}

	key := controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroupName,
		HCPClusterName:    testClusterName,
	}

	require.Error(t, syncer.SyncOnce(ctx, key))

	// The reference must be unchanged so the deletion gate stays closed.
	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	gotReference := updated.Status.AzureResources.ManagedResourceGroup
	assertResourceIDEqual(t, mrgID, gotReference.AzureResource, "AzureResource")
	assertResourceIDEqual(t, nil, gotReference.PendingAzureResource, "PendingAzureResource")
}

// TestValidateManagedResourceGroup exercises the pure ownership + provisioning-state
// classification helper directly, covering its three outcomes — proceed (Succeeded),
// requeue (in-progress), and error (owned-by-another / failed / terminal / absent) — with no
// Cosmos or Azure interaction. It also documents that validate is side-effect free: it neither
// persists nor requeues (it only returns a (requeue, err) decision).
func TestValidateManagedResourceGroup(t *testing.T) {
	t.Parallel()

	cluster := newTestCluster(false)
	mrgID := testManagedResourceGroupID(t)
	ownerClusterID := cluster.ID.String()
	differentOwnerID := "/subscriptions/" + testSubscriptionID +
		"/resourceGroups/" + testResourceGroupName +
		"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/other-cluster"

	rg := func(managedBy, provisioningState *string) armresources.ResourceGroup {
		return armresources.ResourceGroup{
			Name:       ptr.To(testManagedRGName),
			ManagedBy:  managedBy,
			Properties: &armresources.ResourceGroupProperties{ProvisioningState: provisioningState},
		}
	}

	testCases := []struct {
		name          string
		resourceGroup armresources.ResourceGroup
		expectRequeue bool
		expectErr     bool
		errContains   string
	}{
		{name: "succeeded and owned by this cluster proceeds", resourceGroup: rg(ptr.To(ownerClusterID), ptr.To("Succeeded"))},
		{name: "succeeded but unclaimed errors", resourceGroup: rg(nil, ptr.To("Succeeded")), expectErr: true, errContains: "not owned by this cluster"},
		{name: "succeeded but owned by another cluster errors", resourceGroup: rg(ptr.To(differentOwnerID), ptr.To("Succeeded")), expectErr: true, errContains: "not owned by this cluster"},
		{name: "accepted requeues", resourceGroup: rg(ptr.To(ownerClusterID), ptr.To("Accepted")), expectRequeue: true},
		{name: "creating requeues", resourceGroup: rg(ptr.To(ownerClusterID), ptr.To("Creating")), expectRequeue: true},
		{name: "updating requeues", resourceGroup: rg(ptr.To(ownerClusterID), ptr.To("Updating")), expectRequeue: true},
		{name: "deleting requeues", resourceGroup: rg(ptr.To(ownerClusterID), ptr.To("Deleting")), expectRequeue: true},
		{name: "failed errors", resourceGroup: rg(ptr.To(ownerClusterID), ptr.To("Failed")), expectErr: true, errContains: "provisioning state"},
		{name: "canceled errors", resourceGroup: rg(ptr.To(ownerClusterID), ptr.To("Canceled")), expectErr: true, errContains: "provisioning state"},
		{name: "unrecognized state errors", resourceGroup: rg(ptr.To(ownerClusterID), ptr.To("Weird")), expectErr: true, errContains: "provisioning state"},
		{name: "missing provisioning state errors", resourceGroup: armresources.ResourceGroup{Name: ptr.To(testManagedRGName), ManagedBy: ptr.To(ownerClusterID)}, expectErr: true, errContains: "no provisioning state"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requeue, err := validateManagedResourceGroup(cluster, mrgID, tc.resourceGroup)
			if tc.expectErr {
				require.Error(t, err)
				if tc.errContains != "" {
					assert.Contains(t, err.Error(), tc.errContains)
				}
				assert.False(t, requeue, "requeue must be false when an error is returned")
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expectRequeue, requeue, "requeue outcome")
			}
		})
	}
}

// assertResourceIDEqual compares two optional resource IDs by their canonical string form.
func assertResourceIDEqual(t *testing.T, expected, actual *azcorearm.ResourceID, field string) {
	t.Helper()
	if expected == nil {
		assert.Nil(t, actual, "%s should be nil", field)
		return
	}
	require.NotNil(t, actual, "%s should not be nil", field)
	assert.Equal(t, expected.String(), actual.String(), "%s resource ID mismatch", field)
}

// TestManagedResourceGroupSyncerOrphanedMRGDeletion tests the orphaned MRG deletion
// logic: when Cluster Service has finished but the MRG still exists, the controller should delete it.
func TestManagedResourceGroupSyncerOrphanedMRGDeletion(t *testing.T) {
	t.Parallel()

	mrgID := testManagedResourceGroupID(t)
	ownerClusterID := newTestCluster(false).ID.String()
	csClusterID := ptr.To(metadataapi.Must(metadataapi.NewInternalID("/api/aro_hcp/v1alpha1/clusters/test-cs-cluster-id")))

	testCases := []struct {
		name                            string
		clusterServiceDeletionTimestamp *metav1.Time
		clusterServiceID                *metadataapi.InternalID
		getResponse                     armresources.ResourceGroupsClientGetResponse
		expectBeginDelete               bool
		expectRequeue                   bool
		beginDeleteErr                  error
		expectErr                       bool
		expectErrContains               string
	}{
		{
			name:                            "CS finished and MRG in Succeeded state deletes it",
			clusterServiceDeletionTimestamp: &metav1.Time{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
			clusterServiceID:                nil,
			getResponse:                     resourceGroupPresentResponseWithState(ownerClusterID, "Succeeded"),
			expectBeginDelete:               true,
			expectRequeue:                   true,
		},
		{
			name:                            "CS finished and MRG already Deleting does not call BeginDelete",
			clusterServiceDeletionTimestamp: &metav1.Time{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
			clusterServiceID:                nil,
			getResponse:                     resourceGroupPresentResponseWithState(ownerClusterID, "Deleting"),
			expectBeginDelete:               false,
			expectRequeue:                   true,
		},
		{
			name:                            "CS not finished yet (ClusterServiceID set) does not delete",
			clusterServiceDeletionTimestamp: &metav1.Time{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
			clusterServiceID:                csClusterID,
			getResponse:                     resourceGroupPresentResponseWithState(ownerClusterID, "Succeeded"),
			expectBeginDelete:               false,
			expectRequeue:                   true,
		},
		{
			name:                            "ClusterServiceDeletionTimestamp not set does not delete",
			clusterServiceDeletionTimestamp: nil,
			clusterServiceID:                nil,
			getResponse:                     resourceGroupPresentResponseWithState(ownerClusterID, "Succeeded"),
			expectBeginDelete:               false,
			expectRequeue:                   true,
		},
		{
			name:                            "CS finished but BeginDelete fails returns error",
			clusterServiceDeletionTimestamp: &metav1.Time{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
			clusterServiceID:                nil,
			getResponse:                     resourceGroupPresentResponseWithState(ownerClusterID, "Succeeded"),
			expectBeginDelete:               true,
			beginDeleteErr:                  errors.New("azure error"),
			expectErr:                       true,
			expectErrContains:               "failed to delete managed resource group",
		},
		{
			name:                            "CS finished but Properties is nil does not call BeginDelete",
			clusterServiceDeletionTimestamp: &metav1.Time{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
			clusterServiceID:                nil,
			getResponse: armresources.ResourceGroupsClientGetResponse{
				ResourceGroup: armresources.ResourceGroup{
					Name:       ptr.To(testManagedRGName),
					ManagedBy:  ptr.To(ownerClusterID),
					Properties: nil, // nil Properties
				},
			},
			expectBeginDelete: false,
			expectErr:         true,
			expectErrContains: "has no provisioning state",
		},
		{
			name:                            "CS finished but ProvisioningState is nil does not call BeginDelete",
			clusterServiceDeletionTimestamp: &metav1.Time{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
			clusterServiceID:                nil,
			getResponse: armresources.ResourceGroupsClientGetResponse{
				ResourceGroup: armresources.ResourceGroup{
					Name:      ptr.To(testManagedRGName),
					ManagedBy: ptr.To(ownerClusterID),
					Properties: &armresources.ResourceGroupProperties{
						ProvisioningState: nil, // nil ProvisioningState
					},
				},
			},
			expectBeginDelete: false,
			expectErr:         true,
			expectErrContains: "has no provisioning state",
		},
		{
			name:                            "CS not finished and Properties is nil does not call BeginDelete",
			clusterServiceDeletionTimestamp: &metav1.Time{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
			clusterServiceID:                csClusterID,
			getResponse: armresources.ResourceGroupsClientGetResponse{
				ResourceGroup: armresources.ResourceGroup{
					Name:       ptr.To(testManagedRGName),
					ManagedBy:  ptr.To(ownerClusterID),
					Properties: nil,
				},
			},
			expectBeginDelete: false,
			expectErr:         true,
			expectErrContains: "has no provisioning state",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

			cluster := newTestCluster(true) // creates cluster with deletion timestamp set
			cluster.ServiceProviderProperties.ClusterServiceDeletionTimestamp = tc.clusterServiceDeletionTimestamp
			cluster.ServiceProviderProperties.ClusterServiceID = tc.clusterServiceID
			serviceProviderCluster := newTestServiceProviderCluster(coreapi.AzureReference{AzureResource: mrgID})

			mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
			require.NoError(t, err)

			ctrl := gomock.NewController(t)
			mockRGClient := azureclient.NewMockResourceGroupsClient(ctrl)
			mockRGClient.EXPECT().
				Get(gomock.Any(), mrgID.Name, nil).
				Return(tc.getResponse, nil).
				Times(1)

			if tc.expectBeginDelete {
				mockRGClient.EXPECT().
					BeginDelete(gomock.Any(), mrgID.Name, nil).
					Return(nil, tc.beginDeleteErr).
					Times(1)
			}

			fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
			fpaClientBuilder.EXPECT().
				ResourceGroupsClient(testTenantID, testSubscriptionID).
				Return(mockRGClient, nil).
				Times(1)

			enqueuer := &fakeAfterEnqueuer{}
			syncer := &managedResourceGroupSyncer{
				resourcesDBClient:            mockResourcesDB,
				clusterLister:                &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDB},
				serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDB},
				subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{newTestSubscription(ptr.To(testTenantID))}},
				azureFPAClientBuilder:        fpaClientBuilder,
				clock:                        clocktesting.NewFakePassiveClock(time.Now()),
				enqueueAfter:                 enqueuer,
			}

			key := controllerutils.HCPClusterKey{
				SubscriptionID:    testSubscriptionID,
				ResourceGroupName: testResourceGroupName,
				HCPClusterName:    testClusterName,
			}

			err = syncer.SyncOnce(ctx, key)
			if tc.expectErr {
				require.Error(t, err)
				if tc.expectErrContains != "" {
					assert.Contains(t, err.Error(), tc.expectErrContains)
				}
			} else {
				require.NoError(t, err)
			}

			// References should stay in place until MRG is gone (404)
			updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, err)
			gotReference := updated.Status.AzureResources.ManagedResourceGroup
			assertResourceIDEqual(t, mrgID, gotReference.AzureResource, "AzureResource")
			assertResourceIDEqual(t, nil, gotReference.PendingAzureResource, "PendingAzureResource")
			if tc.expectRequeue {
				require.Len(t, enqueuer.enqueuedDurations, 1)
				assert.GreaterOrEqual(t, enqueuer.enqueuedDurations[0], managedResourceGroupDeletionRequeueInterval)
				assert.LessOrEqual(t, enqueuer.enqueuedDurations[0], managedResourceGroupDeletionRequeueInterval*3/2+time.Second)
				assert.Contains(t, updated.Spec.EarliestRecheckTimesByController, ManagedResourceGroupControllerName)
			} else {
				assert.Empty(t, enqueuer.enqueuedDurations)
				assert.NotContains(t, updated.Spec.EarliestRecheckTimesByController, ManagedResourceGroupControllerName)
			}
		})
	}
}

func TestManagedResourceGroupDeletionRecheckPersistsAndExpires(t *testing.T) {
	t.Parallel()
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	cluster := newTestCluster(true)
	mrgID := testManagedResourceGroupID(t)
	serviceProviderCluster := newTestServiceProviderCluster(coreapi.AzureReference{AzureResource: mrgID})
	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)
	spcClient := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)

	ctrl := gomock.NewController(t)
	mockRGClient := azureclient.NewMockResourceGroupsClient(ctrl)
	gomock.InOrder(
		mockRGClient.EXPECT().Get(gomock.Any(), mrgID.Name, nil).DoAndReturn(func(context.Context, string, *armresources.ResourceGroupsClientGetOptions) (armresources.ResourceGroupsClientGetResponse, error) {
			// Simulate a write between the lister read and the deadline Replace.
			current, err := spcClient.Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, err)
			otherDeadline := metav1.NewTime(time.Now().Add(time.Hour))
			current.Spec.EarliestRecheckTimesByController = map[string]*metav1.Time{"other-controller": &otherDeadline}
			_, err = spcClient.Replace(ctx, current, nil)
			require.NoError(t, err)
			return resourceGroupPresentResponseWithState(cluster.ID.String(), "Succeeded"), nil
		}),
		mockRGClient.EXPECT().Get(gomock.Any(), mrgID.Name, nil).Return(resourceGroupPresentResponseWithState(cluster.ID.String(), "Succeeded"), nil),
		mockRGClient.EXPECT().Get(gomock.Any(), mrgID.Name, nil).Return(resourceGroupPresentResponseWithState(cluster.ID.String(), "Deleting"), nil),
		mockRGClient.EXPECT().Get(gomock.Any(), mrgID.Name, nil).Return(armresources.ResourceGroupsClientGetResponse{}, &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: "ResourceGroupNotFound"}),
	)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().ResourceGroupsClient(testTenantID, testSubscriptionID).Return(mockRGClient, nil).Times(4)
	enqueuer := &fakeAfterEnqueuer{}
	fakeClock := clocktesting.NewFakePassiveClock(time.Now())
	syncer := &managedResourceGroupSyncer{
		resourcesDBClient:            mockResourcesDB,
		clusterLister:                &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDB},
		serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDB},
		subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{newTestSubscription(ptr.To(testTenantID))}},
		azureFPAClientBuilder:        fpaClientBuilder,
		clock:                        fakeClock,
		enqueueAfter:                 enqueuer,
	}
	key := controllerutils.HCPClusterKey{SubscriptionID: testSubscriptionID, ResourceGroupName: testResourceGroupName, HCPClusterName: testClusterName}

	require.NoError(t, syncer.SyncOnce(ctx, key))
	initial, err := spcClient.Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	assert.NotContains(t, initial.Spec.EarliestRecheckTimesByController, ManagedResourceGroupControllerName)
	assert.Empty(t, enqueuer.enqueuedDurations, "a conflicted deadline write must not schedule a poll")

	// The concurrent update triggers a fresh reconciliation.
	require.NoError(t, syncer.SyncOnce(ctx, key))
	updated, err := spcClient.Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	assert.Equal(t, initial.GetInstanceVersion()+1, updated.GetInstanceVersion(), "polling writes the deadline once")
	firstDeadline := updated.Spec.EarliestRecheckTimesByController[ManagedResourceGroupControllerName]
	require.NotNil(t, firstDeadline)
	require.Len(t, enqueuer.enqueuedDurations, 1)
	assert.GreaterOrEqual(t, enqueuer.enqueuedDurations[0], managedResourceGroupDeletionRequeueInterval)
	assert.LessOrEqual(t, enqueuer.enqueuedDurations[0], managedResourceGroupDeletionRequeueInterval*3/2+time.Second)

	// An unrelated Cosmos update must not trigger another Azure GET or an SPC write.
	otherRecheck := metav1.NewTime(time.Now().Add(time.Hour))
	updated.Spec.EarliestRecheckTimesByController["other-controller"] = &otherRecheck
	updated, err = spcClient.Replace(ctx, updated, nil)
	require.NoError(t, err)
	require.NoError(t, syncer.SyncOnce(ctx, key))
	current, err := spcClient.Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	assert.Equal(t, updated.GetInstanceVersion(), current.GetInstanceVersion(), "early reconciliation must not write the SPC")
	require.Len(t, enqueuer.enqueuedDurations, 1, "early reconciliation must not schedule another poll")

	fakeClock.SetTime(firstDeadline.Time)
	require.NoError(t, syncer.SyncOnce(ctx, key))
	current, err = spcClient.Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	assert.Equal(t, updated.GetInstanceVersion()+1, current.GetInstanceVersion(), "polling renews the deadline once")
	secondDeadline := current.Spec.EarliestRecheckTimesByController[ManagedResourceGroupControllerName]
	require.NotNil(t, secondDeadline)
	assert.True(t, secondDeadline.After(firstDeadline.Time))
	require.Len(t, enqueuer.enqueuedDurations, 2)

	fakeClock.SetTime(secondDeadline.Time)
	require.NoError(t, syncer.SyncOnce(ctx, key))
	updated, err = spcClient.Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	assert.Nil(t, updated.Status.AzureResources.ManagedResourceGroup.AzureResource)
	assert.NotContains(t, updated.Spec.EarliestRecheckTimesByController, ManagedResourceGroupControllerName)
	assert.Contains(t, updated.Spec.EarliestRecheckTimesByController, "other-controller")
}

func TestManagedResourceGroupSyncerOrphanedMRGDeletion_BeginDelete404(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	mrgID := testManagedResourceGroupID(t)
	ownerClusterID := newTestCluster(false).ID.String()

	cluster := newTestCluster(true)
	cluster.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}
	cluster.ServiceProviderProperties.ClusterServiceID = nil
	serviceProviderCluster := newTestServiceProviderCluster(coreapi.AzureReference{AzureResource: mrgID})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRGClient := azureclient.NewMockResourceGroupsClient(ctrl)
	mockRGClient.EXPECT().
		Get(gomock.Any(), mrgID.Name, nil).
		Return(resourceGroupPresentResponseWithState(ownerClusterID, "Succeeded"), nil).
		Times(1)

	beginDeleteErr := &azcore.ResponseError{
		StatusCode: http.StatusNotFound,
		RawResponse: &http.Response{
			StatusCode: http.StatusNotFound,
		},
		ErrorCode: "ResourceGroupNotFound",
	}
	mockRGClient.EXPECT().
		BeginDelete(gomock.Any(), mrgID.Name, nil).
		Return(nil, beginDeleteErr).
		Times(1)

	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		ResourceGroupsClient(testTenantID, testSubscriptionID).
		Return(mockRGClient, nil).
		Times(1)

	syncer := &managedResourceGroupSyncer{
		resourcesDBClient:            mockResourcesDB,
		clusterLister:                &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDB},
		serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDB},
		subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{newTestSubscription(ptr.To(testTenantID))}},
		azureFPAClientBuilder:        fpaClientBuilder,
		clock:                        utilsclock.RealClock{},
		enqueueAfter:                 &fakeAfterEnqueuer{},
	}

	key := controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroupName,
		HCPClusterName:    testClusterName,
	}

	require.NoError(t, syncer.SyncOnce(ctx, key))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	gotReference := updated.Status.AzureResources.ManagedResourceGroup
	assertResourceIDEqual(t, nil, gotReference.AzureResource, "AzureResource")
	assertResourceIDEqual(t, nil, gotReference.PendingAzureResource, "PendingAzureResource")
}

// TestManagedResourceGroupSyncerDeletionPromotesPendingOwnedMRG covers the crash-before-confirm
// case: the managed resource group was created in Azure (owned by this cluster) but its
// confirmation was never persisted - only PendingAzureResource is set - and deletion then
// begins. The delete path's live Get re-validates ownership and must promote the reference to
// the confirmed AzureResource so ownership-gated consumers (the mock FPA role assignment
// controllers) recognize the group as ours and keep its Owner grant alive.
func TestManagedResourceGroupSyncerDeletionPromotesPendingOwnedMRG(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	mrgID := testManagedResourceGroupID(t)
	ownerClusterID := newTestCluster(false).ID.String()

	cluster := newTestCluster(true) // deletion timestamp set
	// ClusterServiceDeletionTimestamp left nil so the orphaned-MRG deletion block is skipped
	// and we isolate the promotion behavior.
	serviceProviderCluster := newTestServiceProviderCluster(coreapi.AzureReference{PendingAzureResource: mrgID})

	provisioningDeadline := metav1.NewTime(time.Now().Add(time.Hour))
	serviceProviderCluster.Spec.EarliestRecheckTimesByController = map[string]*metav1.Time{ManagedResourceGroupControllerName: &provisioningDeadline}

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRGClient := azureclient.NewMockResourceGroupsClient(ctrl)
	mockRGClient.EXPECT().
		Get(gomock.Any(), mrgID.Name, nil).
		Return(resourceGroupPresentResponseWithState(ownerClusterID, "Succeeded"), nil).
		Times(2)

	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		ResourceGroupsClient(testTenantID, testSubscriptionID).
		Return(mockRGClient, nil).
		Times(2)

	enqueuer := &fakeAfterEnqueuer{}
	syncer := &managedResourceGroupSyncer{
		resourcesDBClient:            mockResourcesDB,
		clusterLister:                &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDB},
		serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDB},
		subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{newTestSubscription(ptr.To(testTenantID))}},
		azureFPAClientBuilder:        fpaClientBuilder,
		clock:                        utilsclock.RealClock{},
		enqueueAfter:                 enqueuer,
	}

	key := controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroupName,
		HCPClusterName:    testClusterName,
	}

	require.NoError(t, syncer.SyncOnce(ctx, key))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	gotReference := updated.Status.AzureResources.ManagedResourceGroup
	assertResourceIDEqual(t, mrgID, gotReference.AzureResource, "AzureResource should be promoted from pending during deletion")
	assertResourceIDEqual(t, nil, gotReference.PendingAzureResource, "PendingAzureResource should be cleared after promotion")
	assert.NotContains(t, updated.Spec.EarliestRecheckTimesByController, ManagedResourceGroupControllerName)
	assert.Empty(t, enqueuer.enqueuedDurations, "promotion should finish this sync without starting a cooldown")

	require.NoError(t, syncer.SyncOnce(ctx, key))
	require.Len(t, enqueuer.enqueuedDurations, 1, "the next sync should schedule deletion polling")
	updated, err = mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	assert.Contains(t, updated.Spec.EarliestRecheckTimesByController, ManagedResourceGroupControllerName)
}

func TestManagedResourceGroupDeletionPromotionConflictDoesNotStartCooldown(t *testing.T) {
	t.Parallel()
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	cluster := newTestCluster(true)
	mrgID := testManagedResourceGroupID(t)
	serviceProviderCluster := newTestServiceProviderCluster(coreapi.AzureReference{PendingAzureResource: mrgID})
	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)
	spcClient := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)

	ctrl := gomock.NewController(t)
	mockRGClient := azureclient.NewMockResourceGroupsClient(ctrl)
	mockRGClient.EXPECT().Get(gomock.Any(), mrgID.Name, nil).DoAndReturn(func(context.Context, string, *armresources.ResourceGroupsClientGetOptions) (armresources.ResourceGroupsClientGetResponse, error) {
		current, err := spcClient.Get(ctx, coreapi.ServiceProviderClusterResourceName)
		require.NoError(t, err)
		otherRecheck := metav1.NewTime(time.Now().Add(time.Hour))
		current.Spec.EarliestRecheckTimesByController = map[string]*metav1.Time{"other-controller": &otherRecheck}
		_, err = spcClient.Replace(ctx, current, nil)
		require.NoError(t, err)
		return resourceGroupPresentResponseWithState(cluster.ID.String(), "Succeeded"), nil
	})
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().ResourceGroupsClient(testTenantID, testSubscriptionID).Return(mockRGClient, nil)
	enqueuer := &fakeAfterEnqueuer{}
	syncer := &managedResourceGroupSyncer{
		resourcesDBClient:            mockResourcesDB,
		clusterLister:                &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDB},
		serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDB},
		subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{newTestSubscription(ptr.To(testTenantID))}},
		azureFPAClientBuilder:        fpaClientBuilder,
		clock:                        utilsclock.RealClock{},
		enqueueAfter:                 enqueuer,
	}
	key := controllerutils.HCPClusterKey{SubscriptionID: testSubscriptionID, ResourceGroupName: testResourceGroupName, HCPClusterName: testClusterName}

	require.NoError(t, syncer.SyncOnce(ctx, key))
	updated, err := spcClient.Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	assert.Nil(t, updated.Status.AzureResources.ManagedResourceGroup.AzureResource)
	assert.NotNil(t, updated.Status.AzureResources.ManagedResourceGroup.PendingAzureResource)
	assert.NotContains(t, updated.Spec.EarliestRecheckTimesByController, ManagedResourceGroupControllerName)
	assert.Empty(t, enqueuer.enqueuedDurations)
}

// TestManagedResourceGroupSyncerDeletionDoesNotPromoteForeignPendingMRG is the regression
// guard: a pending-only reference that turns out to point at a resource group owned by another
// cluster must NOT be promoted. It is cleared instead (opening the deletion gate), so the mock
// FPA never treats a foreign group as ours and never publishes an Owner grant that would be
// orphaned on it.
func TestManagedResourceGroupSyncerDeletionDoesNotPromoteForeignPendingMRG(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	mrgID := testManagedResourceGroupID(t)
	differentOwnerID := "/subscriptions/" + testSubscriptionID +
		"/resourceGroups/" + testResourceGroupName +
		"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/other-cluster"

	cluster := newTestCluster(true) // deletion timestamp set
	serviceProviderCluster := newTestServiceProviderCluster(coreapi.AzureReference{PendingAzureResource: mrgID})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRGClient := azureclient.NewMockResourceGroupsClient(ctrl)
	mockRGClient.EXPECT().
		Get(gomock.Any(), mrgID.Name, nil).
		Return(resourceGroupPresentResponse(differentOwnerID), nil).
		Times(1)

	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		ResourceGroupsClient(testTenantID, testSubscriptionID).
		Return(mockRGClient, nil).
		Times(1)

	syncer := &managedResourceGroupSyncer{
		resourcesDBClient:            mockResourcesDB,
		clusterLister:                &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDB},
		serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDB},
		subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{newTestSubscription(ptr.To(testTenantID))}},
		azureFPAClientBuilder:        fpaClientBuilder,
		clock:                        utilsclock.RealClock{},
		enqueueAfter:                 &fakeAfterEnqueuer{},
	}

	key := controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroupName,
		HCPClusterName:    testClusterName,
	}

	require.NoError(t, syncer.SyncOnce(ctx, key))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	gotReference := updated.Status.AzureResources.ManagedResourceGroup
	assertResourceIDEqual(t, nil, gotReference.AzureResource, "AzureResource should not be set for a foreign group")
	assertResourceIDEqual(t, nil, gotReference.PendingAzureResource, "PendingAzureResource should be cleared for a foreign group")
}

// TestManagedResourceGroupSyncerDeletionDoesNotPromoteUnclaimedPendingMRG is the regression
// guard for promoting only on positive ownership: a pending-only reference pointing at an
// existing but unclaimed resource group (empty ManagedBy) must NOT be promoted to confirmed.
// "Unclaimed" is not "ours" - promoting it would let the mock FPA grant Owner on a group whose
// ownership was never established. Because we require positive ownership to delete, an unclaimed
// group is treated like a foreign one: both references are cleared (opening the deletion gate)
// rather than kept, since the RP must not delete a resource group it does not own.
func TestManagedResourceGroupSyncerDeletionDoesNotPromoteUnclaimedPendingMRG(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	mrgID := testManagedResourceGroupID(t)

	cluster := newTestCluster(true) // deletion timestamp set
	serviceProviderCluster := newTestServiceProviderCluster(coreapi.AzureReference{PendingAzureResource: mrgID})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRGClient := azureclient.NewMockResourceGroupsClient(ctrl)
	mockRGClient.EXPECT().
		Get(gomock.Any(), mrgID.Name, nil).
		Return(resourceGroupPresentResponseUnclaimed(), nil).
		Times(1)

	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		ResourceGroupsClient(testTenantID, testSubscriptionID).
		Return(mockRGClient, nil).
		Times(1)

	syncer := &managedResourceGroupSyncer{
		resourcesDBClient:            mockResourcesDB,
		clusterLister:                &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDB},
		serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDB},
		subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{newTestSubscription(ptr.To(testTenantID))}},
		azureFPAClientBuilder:        fpaClientBuilder,
		clock:                        utilsclock.RealClock{},
		enqueueAfter:                 &fakeAfterEnqueuer{},
	}

	key := controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroupName,
		HCPClusterName:    testClusterName,
	}

	require.NoError(t, syncer.SyncOnce(ctx, key))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	gotReference := updated.Status.AzureResources.ManagedResourceGroup
	assertResourceIDEqual(t, nil, gotReference.AzureResource, "an unclaimed group must not be promoted to confirmed")
	assertResourceIDEqual(t, nil, gotReference.PendingAzureResource, "the pending reference to an unclaimed group should be cleared")
}
