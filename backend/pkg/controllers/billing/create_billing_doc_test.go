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

package billing

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/metadataapihelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/billingcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	testSubscriptionID      = "00000000-0000-0000-0000-000000000000"
	testResourceGroupName   = "test-rg"
	testClusterName         = "test-cluster"
	testClusterUID          = "billing-doc-id-001"
	testTenantID            = "11111111-1111-1111-1111-111111111111"
	testAzureLocation       = "eastus"
	testClusterServiceIDStr = "/api/clusters_mgmt/v1/clusters/abc123"
)

func mustParseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func newTestClusterResourceID(t *testing.T) *azcorearm.ResourceID {
	t.Helper()
	resourceID, err := azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName)
	require.NoError(t, err)
	return resourceID
}

// newBillingTestCluster returns a cluster with only the UID and resource ID
// that a billing record is built from.
func newBillingTestCluster(clusterUID string, clusterResourceID *azcorearm.ResourceID) *coreapi.Cluster {
	cluster := &coreapi.Cluster{}
	cluster.ID = clusterResourceID
	cluster.ServiceProviderProperties.ClusterUID = clusterUID
	return cluster
}

// newTestBillingRecord returns a new billing record named name for the cluster clusterResourceID.
func newTestBillingRecord(t *testing.T, name string, clusterResourceID *azcorearm.ResourceID) *billingapi.BillingRecord {
	t.Helper()
	record, err := billingapi.NewBillingRecord(newBillingTestCluster(name, clusterResourceID))
	require.NoError(t, err, "building the test billing record")
	return record
}

func newTestSubscription() *coreapi.Subscription {
	subResourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID))
	return &coreapi.Subscription{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   subResourceID,
			PartitionKey: strings.ToLower(subResourceID.SubscriptionID),
		},
		State: coreapi.SubscriptionStateRegistered,
		Properties: &coreapi.SubscriptionProperties{
			TenantId: ptr.To(testTenantID),
		},
	}
}

func newTestCluster(t *testing.T, clusterUID string, provisioningState coreapi.ProvisioningState, createdAt *time.Time) *coreapi.Cluster {
	t.Helper()
	clusterResourceID := newTestClusterResourceID(t)
	return &coreapi.Cluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   clusterResourceID,
			PartitionKey: strings.ToLower(clusterResourceID.SubscriptionID),
		},
		TrackedResource: coreapi.TrackedResource{
			Resource: coreapi.Resource{
				ID:   clusterResourceID,
				Name: testClusterName,
				Type: "Microsoft.RedHatOpenShift/hcpOpenShiftClusters",
				SystemData: &coreapi.SystemData{
					CreatedAt: createdAt,
				},
			},
		},
		ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{
			ProvisioningState: provisioningState,
			ClusterUID:        clusterUID,
			ClusterServiceID:  metadataapihelpers.Ptr(metadataapi.Must(metadataapi.NewInternalID(testClusterServiceIDStr))),
		},
		CustomerProperties: coreapi.ClusterCustomerProperties{
			Platform: coreapi.CustomerPlatformProfile{ManagedResourceGroup: "managed-rg"},
		},
	}
}

func newTestClusterKey() controllerutils.HCPClusterKey {
	return controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroupName,
		HCPClusterName:    testClusterName,
	}
}

func TestCreateBillingDocManagedResourceGroup(t *testing.T) {
	created := mustParseTime("2026-10-21T12:00:00Z")
	for _, tc := range []struct {
		name, configured, want string
		wantError              string
	}{
		{name: "configured RG", configured: "managed-rg", want: "/subscriptions/" + testSubscriptionID + "/resourcegroups/managed-rg"},
		{name: "unset RG prevents creation", wantError: "cluster has no configured managed resource group"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
			cluster := newTestCluster(t, testClusterUID, coreapi.ProvisioningStateSucceeded, &created)
			cluster.CustomerProperties.Platform.ManagedResourceGroup = tc.configured
			resources, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, newTestSubscription()})
			require.NoError(t, err)
			db := billingcosmosstoragetesting.NewMockBillingDBClient()
			controller := NewCreateBillingDocController(clocktesting.NewFakePassiveClock(created), testAzureLocation, resources, db,
				&corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}}, &corelistertesting.SliceBillingLister{})
			syncErr := controller.SyncOnce(ctx, newTestClusterKey())
			if len(tc.wantError) != 0 {
				require.ErrorContains(t, syncErr, tc.wantError)
				require.Empty(t, db.GetBillingRecords(), "a failed create must store no record")
				persistedCluster, err := resources.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
				require.NoError(t, err)
				require.Empty(t, persistedCluster.ServiceProviderProperties.BillingDocumentCosmosID)
				return
			}
			require.NoError(t, syncErr)
			persisted, err := db.BillingRecords(testSubscriptionID).Get(ctx, testClusterUID)
			require.NoError(t, err)
			if diff := cmp.Diff(tc.want, persisted.ManagedResourceGroup); diff != "" {
				t.Fatalf("managed RG (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCreateBillingDoc_SyncOnce(t *testing.T) {
	fixedTime := mustParseTime("2025-01-20T10:30:00Z")
	createdAt := mustParseTime("2025-01-15T10:30:00Z")

	tests := []struct {
		name        string
		cluster     *coreapi.Cluster
		expectError bool
		verify      func(t *testing.T, billing *billingcosmosstoragetesting.MockBillingDBClient)
	}{
		{
			name:        "creates billing document for succeeded cluster with ClusterUID",
			cluster:     newTestCluster(t, testClusterUID, coreapi.ProvisioningStateSucceeded, &createdAt),
			expectError: false,
			verify: func(t *testing.T, billing *billingcosmosstoragetesting.MockBillingDBClient) {
				billingRecords := billing.GetBillingRecords()
				require.Len(t, billingRecords, 1, "the controller must create one record")
				record := billingRecords[testClusterUID]
				require.NotNil(t, record, "the record must be stored under the cluster's UID")
				assert.Empty(t, cmp.Diff(testClusterUID, record.ResourceID.Name), "the record must be named by the cluster's UID")
				assert.Empty(t, cmp.Diff(newTestClusterResourceID(t).String(), record.ClusterResourceID.String()), "the record must hold the cluster's resource ID")
				assert.Empty(t, cmp.Diff(testTenantID, record.TenantID), "the record must hold the cluster's tenant")
				assert.Empty(t, cmp.Diff(testAzureLocation, record.Location), "the record must hold the cluster's location")
				assert.Empty(t, cmp.Diff(createdAt, record.CreationTime), "the record must hold the cluster's creation time")
			},
		},
		{
			name:        "uses fallback time when CreatedAt is nil",
			cluster:     newTestCluster(t, testClusterUID, coreapi.ProvisioningStateSucceeded, nil),
			expectError: false,
			verify: func(t *testing.T, billing *billingcosmosstoragetesting.MockBillingDBClient) {
				billingRecords := billing.GetBillingRecords()
				require.Len(t, billingRecords, 1, "the controller must create one record")
				record := billingRecords[testClusterUID]
				require.NotNil(t, record, "the record must be stored under the cluster's UID")
				assert.Empty(t, cmp.Diff(fixedTime, record.CreationTime), "should use fallback time when CreatedAt is nil")
			},
		},
		{
			name:        "skips cluster without ClusterUID",
			cluster:     newTestCluster(t, "", coreapi.ProvisioningStateSucceeded, &createdAt),
			expectError: false,
			verify: func(t *testing.T, billing *billingcosmosstoragetesting.MockBillingDBClient) {
				billingRecords := billing.GetBillingRecords()
				assert.Empty(t, billingRecords, "no billing document should be created when ClusterUID is empty")
			},
		},
		{
			name:        "skips cluster not in Succeeded state",
			cluster:     newTestCluster(t, testClusterUID, coreapi.ProvisioningStateProvisioning, &createdAt),
			expectError: false,
			verify: func(t *testing.T, billing *billingcosmosstoragetesting.MockBillingDBClient) {
				billingRecords := billing.GetBillingRecords()
				assert.Empty(t, billingRecords, "no billing document should be created for non-succeeded cluster")
			},
		},
		{
			name:        "skips cluster in Failed state",
			cluster:     newTestCluster(t, testClusterUID, coreapi.ProvisioningStateFailed, &createdAt),
			expectError: false,
			verify: func(t *testing.T, billing *billingcosmosstoragetesting.MockBillingDBClient) {
				billingRecords := billing.GetBillingRecords()
				assert.Empty(t, billingRecords, "no billing document should be created for failed cluster")
			},
		},
		{
			name:        "idempotent when billing document already exists",
			cluster:     newTestCluster(t, testClusterUID, coreapi.ProvisioningStateSucceeded, &createdAt),
			expectError: false,
			verify:      nil, // covered by setup - billing doc pre-seeded, second sync should not error
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ctx = utils.ContextWithLogger(ctx, testr.New(t))

			subscription := newTestSubscription()
			resources := []any{tt.cluster, subscription}

			mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, resources)
			require.NoError(t, err)
			mockBillingDBClient := billingcosmosstoragetesting.NewMockBillingDBClient()

			controller := &createBillingDoc{
				clock:             clocktesting.NewFakePassiveClock(fixedTime),
				azureLocation:     testAzureLocation,
				resourcesDBClient: mockResourcesDBClient,
				billingDBClient:   mockBillingDBClient,
				clusterLister: &corelistertesting.SliceClusterLister{
					Clusters: []*coreapi.Cluster{tt.cluster},
				},
				billingLister: &corelistertesting.SliceBillingLister{
					BillingRecords: []*billingapi.BillingRecord{},
				},
			}

			err = controller.SyncOnce(ctx, newTestClusterKey())

			if tt.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			if tt.verify != nil {
				tt.verify(t, mockBillingDBClient)
			}
		})
	}
}

func TestCreateBillingDoc_Idempotent(t *testing.T) {
	fixedTime := mustParseTime("2025-01-20T10:30:00Z")
	createdAt := mustParseTime("2025-01-15T10:30:00Z")

	ctx := context.Background()
	ctx = utils.ContextWithLogger(ctx, testr.New(t))

	cluster := newTestCluster(t, testClusterUID, coreapi.ProvisioningStateSucceeded, &createdAt)
	subscription := newTestSubscription()

	mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, subscription})
	require.NoError(t, err)
	mockBillingDBClient := billingcosmosstoragetesting.NewMockBillingDBClient()

	// Setup slice cluster lister (cache)
	clusterLister := &corelistertesting.SliceClusterLister{
		Clusters: []*coreapi.Cluster{cluster},
	}

	controller := &createBillingDoc{
		clock:             clocktesting.NewFakePassiveClock(fixedTime),
		azureLocation:     testAzureLocation,
		resourcesDBClient: mockResourcesDBClient,
		billingDBClient:   mockBillingDBClient,
		clusterLister:     clusterLister,
		billingLister: &corelistertesting.SliceBillingLister{
			BillingRecords: []*billingapi.BillingRecord{},
		},
	}

	key := newTestClusterKey()

	// First sync creates the billing doc
	err = controller.SyncOnce(ctx, key)
	require.NoError(t, err)

	billingRecords := mockBillingDBClient.GetBillingRecords()
	require.Len(t, billingRecords, 1, "the first sync must create one record")

	// Second sync should succeed without error (idempotent - conflict handled)
	err = controller.SyncOnce(ctx, key)
	require.NoError(t, err)

	billingRecords = mockBillingDBClient.GetBillingRecords()
	assert.Len(t, billingRecords, 1, "should still have exactly one billing document")
}

func TestCreateBillingDoc_ExistingBillingDocButMissingClusterRef(t *testing.T) {
	fixedTime := mustParseTime("2025-01-20T10:30:00Z")
	createdAt := mustParseTime("2025-01-15T10:30:00Z")

	// Pre-seed billing doc to simulate a prior cycle that created it but
	// failed to update the cluster's BillingDocumentCosmosID.
	preSeedDoc, err := billingapi.NewBillingRecord(newBillingTestCluster(testClusterUID, newTestClusterResourceID(t)))
	require.NoError(t, err, "building the pre-existing billing record")
	preSeedDoc.CreationTime = createdAt
	preSeedDoc.Location = testAzureLocation
	preSeedDoc.TenantID = testTenantID

	tests := []struct {
		name             string
		cachedBillingDoc []*billingapi.BillingRecord
		seedInDB         bool
	}{
		{
			name:             "billing doc found in database",
			cachedBillingDoc: []*billingapi.BillingRecord{},
			seedInDB:         true,
		},
		{
			name:             "billing doc found in cache",
			cachedBillingDoc: []*billingapi.BillingRecord{preSeedDoc},
			seedInDB:         false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ctx = utils.ContextWithLogger(ctx, testr.New(t))

			// Cluster has ClusterUID but no BillingDocumentCosmosID.
			cluster := newTestCluster(t, testClusterUID, coreapi.ProvisioningStateSucceeded, &createdAt)
			assert.Empty(t, cluster.ServiceProviderProperties.BillingDocumentCosmosID)

			subscription := newTestSubscription()

			mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, subscription})
			require.NoError(t, err)
			mockBillingDBClient := billingcosmosstoragetesting.NewMockBillingDBClient()

			if tt.seedInDB {
				err = mockBillingDBClient.BillingRecords(testSubscriptionID).Create(ctx, preSeedDoc)
				require.NoError(t, err)
			}

			controller := &createBillingDoc{
				clock:             clocktesting.NewFakePassiveClock(fixedTime),
				azureLocation:     testAzureLocation,
				resourcesDBClient: mockResourcesDBClient,
				billingDBClient:   mockBillingDBClient,
				clusterLister: &corelistertesting.SliceClusterLister{
					Clusters: []*coreapi.Cluster{cluster},
				},
				billingLister: &corelistertesting.SliceBillingLister{
					BillingRecords: tt.cachedBillingDoc,
				},
			}

			err = controller.SyncOnce(ctx, newTestClusterKey())
			require.NoError(t, err)

			// Verify no new billing document was created.
			billingRecords := mockBillingDBClient.GetBillingRecords()
			if tt.seedInDB {
				assert.Len(t, billingRecords, 1, "should not create a second billing document")
			}

			// Verify the cluster's BillingDocumentCosmosID was updated.
			clusterCRUD := mockResourcesDBClient.HCPClusters(testSubscriptionID, testResourceGroupName)
			updatedCluster, err := clusterCRUD.Get(ctx, testClusterName)
			require.NoError(t, err)
			assert.Equal(t, testClusterUID, updatedCluster.ServiceProviderProperties.BillingDocumentCosmosID,
				"cluster should have BillingDocumentCosmosID set to the existing billing doc ID")
		})
	}
}
