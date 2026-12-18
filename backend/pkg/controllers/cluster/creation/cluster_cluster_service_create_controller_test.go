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

package creation

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/blang/semver/v4"
	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	arohcpv1alpha1 "github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/azureresourcesapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/nodepoolegresspubliciphelpers"
	"github.com/Azure/ARO-HCP/internal/apitesting/coreapitesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listers/azureresourceslisters"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/fleetlistertesting"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// Test constants
const (
	testSubscriptionID      = "00000000-0000-0000-0000-000000000000"
	testResourceGroupName   = "test-rg"
	testClusterName         = "test-cluster"
	testClusterServiceIDStr = "/api/aro_hcp/v1alpha1/clusters/abc123"
	testTenantID            = "11111111-1111-1111-1111-111111111111"
	testClusterUID          = "00000000-0000-0000-0000-000000000000"
	// testManagedResourceGroup must match what coreapitesting.MinimumValidClusterTestCase() sets.
	testManagedResourceGroup = "testManagedResourceGroup"
	// testStampIdentifier / testProvisionShardID drive the management-cluster
	// placement + provision-shard-pinning fixtures.
	testStampIdentifier  = "1"
	testProvisionShardID = "shard-abc123"
)

// testManagementClusterResourceID returns the resource ID of the placed management cluster.
func testManagementClusterResourceID() *azcorearm.ResourceID {
	return metadataapi.Must(fleetapihelpers.ToManagementClusterResourceID(testStampIdentifier))
}

// newTestManagementCluster returns a management cluster carrying the CS provision
// shard used by the provision-shard-pinning tests.
func newTestManagementCluster() *fleetapi.ManagementCluster {
	resourceID := testManagementClusterResourceID()
	return &fleetapi.ManagementCluster{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: testStampIdentifier},
		Status: fleetapi.ManagementClusterStatus{
			PublicDNSZoneResourceID:        metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID + "/resourceGroups/dns/providers/Microsoft.Network/dnsZones/example.com")),
			ClusterServiceProvisionShardID: ptr.To(metadataapi.Must(metadataapi.NewInternalID("/api/aro_hcp/v1alpha1/provision_shards/" + testProvisionShardID))),
		},
	}
}

// testClusterResourceID builds the ARM resource ID for the test cluster.
func testClusterResourceID() *azcorearm.ResourceID {
	return metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName,
	))
}

// newTestCluster returns a Cluster based on MinimumValidClusterTestCase with
// test-constant IDs. Callers can further customize it via functional opts.
// MinimumValidClusterTestCase is used as the base because createClusterServiceCluster
// calls ocm.BuildCSCluster, which requires a fully-populated cluster (version, DNS, subnet, etc.).
func newTestCluster(opts ...func(*coreapi.Cluster)) *coreapi.Cluster {
	rid := testClusterResourceID()
	cluster := coreapitesting.MinimumValidClusterTestCase()
	cluster.CosmosMetadata = coreapi.CosmosMetadata{
		ResourceID:   rid,
		PartitionKey: strings.ToLower(rid.SubscriptionID),
	}
	cluster.ID = rid
	cluster.Name = testClusterName
	cluster.Type = rid.ResourceType.String()
	cluster.ServiceProviderProperties.ClusterServiceID = nil
	cluster.ServiceProviderProperties.PendingClusterServiceID = nil
	cluster.ServiceProviderProperties.ClusterUID = testClusterUID
	for _, opt := range opts {
		opt(cluster)
	}
	return cluster
}

// newTestSubscription returns a minimal Subscription with tenant ID set.
func newTestSubscription() *coreapi.Subscription {
	rid := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID))
	return &coreapi.Subscription{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   rid,
			PartitionKey: strings.ToLower(rid.SubscriptionID),
		},
		Properties: &coreapi.SubscriptionProperties{TenantId: ptr.To(testTenantID)},
	}
}

// newTestSPC returns a ServiceProviderCluster for the test cluster.
// Callers can customize it via functional opts.
func newTestSPC(opts ...func(*coreapi.ServiceProviderCluster)) *coreapi.ServiceProviderCluster {
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(fmt.Sprintf("%s/%s/%s",
		testClusterResourceID().String(),
		coreapi.ServiceProviderClusterResourceTypeName,
		coreapi.ServiceProviderClusterResourceName,
	)))
	spc := &coreapi.ServiceProviderCluster{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID},
		Spec:           coreapi.ServiceProviderClusterSpec{},
	}
	spc.SetPartitionKey(testSubscriptionID)
	for _, opt := range opts {
		opt(spc)
	}
	return spc
}

func setDenyAssignmentsCreated(spc *coreapi.ServiceProviderCluster) {
	spc.Status.AzureResources.DenyAssignments.AzureResources = []coreapi.DenyAssignmentReference{{
		DenyAssignmentType:       "resources-deny-assignment",
		DenyAssignmentResourceID: metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/testManagedResourceGroup/providers/Microsoft.Authorization/denyAssignments/00000000-0000-0000-0000-000000000001")),
	}}
	recheckTime := metav1.Now()
	spc.Status.AzureResources.DenyAssignments.EarliestRecheckTime = &recheckTime
}

// setDataPlaneOIDCFederationCreated seeds spc so every data-plane operator
// identity in newTestCluster()'s DataPlaneOperators map reports OIDC
// federation as fully ensured: identity resolved and matching, at least one
// FIC confirmed in AzureResources, and nothing left pending.
func setDataPlaneOIDCFederationCreated(spc *coreapi.ServiceProviderCluster) {
	dataPlaneOperators := newTestCluster().CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators
	federation := make(map[coreapi.DataplaneOIDCFederationAssignmentKey]*coreapi.DataplaneOIDCFederationAssignmentStatus, len(dataPlaneOperators))
	for operatorName, resourceID := range dataPlaneOperators {
		identityResourceIDStr := strings.ToLower(resourceID.String())
		target := coreapi.DataplaneOIDCFederationIdentityInstance{
			ClientID:    identityResourceIDStr + "-client",
			PrincipalID: identityResourceIDStr + "-principal",
			TenantID:    identityResourceIDStr + "-tenant",
		}
		federation[coreapi.DataplaneOIDCFederationAssignmentKey{
			IdentityResourceID: identityResourceIDStr,
			OperatorName:       operatorName,
		}] = &coreapi.DataplaneOIDCFederationAssignmentStatus{
			TargetIdentity:  target,
			EnsuredIdentity: &target,
			AzureResources: []*azcorearm.ResourceID{
				metadataapi.Must(azcorearm.ParseResourceID(resourceID.String() + "/federatedIdentityCredentials/00000000-0000-0000-0000-000000000001")),
			},
		}
	}
	spc.Status.ManagedIdentitiesWithDataPlaneWorkloadsOIDCFederation = federation
}

func TestClusterClusterServiceCreate_SyncOnce(t *testing.T) {
	desiredVersion := ptr.To(semver.MustParse("4.20.0"))
	clusterInternalID := metadataapi.Must(metadataapi.NewInternalID(testClusterServiceIDStr))
	pendingClusterServiceID := metadataapi.Must(metadataapi.NewInternalID(testClusterServiceIDStr))

	tests := []struct {
		name                           string
		listCluster                    *coreapi.Cluster                // cluster seeded into the lister (nil = not found)
		dbCluster                      *coreapi.Cluster                // cluster stored in the DB
		existingServiceProviderCluster *coreapi.ServiceProviderCluster // nil = not pre-seeded; controller get-or-creates
		managementClusters             []*fleetapi.ManagementCluster   // seeded into the fleet lister
		denyAssignmentsDisabled        bool                            // simulates an environment without a real FPA
		setupMockCS                    func(ctrl *gomock.Controller) ocm.ClusterServiceClientSpec
		expectError                    bool
		verifyDB                       func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient)
	}{
		{
			name: "successful sync dispatches using persisted DNS names",
			listCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			dbCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
				c.ServiceProviderProperties.DNS = coreapi.ServiceProviderDNSProfile{BaseDomain: "abcde.example.com"}
			}),
			existingServiceProviderCluster: newTestSPC(func(spc *coreapi.ServiceProviderCluster) {
				spc.Spec.ControlPlaneVersion.DesiredVersion = desiredVersion
				spc.Spec.ManagementClusterResourceID = testManagementClusterResourceID()
				setDenyAssignmentsCreated(spc)
				setDataPlaneOIDCFederationCreated(spc)
			}),
			managementClusters: []*fleetapi.ManagementCluster{newTestManagementCluster()},
			setupMockCS: func(ctrl *gomock.Controller) ocm.ClusterServiceClientSpec {
				mockCS := ocm.NewMockClusterServiceClientSpec(ctrl)
				mockCS.EXPECT().
					ListClusters(gomock.Any()).
					Return(ocm.NewSimpleClusterListIterator(nil, nil))
				mockCS.EXPECT().
					PostCluster(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, builder *arohcpv1alpha1.ClusterBuilder) (*arohcpv1alpha1.Cluster, error) {
						built, buildErr := builder.Build()
						require.NoError(t, buildErr)
						assert.Equal(t, pendingClusterServiceID.ID(), built.ID(), "PostCluster should use the final segment of PendingClusterServiceID")
						assert.Equal(t, testProvisionShardID, built.ProvisionShardID(), "PostCluster should pin the provision shard from the placed management cluster")
						assert.Equal(t, "abcde.example.com", built.DNS().BaseDomain())
						assert.Equal(t, "testcluster", built.DomainPrefix())
						csCluster, err := arohcpv1alpha1.NewCluster().
							ID(pendingClusterServiceID.ID()).
							HREF(testClusterServiceIDStr).
							Build()
						require.NoError(t, err)
						return csCluster, nil
					})
				return mockCS
			},
			expectError: false,
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				cluster, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
				require.NoError(t, err)
				require.NotNil(t, cluster.ServiceProviderProperties.ClusterServiceID, "successful create persists ID in the same reconcile")
				assert.Equal(t, "abcde.example.com", cluster.ServiceProviderProperties.DNS.BaseDomain)
			},
		},
		{
			name: "skip when cluster already has ClusterServiceID",
			listCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.ClusterServiceID = &clusterInternalID
			}),
			dbCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.ClusterServiceID = &clusterInternalID
			}),
			setupMockCS: func(ctrl *gomock.Controller) ocm.ClusterServiceClientSpec {
				return ocm.NewMockClusterServiceClientSpec(ctrl)
			},
			expectError: false,
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				cluster, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
				require.NoError(t, err)
				require.NotNil(t, cluster.ServiceProviderProperties.ClusterServiceID)
				assert.Equal(t, testClusterServiceIDStr, cluster.ServiceProviderProperties.ClusterServiceID.String())
			},
		},
		{
			name:        "skip when PendingClusterServiceID is nil",
			listCluster: newTestCluster(),
			dbCluster:   newTestCluster(),
			setupMockCS: func(ctrl *gomock.Controller) ocm.ClusterServiceClientSpec {
				return ocm.NewMockClusterServiceClientSpec(ctrl)
			},
			expectError: false,
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				cluster, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
				require.NoError(t, err)
				assert.Nil(t, cluster.ServiceProviderProperties.ClusterServiceID)
			},
		},
		{
			name: "desired version not set waits without dispatching",
			listCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			dbCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			existingServiceProviderCluster: newTestSPC(func(spc *coreapi.ServiceProviderCluster) {
				// Placement is resolved so the needsWork placement gate passes; the desired
				// version is intentionally left nil so this case isolates the desired-version
				// precondition.
				spc.Spec.ManagementClusterResourceID = testManagementClusterResourceID()
			}),
			setupMockCS: func(ctrl *gomock.Controller) ocm.ClusterServiceClientSpec {
				return ocm.NewMockClusterServiceClientSpec(ctrl)
			},
			expectError: false,
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				cluster, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
				require.NoError(t, err)
				assert.Nil(t, cluster.ServiceProviderProperties.ClusterServiceID)
			},
		},
		{
			name: "deny assignments still pending waits without dispatching",
			listCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			dbCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			existingServiceProviderCluster: newTestSPC(func(spc *coreapi.ServiceProviderCluster) {
				// The desired version is resolved (that precondition passes)...
				spc.Spec.ControlPlaneVersion.DesiredVersion = desiredVersion
				// ...but deny assignments are still pending, so cluster creation must not dispatch yet.
				spc.Status.AzureResources.DenyAssignments.PendingAzureResources = []coreapi.DenyAssignmentReference{{DenyAssignmentType: "resources-deny-assignment", DenyAssignmentResourceID: metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/testManagedResourceGroup/providers/Microsoft.Authorization/denyAssignments/00000000-0000-0000-0000-000000000001"))}}
			}),
			setupMockCS: func(ctrl *gomock.Controller) ocm.ClusterServiceClientSpec {
				// No CS calls are expected: gomock fails the test if the controller dispatches.
				return ocm.NewMockClusterServiceClientSpec(ctrl)
			},
			expectError: false,
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				cluster, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
				require.NoError(t, err)
				assert.Nil(t, cluster.ServiceProviderProperties.ClusterServiceID, "cluster creation must not dispatch while deny assignments are pending")
			},
		},
		{
			name: "data-plane OIDC federation still pending waits without dispatching",
			listCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			dbCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			existingServiceProviderCluster: newTestSPC(func(spc *coreapi.ServiceProviderCluster) {
				spc.Spec.ControlPlaneVersion.DesiredVersion = desiredVersion
				// Deny assignments are already created so the (independent) deny-assignment gate
				// passes; this case isolates the OIDC federation gate. OIDC federation is left
				// unseeded, so no operator has an ensured entry yet.
				setDenyAssignmentsCreated(spc)
			}),
			setupMockCS: func(ctrl *gomock.Controller) ocm.ClusterServiceClientSpec {
				// No CS calls are expected: gomock fails the test if the controller dispatches.
				return ocm.NewMockClusterServiceClientSpec(ctrl)
			},
			expectError: false,
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				cluster, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
				require.NoError(t, err)
				assert.Nil(t, cluster.ServiceProviderProperties.ClusterServiceID, "cluster creation must not dispatch while data-plane OIDC federation is pending")
			},
		},
		{
			name: "deny assignments disabled (no real FPA) dispatches without waiting on them",
			listCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			dbCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
				c.ServiceProviderProperties.DNS = coreapi.ServiceProviderDNSProfile{BaseDomain: "abcde.example.com"}
			}),
			existingServiceProviderCluster: newTestSPC(func(spc *coreapi.ServiceProviderCluster) {
				// Desired version is resolved, and NO deny assignments are tracked because the
				// ClusterDenyAssignment controller is disabled in this environment.
				spc.Spec.ControlPlaneVersion.DesiredVersion = desiredVersion
				// Placement is resolved so the (independent) placement gate does not block; this
				// case isolates the deny-assignment behaviour.
				spc.Spec.ManagementClusterResourceID = testManagementClusterResourceID()
				setDataPlaneOIDCFederationCreated(spc)
			}),
			managementClusters:      []*fleetapi.ManagementCluster{newTestManagementCluster()},
			denyAssignmentsDisabled: true,
			setupMockCS: func(ctrl *gomock.Controller) ocm.ClusterServiceClientSpec {
				mockCS := ocm.NewMockClusterServiceClientSpec(ctrl)
				mockCS.EXPECT().
					ListClusters(gomock.Any()).
					Return(ocm.NewSimpleClusterListIterator(nil, nil))
				mockCS.EXPECT().
					PostCluster(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, builder *arohcpv1alpha1.ClusterBuilder) (*arohcpv1alpha1.Cluster, error) {
						csCluster, err := arohcpv1alpha1.NewCluster().
							ID(pendingClusterServiceID.ID()).
							HREF(testClusterServiceIDStr).
							Build()
						require.NoError(t, err)
						return csCluster, nil
					})
				return mockCS
			},
			expectError: false,
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				cluster, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
				require.NoError(t, err)
				require.NotNil(t, cluster.ServiceProviderProperties.ClusterServiceID, "successful create persists ID in the same reconcile")
			},
		},
		{
			name: "confirmed deny assignments without a completed reconcile wait without dispatching",
			listCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			dbCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			existingServiceProviderCluster: newTestSPC(func(spc *coreapi.ServiceProviderCluster) {
				spc.Spec.ControlPlaneVersion.DesiredVersion = desiredVersion
				setDenyAssignmentsCreated(spc)
				spc.Status.AzureResources.DenyAssignments.EarliestRecheckTime = nil
			}),
			setupMockCS: func(ctrl *gomock.Controller) ocm.ClusterServiceClientSpec {
				return ocm.NewMockClusterServiceClientSpec(ctrl)
			},
			expectError: false,
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				cluster, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
				require.NoError(t, err)
				assert.Nil(t, cluster.ServiceProviderProperties.ClusterServiceID, "cluster creation must not dispatch before deny-assignment reconciliation completes")
			},
		},
		{
			name: "defer creation when placement intent (Spec.ManagementClusterResourceID) is not resolved",
			listCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			dbCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			existingServiceProviderCluster: newTestSPC(func(spc *coreapi.ServiceProviderCluster) {
				spc.Spec.ControlPlaneVersion.DesiredVersion = desiredVersion
				// Deny assignments are already created so the (independent) deny-assignment gate
				// passes; this case isolates the placement gate.
				setDenyAssignmentsCreated(spc)
				// Spec.ManagementClusterResourceID intentionally left nil: placement not resolved.
			}),
			setupMockCS: func(ctrl *gomock.Controller) ocm.ClusterServiceClientSpec {
				// needsWork gates on placement (Spec.ManagementClusterResourceID) read from
				// the ServiceProviderCluster cache before SyncOnce runs, so the Cluster
				// Service ListClusters lookup never happens while placement is unresolved.
				// gomock fails the test if any CS call is made.
				return ocm.NewMockClusterServiceClientSpec(ctrl)
			},
			expectError: false,
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				cluster, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
				require.NoError(t, err)
				// No CS cluster created: ClusterServiceID stays nil and the pending
				// ID is preserved for the next attempt once placement lands.
				assert.Nil(t, cluster.ServiceProviderProperties.ClusterServiceID)
				assert.NotNil(t, cluster.ServiceProviderProperties.PendingClusterServiceID)
			},
		},
		{
			name: "adopts existing Cluster Service cluster for Azure resource",
			listCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			dbCluster: newTestCluster(func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.PendingClusterServiceID = &pendingClusterServiceID
			}),
			existingServiceProviderCluster: newTestSPC(func(spc *coreapi.ServiceProviderCluster) {
				spc.Spec.ControlPlaneVersion.DesiredVersion = desiredVersion
				spc.Spec.ManagementClusterResourceID = testManagementClusterResourceID()
				setDenyAssignmentsCreated(spc)
				setDataPlaneOIDCFederationCreated(spc)
			}),
			managementClusters: []*fleetapi.ManagementCluster{newTestManagementCluster()},
			setupMockCS: func(ctrl *gomock.Controller) ocm.ClusterServiceClientSpec {
				mockCS := ocm.NewMockClusterServiceClientSpec(ctrl)
				// Build the CS cluster with Azure fields matching the test cluster so it
				// passes the csClustersMatchingClusterByAzureInfo filter.
				csCluster, err := arohcpv1alpha1.NewCluster().
					HREF(testClusterServiceIDStr).
					DomainPrefix("testcluster").
					Azure(arohcpv1alpha1.NewAzure().
						SubscriptionID(strings.ToLower(testSubscriptionID)).
						ResourceGroupName(strings.ToLower(testResourceGroupName)).
						ResourceName(strings.ToLower(testClusterName)).
						TenantID(testTenantID).
						ManagedResourceGroupName(testManagedResourceGroup)).
					Build()
				require.NoError(t, err)
				mockCS.EXPECT().
					ListClusters(gomock.Any()).
					Return(ocm.NewSimpleClusterListIterator([]*arohcpv1alpha1.Cluster{csCluster}, nil))
				return mockCS
			},
			expectError: false,
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				cluster, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
				require.NoError(t, err)
				require.NotNil(t, cluster.ServiceProviderProperties.ClusterServiceID)
				assert.Equal(t, testClusterServiceIDStr, cluster.ServiceProviderProperties.ClusterServiceID.String())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ctx = utils.ContextWithLogger(ctx, testr.New(t))
			ctrl := gomock.NewController(t)

			subscription := newTestSubscription()
			mockDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{subscription, tt.dbCluster})
			require.NoError(t, err)

			if tt.existingServiceProviderCluster != nil {
				_, err := mockDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Create(ctx, tt.existingServiceProviderCluster, nil)
				require.NoError(t, err)
			}

			mockCS := tt.setupMockCS(ctrl)

			var listerClusters []*coreapi.Cluster
			if tt.listCluster != nil {
				listerClusters = []*coreapi.Cluster{tt.listCluster}
			}
			var listerSPCs []*coreapi.ServiceProviderCluster
			if tt.existingServiceProviderCluster != nil {
				listerSPCs = []*coreapi.ServiceProviderCluster{tt.existingServiceProviderCluster}
			}
			stackLister := &fakeDeploymentStackDesireLister{err: cosmosstorageutils.NewNotFoundError()}
			if tt.dbCluster != nil && tt.existingServiceProviderCluster != nil && len(controllerutils.ClusterServiceIDForCluster(tt.dbCluster)) > 0 {
				tt.existingServiceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource = metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID + "/resourceGroups/" + tt.dbCluster.CustomerProperties.Platform.ManagedResourceGroup))
				reserveTestNodePoolEgressPublicIPs(tt.existingServiceProviderCluster, tt.dbCluster)
				spec, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(tt.dbCluster, tt.existingServiceProviderCluster, subscription)
				require.NoError(t, err)
				require.NotNil(t, spec)
				hash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(*spec)
				require.NoError(t, err)
				stackLister = &fakeDeploymentStackDesireLister{desire: &azureresourcesapi.DeploymentStackDesire{Spec: *spec, Status: azureresourcesapi.DeploymentStackDesireStatus{ObservedSpecHash: hash, Conditions: []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue}}}}}
				stackLister.desire.Status.Stack = testManagedNodePoolEgressPublicIPs(tt.existingServiceProviderCluster)
			}
			syncer := &clusterClusterServiceCreateSyncer{
				deploymentStackDesireLister:  stackLister,
				resourcesDBClient:            mockDB,
				clusterLister:                &corelistertesting.SliceClusterLister{Clusters: listerClusters},
				serviceProviderClusterLister: &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: listerSPCs},
				subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{subscription}},
				managementClusterLister:      &fleetlistertesting.SliceManagementClusterLister{ManagementClusters: tt.managementClusters},
				clustersServiceClient:        mockCS,
				denyAssignmentsEnabled:       !tt.denyAssignmentsDisabled,
			}

			key := controllerutils.HCPClusterKey{
				SubscriptionID:    testSubscriptionID,
				ResourceGroupName: testResourceGroupName,
				HCPClusterName:    testClusterName,
			}

			err = syncer.SyncOnce(ctx, key)

			if tt.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			if tt.verifyDB != nil {
				tt.verifyDB(t, ctx, mockDB)
			}
		})
	}
}

func reserveTestNodePoolEgressPublicIPs(serviceProviderCluster *coreapi.ServiceProviderCluster, cluster *coreapi.Cluster) {
	for index := 0; index < 9; index++ {
		serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs = append(serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs, metadataapi.Must(azcorearm.ParseResourceID(fmt.Sprintf("%s/providers/Microsoft.Network/publicIPAddresses/%s-%d", serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource.String(), controllerutils.ClusterServiceIDForCluster(cluster), index))))
	}
}

func testManagedNodePoolEgressPublicIPs(serviceProviderCluster *coreapi.ServiceProviderCluster) *armdeploymentstacks.DeploymentStack {
	stack := &armdeploymentstacks.DeploymentStack{Properties: &armdeploymentstacks.DeploymentStackProperties{ProvisioningState: ptr.To(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)}}
	for _, resourceID := range serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs {
		stack.Properties.Resources = append(stack.Properties.Resources, &armdeploymentstacks.ManagedResourceReference{ID: ptr.To(resourceID.String()), Status: ptr.To(armdeploymentstacks.ResourceStatusModeManaged)})
	}
	return stack
}

func TestCreatePreconditionNodePoolEgressPublicIPsAlwaysFPA(t *testing.T) {
	cluster := newTestCluster(func(cluster *coreapi.Cluster) {
		cluster.ServiceProviderProperties.PendingClusterServiceID = ptr.To(metadataapi.Must(metadataapi.NewInternalID(testClusterServiceIDStr)))
		cluster.CustomerProperties.Platform.ManagedResourceGroup = testManagedResourceGroup
		cluster.CustomerProperties.Platform.OutboundType = metadataapi.OutboundTypeLoadBalancer
	})
	serviceProviderCluster := newTestSPC(func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
		serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource = metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID + "/resourceGroups/" + testManagedResourceGroup))
	})
	reserveTestNodePoolEgressPublicIPs(serviceProviderCluster, cluster)
	subscription := newTestSubscription()
	expected, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(cluster, serviceProviderCluster, subscription)
	require.NoError(t, err)
	require.NotNil(t, expected)
	require.Equal(t, azureresourcesapi.DeploymentStackDesireAuthenticationTypeFPA, expected.Authentication.Type)
	require.Equal(t, *subscription.Properties.TenantId, expected.Authentication.FirstPartyApplication.TenantID)
	hash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(*expected)
	require.NoError(t, err)
	for _, mockFPA := range []bool{false, true} {
		t.Run(fmt.Sprintf("mockFPA=%t", mockFPA), func(t *testing.T) {
			for _, state := range []string{"FPA", "permissions manager", "stale permissions manager", "missing managed IP", "foreign reserved IP scope"} {
				t.Run(state, func(t *testing.T) {
					spcCopy := serviceProviderCluster.DeepCopy()
					if state == "foreign reserved IP scope" {
						spcCopy.Status.AzureResources.ManagedResourceGroup.AzureResource = metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID + "/resourceGroups/other"))
					}
					desire := &azureresourcesapi.DeploymentStackDesire{Spec: *expected.DeepCopy(), Status: azureresourcesapi.DeploymentStackDesireStatus{
						ObservedSpecHash: hash, Stack: testManagedNodePoolEgressPublicIPs(serviceProviderCluster),
						Conditions: []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue}},
					}}
					if strings.Contains(state, "permissions manager") {
						desire.Spec.Authentication = azureresourcesapi.DeploymentStackDesireAuthentication{Type: azureresourcesapi.DeploymentStackDesireAuthenticationTypeInsecureARMPermissionsManager}
						desire.Status.ObservedSpecHash, err = azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec)
						require.NoError(t, err)
						if state == "stale permissions manager" {
							desire.Spec = *expected.DeepCopy()
						}
					}
					if state == "missing managed IP" {
						desire.Status.Stack.Properties.Resources = desire.Status.Stack.Properties.Resources[:8]
					}
					syncer := &clusterClusterServiceCreateSyncer{
						denyAssignmentsEnabled: !mockFPA, mockFirstPartyApplicationRoleAssignmentsEnabled: mockFPA,
						deploymentStackDesireLister: &fakeDeploymentStackDesireLister{desire: desire},
					}
					ready, err := syncer.createPreconditionNodePoolEgressPublicIPs(t.Context(), cluster, spcCopy, subscription)
					require.NoError(t, err)
					require.Equal(t, state == "FPA", ready)
				})
			}
		})
	}
}

func TestCreatePreconditionNodePoolEgressPublicIPsOldCounts(t *testing.T) {
	for _, oldCount := range []int{8, 10} {
		t.Run(fmt.Sprintf("oldCount=%d", oldCount), func(t *testing.T) {
			cluster := newTestCluster(func(cluster *coreapi.Cluster) {
				cluster.ServiceProviderProperties.ClusterServiceID = ptr.To(metadataapi.Must(metadataapi.NewInternalID(testClusterServiceIDStr)))
				cluster.CustomerProperties.Platform.OutboundType = metadataapi.OutboundTypeLoadBalancer
			})
			serviceProviderCluster := newTestSPC(func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
				serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource = metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID + "/resourceGroups/" + testManagedResourceGroup))
			})
			reserveTestNodePoolEgressPublicIPs(serviceProviderCluster, cluster)
			subscription := newTestSubscription()
			spec, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(cluster, serviceProviderCluster, subscription)
			require.NoError(t, err)
			require.NotNil(t, spec)
			desire := &azureresourcesapi.DeploymentStackDesire{Spec: *spec.DeepCopy(), Status: azureresourcesapi.DeploymentStackDesireStatus{
				Stack:      testManagedNodePoolEgressPublicIPs(serviceProviderCluster),
				Conditions: []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue}},
			}}
			resources := make([]map[string]any, 0, oldCount)
			oldIDs := make([]*azcorearm.ResourceID, 0, oldCount)
			desire.Status.Stack.Properties.Resources = nil
			for index := 0; index < oldCount; index++ {
				resource := maps.Clone(spec.Stack.Properties.Template.(map[string]any)["resources"].([]map[string]any)[0])
				resource["name"] = fmt.Sprintf("retired-%d", index)
				resources = append(resources, resource)
				resourceID := metadataapi.Must(azcorearm.ParseResourceID(fmt.Sprintf("%s/providers/Microsoft.Network/publicIPAddresses/retired-%d", serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource, index)))
				oldIDs = append(oldIDs, resourceID)
				desire.Status.Stack.Properties.Resources = append(desire.Status.Stack.Properties.Resources, &armdeploymentstacks.ManagedResourceReference{ID: ptr.To(resourceID.String()), Status: ptr.To(armdeploymentstacks.ResourceStatusModeManaged)})
			}
			desire.Spec.Stack.Properties.Template = maps.Clone(spec.Stack.Properties.Template.(map[string]any))
			desire.Spec.Stack.Properties.Template.(map[string]any)["resources"] = resources
			desire.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec))
			syncer := &clusterClusterServiceCreateSyncer{deploymentStackDesireLister: &fakeDeploymentStackDesireLister{desire: desire}}
			assertReady := func(expected bool) {
				t.Helper()
				ready, err := syncer.createPreconditionNodePoolEgressPublicIPs(t.Context(), cluster, serviceProviderCluster, subscription)
				require.NoError(t, err)
				require.Equal(t, expected, ready)
			}
			assertReady(false)
			desire.Spec = *spec.DeepCopy()
			assertReady(false)
			desire.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec))
			assertReady(false)
			canonicalIDs := serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs
			desire.Status.Stack = testManagedNodePoolEgressPublicIPs(serviceProviderCluster)
			serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs = oldIDs
			ready, err := syncer.createPreconditionNodePoolEgressPublicIPs(t.Context(), cluster, serviceProviderCluster, subscription)
			require.NoError(t, err)
			require.False(t, ready)
			serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs = canonicalIDs
			desire.Status.Stack = testManagedNodePoolEgressPublicIPs(serviceProviderCluster)
			assertReady(true)
		})
	}
}

func TestClusterClusterServiceCreate_NodePoolEgressGate(t *testing.T) {
	for _, state := range []string{"nil target", "invalid target", "target case", "target case stale hash", "nil reservation", "invalid reservation", "observation/SPC first/8", "observation/SPC first/10", "observation/stack first/8", "observation/stack first/10", "success", "extra records", "old reservations", "old managed IDs", "Detach", "case variant reservation", "case insensitive", "missing stack", "missing properties", "missing resources", "subset", "wrong ID", "duplicate ID", "nil resource", "nil ID", "nil status", "delete failed", "remove deny failed", "unknown status", "deleted only", "missing observed hash", "stored hash mismatch", "missing reservations", "missing", "pending", "stale", "changed intent", "old stack target", "failed", "failed resources", "failed resources without error", "degraded", "incomplete stack", "UDR", "unconfirmed MRG", "adoption", "recorded ID", "deleting", "live deleting"} {
		t.Run(state, func(t *testing.T) {
			ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
			pendingID := metadataapi.Must(metadataapi.NewInternalID(testClusterServiceIDStr))
			cluster := newTestCluster(func(cluster *coreapi.Cluster) {
				cluster.ServiceProviderProperties.PendingClusterServiceID = &pendingID
				cluster.ServiceProviderProperties.DNS = coreapi.ServiceProviderDNSProfile{BaseDomain: "abcde.example.com"}
				cluster.CustomerProperties.Platform.ManagedResourceGroup = testManagedResourceGroup
				cluster.CustomerProperties.Platform.OutboundType = metadataapi.OutboundTypeLoadBalancer
			})
			serviceProviderCluster := newTestSPC(func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
				serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion = ptr.To(semver.MustParse("4.20.0"))
				serviceProviderCluster.Spec.ManagementClusterResourceID = testManagementClusterResourceID()
				serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource = metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID + "/resourceGroups/" + testManagedResourceGroup))
				setDataPlaneOIDCFederationCreated(serviceProviderCluster)
			})
			subscription := newTestSubscription()
			reserveTestNodePoolEgressPublicIPs(serviceProviderCluster, cluster)
			spec, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(cluster, serviceProviderCluster, subscription)
			require.NoError(t, err)
			require.NotNil(t, spec, "reserved ID and confirmed MRG must suffice before CS POST")
			hash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(*spec)
			require.NoError(t, err)
			desire := &azureresourcesapi.DeploymentStackDesire{Spec: *spec, Status: azureresourcesapi.DeploymentStackDesireStatus{
				ObservedSpecHash: hash,
				Stack:            testManagedNodePoolEgressPublicIPs(serviceProviderCluster),
				Conditions:       []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue, Reason: "Succeeded"}},
			}}
			lister := &fakeDeploymentStackDesireLister{desire: desire}
			success := desire.DeepCopy()
			observation := strings.HasPrefix(state, "observation/")
			if observation {
				oldCount := 8
				if strings.HasSuffix(state, "/10") {
					oldCount = 10
				}
				oldIDs := make([]*azcorearm.ResourceID, 0, oldCount)
				resources := make([]map[string]any, 0, oldCount)
				for index := 0; index < oldCount; index++ {
					resourceID := metadataapi.Must(azcorearm.ParseResourceID(fmt.Sprintf("%s/providers/Microsoft.Network/publicIPAddresses/retired-%d", serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource, index)))
					oldIDs = append(oldIDs, resourceID)
					resource := maps.Clone(spec.Stack.Properties.Template.(map[string]any)["resources"].([]map[string]any)[0])
					resource["name"] = resourceID.Name
					resources = append(resources, resource)
				}
				if strings.Contains(state, "SPC first") {
					desire.Spec.Stack.Properties.Template = maps.Clone(spec.Stack.Properties.Template.(map[string]any))
					desire.Spec.Stack.Properties.Template.(map[string]any)["resources"] = resources
					desire.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec))
					desire.Status.Stack.Properties.Resources = nil
					for _, resourceID := range oldIDs {
						desire.Status.Stack.Properties.Resources = append(desire.Status.Stack.Properties.Resources, &armdeploymentstacks.ManagedResourceReference{ID: ptr.To(resourceID.String()), Status: ptr.To(armdeploymentstacks.ResourceStatusModeManaged)})
					}
				} else {
					serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs = oldIDs
				}
			}
			canPost := state == "success" || state == "case insensitive" || state == "case variant reservation"
			cachedCluster := cluster
			switch state {
			case "nil target":
				desire.Spec.TargetResourceID = nil
			case "invalid target":
				desire.Spec.TargetResourceID = &azcorearm.ResourceID{}
			case "target case", "target case stale hash":
				desire.Spec.TargetResourceID = metadataapi.Must(azcorearm.ParseResourceID(strings.ToUpper(spec.TargetResourceID.String())))
				if state == "target case" {
					desire.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec))
				}
			case "case variant reservation":
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = metadataapi.Must(azcorearm.ParseResourceID(strings.ToUpper(serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0].String())))
			case "nil reservation":
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = nil
			case "old reservations":
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = metadataapi.Must(azcorearm.ParseResourceID(serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0].String() + "-old"))
			case "old managed IDs":
				desire.Status.Stack.Properties.Resources[0].ID = ptr.To(*desire.Status.Stack.Properties.Resources[0].ID + "-old")
			case "Detach":
				desire.Spec.Stack.Properties.ActionOnUnmanage.Resources = ptr.To(armdeploymentstacks.UnmanageActionResourceModeDetach)
				desire.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec))
			case "extra records":
				desire.Status.Stack.Properties.Resources = append(desire.Status.Stack.Properties.Resources, nil, &armdeploymentstacks.ManagedResourceReference{ID: ptr.To("/unrelated"), Status: ptr.To(armdeploymentstacks.ResourceStatusModeManaged)})
			case "case insensitive":
				for _, resource := range desire.Status.Stack.Properties.Resources {
					resource.ID = ptr.To(strings.ToUpper(*resource.ID))
				}
			case "missing stack":
				desire.Status.Stack = nil
			case "missing properties":
				desire.Status.Stack.Properties = nil
			case "missing resources":
				desire.Status.Stack.Properties.Resources = nil
			case "subset":
				desire.Status.Stack.Properties.Resources = desire.Status.Stack.Properties.Resources[:8]
			case "wrong ID":
				desire.Status.Stack.Properties.Resources[0].ID = ptr.To("/unrelated")
			case "duplicate ID":
				desire.Status.Stack.Properties.Resources[0] = desire.Status.Stack.Properties.Resources[1]
			case "nil resource":
				desire.Status.Stack.Properties.Resources[0] = nil
			case "nil ID":
				desire.Status.Stack.Properties.Resources[0].ID = nil
			case "nil status":
				desire.Status.Stack.Properties.Resources[0].Status = nil
			case "delete failed":
				desire.Status.Stack.Properties.Resources[0].Status = ptr.To(armdeploymentstacks.ResourceStatusModeDeleteFailed)
			case "remove deny failed":
				desire.Status.Stack.Properties.Resources[0].Status = ptr.To(armdeploymentstacks.ResourceStatusModeRemoveDenyFailed)
			case "unknown status":
				desire.Status.Stack.Properties.Resources[0].Status = ptr.To(armdeploymentstacks.ResourceStatusMode("unknown"))
			case "deleted only":
				for _, resource := range desire.Status.Stack.Properties.Resources {
					desire.Status.Stack.Properties.DeletedResources = append(desire.Status.Stack.Properties.DeletedResources, &armdeploymentstacks.ResourceReference{ID: resource.ID})
				}
				desire.Status.Stack.Properties.Resources = nil
			case "missing observed hash":
				desire.Status.ObservedSpecHash = ""
			case "stored hash mismatch":
				desire.Spec.Stack.Properties.Template = map[string]any{"changed": true}
			case "missing reservations":
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs = nil
			case "missing", "adoption":
				lister.desire = nil
				lister.err = cosmosstorageutils.NewNotFoundError()
			case "pending":
				desire.Status.Conditions[0].Status = metav1.ConditionFalse
			case "stale":
				desire.Status.ObservedSpecHash = "previous-intent"
			case "changed intent":
				cluster.Location = "changed-location"
			case "old stack target":
				desire.Spec.TargetResourceID = metadataapi.Must(azcorearm.ParseResourceID(serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource.String() + "/providers/Microsoft.Resources/deploymentStacks/egress-public-ips"))
				desire.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec))
			case "failed":
				desire.Status.Error = &armdeploymentstacks.ErrorDetail{Code: ptr.To("Conflict"), Message: ptr.To("raw transport diagnostic")}
			case "failed resources", "failed resources without error":
				resource := &armdeploymentstacks.ResourceReferenceExtended{ID: ptr.To(serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0].String())}
				if state == "failed resources" {
					resource.Error = &armdeploymentstacks.ErrorDetail{Code: ptr.To("AuthorizationFailed"), Message: ptr.To("permission missing")}
				}
				desire.Status.Stack = &armdeploymentstacks.DeploymentStack{Properties: &armdeploymentstacks.DeploymentStackProperties{
					ProvisioningState: ptr.To(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded),
					FailedResources:   []*armdeploymentstacks.ResourceReferenceExtended{resource},
				}}
			case "degraded":
				desire.Status.Conditions = append(desire.Status.Conditions, metav1.Condition{Type: azureresourcesapi.DeploymentStackDesireConditionTypeDegraded, Status: metav1.ConditionTrue})
			case "incomplete stack":
				desire.Status.Stack = &armdeploymentstacks.DeploymentStack{Properties: &armdeploymentstacks.DeploymentStackProperties{ProvisioningState: ptr.To(armdeploymentstacks.DeploymentStackProvisioningStateCreating)}}
			case "UDR":
				cluster.CustomerProperties.Platform.OutboundType = metadataapi.OutboundType("UserDefinedRouting")
				lister.desire = nil
			case "unconfirmed MRG":
				serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource = nil
			case "recorded ID":
				cluster.ServiceProviderProperties.ClusterServiceID = &pendingID
				cluster.ServiceProviderProperties.PendingClusterServiceID = nil
			case "deleting":
				cluster.ServiceProviderProperties.DeletionTimestamp = ptr.To(metav1.Now())
			case "live deleting":
				cachedCluster = cluster.DeepCopy()
				cluster.ServiceProviderProperties.DeletionTimestamp = ptr.To(metav1.Now())
			}
			db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, subscription, serviceProviderCluster})
			require.NoError(t, err)
			persistedReservations := append([]*azcorearm.ResourceID(nil), serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs...)
			if state == "invalid reservation" {
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = &azcorearm.ResourceID{}
			}
			mockCS := ocm.NewMockClusterServiceClientSpec(gomock.NewController(t))
			foundID := pendingID
			csCluster, err := arohcpv1alpha1.NewCluster().ID(foundID.ClusterID()).HREF(foundID.String()).
				Azure(arohcpv1alpha1.NewAzure().SubscriptionID(testSubscriptionID).ResourceGroupName(testResourceGroupName).ResourceName(testClusterName).TenantID(testTenantID).ManagedResourceGroupName(testManagedResourceGroup)).Build()
			require.NoError(t, err)
			if state != "recorded ID" && state != "deleting" && state != "live deleting" {
				var found []*arohcpv1alpha1.Cluster
				if state == "adoption" {
					found = []*arohcpv1alpha1.Cluster{csCluster}
				}
				mockCS.EXPECT().ListClusters(gomock.Any()).Return(ocm.NewSimpleClusterListIterator(found, nil))
			}
			if canPost {
				mockCS.EXPECT().PostCluster(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, builder *arohcpv1alpha1.ClusterBuilder) (*arohcpv1alpha1.Cluster, error) {
					built, err := builder.Build()
					require.NoError(t, err)
					require.Equal(t, pendingID.ClusterID(), built.ID())
					return csCluster, nil
				})
			}
			syncer := &clusterClusterServiceCreateSyncer{
				resourcesDBClient:            db,
				clusterLister:                &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cachedCluster}},
				serviceProviderClusterLister: &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: []*coreapi.ServiceProviderCluster{serviceProviderCluster}},
				subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{subscription}},
				managementClusterLister:      &fleetlistertesting.SliceManagementClusterLister{ManagementClusters: []*fleetapi.ManagementCluster{newTestManagementCluster()}},
				deploymentStackDesireLister:  lister,
				clustersServiceClient:        mockCS,
			}
			if state == "live deleting" {
				require.True(t, syncer.needsWork(ctx, cachedCluster), "active cache must reach the live GET")
				require.False(t, syncer.needsWork(ctx, cluster), "live deletion must stop creation")
			}
			err = syncer.SyncOnce(ctx, controllerutils.HCPClusterKey{SubscriptionID: testSubscriptionID, ResourceGroupName: testResourceGroupName, HCPClusterName: testClusterName})
			switch state {
			case "UDR":
				ready, gateErr := syncer.createPreconditionNodePoolEgressPublicIPs(ctx, cluster, serviceProviderCluster, subscription)
				require.NoError(t, gateErr)
				require.True(t, ready)
				require.ErrorContains(t, err, "unknown value")
			default:
				require.NoError(t, err)
			}
			stored, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
			require.NoError(t, err)
			if canPost || state == "adoption" || state == "recorded ID" {
				require.NotNil(t, stored.ServiceProviderProperties.ClusterServiceID)
				require.Equal(t, foundID, *stored.ServiceProviderProperties.ClusterServiceID)
			} else {
				require.Nil(t, stored.ServiceProviderProperties.ClusterServiceID)
			}
			storedSPC, err := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, err)
			require.Equal(t, persistedReservations, storedSPC.Status.ReservedNodePoolEgressPublicIPResourceIDs)
			if observation || state == "nil target" || state == "invalid target" || state == "nil reservation" || state == "invalid reservation" || state == "target case stale hash" || state == "target case" {
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs = nil
				reserveTestNodePoolEgressPublicIPs(serviceProviderCluster, cluster)
				lister.desire = success
				mockCS.EXPECT().ListClusters(gomock.Any()).Return(ocm.NewSimpleClusterListIterator(nil, nil))
				mockCS.EXPECT().PostCluster(gomock.Any(), gomock.Any()).Return(csCluster, nil)
				require.NoError(t, syncer.SyncOnce(ctx, controllerutils.HCPClusterKey{SubscriptionID: testSubscriptionID, ResourceGroupName: testResourceGroupName, HCPClusterName: testClusterName}), "fresh observations in either order must converge")
				stored, err = db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
				require.NoError(t, err)
				require.Equal(t, pendingID, *stored.ServiceProviderProperties.ClusterServiceID)
			}
		})
	}
}

func TestClusterClusterServiceCreate_findAROHCPClusterByAzureInfo(t *testing.T) {
	azureTestCluster := func(t *testing.T, sub, rg, name, tenant, mrg string) *arohcpv1alpha1.Cluster {
		t.Helper()
		c, err := arohcpv1alpha1.NewCluster().
			Name(name).
			Azure(arohcpv1alpha1.NewAzure().
				SubscriptionID(sub).
				ResourceGroupName(rg).
				ResourceName(name).
				TenantID(tenant).
				ManagedResourceGroupName(mrg)).
			Build()
		require.NoError(t, err)
		return c
	}

	ctx := context.Background()
	defaultSub := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	defaultRG := "my-rg"
	defaultResName := "MyCluster"
	defaultTenant := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	defaultMRG := "arohcp-mycluster-uuid"

	searchString := func(sub, rg, name, tenant, mrg string) string {
		return fmt.Sprintf("azure.subscription_id = '%s' and azure.resource_group_name = '%s' and azure.resource_name = '%s' and azure.tenant_id = '%s' and azure.managed_resource_group_name = '%s'",
			strings.ToLower(sub), strings.ToLower(rg), strings.ToLower(name), tenant, mrg,
		)
	}

	tests := []struct {
		name        string
		sub         string
		rg          string
		resName     string
		tenant      string
		mrg         string
		setupMockCS func(t *testing.T, ctrl *gomock.Controller, wantSearch string) (ocm.ClusterServiceClientSpec, *arohcpv1alpha1.Cluster)
		wantErr     bool
	}{
		{
			name: "found on primary search",
			setupMockCS: func(t *testing.T, ctrl *gomock.Controller, wantSearch string) (ocm.ClusterServiceClientSpec, *arohcpv1alpha1.Cluster) {
				wantSub := strings.ToLower(defaultSub)
				wantRG := strings.ToLower(defaultRG)
				wantName := strings.ToLower(defaultResName)
				match := azureTestCluster(t, wantSub, wantRG, wantName, defaultTenant, defaultMRG)
				mock := ocm.NewMockClusterServiceClientSpec(ctrl)
				mock.EXPECT().
					ListClusters(wantSearch).
					Return(ocm.NewSimpleClusterListIterator([]*arohcpv1alpha1.Cluster{match}, nil))
				return mock, match
			},
		},
		{
			name: "found with uppercase subscription id",
			sub:  strings.ToUpper(defaultSub),
			setupMockCS: func(t *testing.T, ctrl *gomock.Controller, wantSearch string) (ocm.ClusterServiceClientSpec, *arohcpv1alpha1.Cluster) {
				wantSub := strings.ToLower(defaultSub)
				wantRG := strings.ToLower(defaultRG)
				wantName := strings.ToLower(defaultResName)
				match := azureTestCluster(t, wantSub, wantRG, wantName, defaultTenant, defaultMRG)
				mock := ocm.NewMockClusterServiceClientSpec(ctrl)
				mock.EXPECT().
					ListClusters(wantSearch).
					Return(ocm.NewSimpleClusterListIterator([]*arohcpv1alpha1.Cluster{match}, nil))
				return mock, match
			},
		},
		{
			name: "found with uppercase resource group",
			rg:   strings.ToUpper(defaultRG),
			setupMockCS: func(t *testing.T, ctrl *gomock.Controller, wantSearch string) (ocm.ClusterServiceClientSpec, *arohcpv1alpha1.Cluster) {
				wantSub := strings.ToLower(defaultSub)
				wantRG := strings.ToLower(defaultRG)
				wantName := strings.ToLower(defaultResName)
				match := azureTestCluster(t, wantSub, wantRG, wantName, defaultTenant, defaultMRG)
				mock := ocm.NewMockClusterServiceClientSpec(ctrl)
				mock.EXPECT().
					ListClusters(wantSearch).
					Return(ocm.NewSimpleClusterListIterator([]*arohcpv1alpha1.Cluster{match}, nil))
				return mock, match
			},
		},
		{
			name:    "found with uppercase resource name",
			resName: strings.ToUpper(defaultResName),
			setupMockCS: func(t *testing.T, ctrl *gomock.Controller, wantSearch string) (ocm.ClusterServiceClientSpec, *arohcpv1alpha1.Cluster) {
				wantSub := strings.ToLower(defaultSub)
				wantRG := strings.ToLower(defaultRG)
				wantName := strings.ToLower(defaultResName)
				match := azureTestCluster(t, wantSub, wantRG, wantName, defaultTenant, defaultMRG)
				mock := ocm.NewMockClusterServiceClientSpec(ctrl)
				mock.EXPECT().
					ListClusters(wantSearch).
					Return(ocm.NewSimpleClusterListIterator([]*arohcpv1alpha1.Cluster{match}, nil))
				return mock, match
			},
		},
		{
			name: "not found when list is empty",
			setupMockCS: func(t *testing.T, ctrl *gomock.Controller, wantSearch string) (ocm.ClusterServiceClientSpec, *arohcpv1alpha1.Cluster) {
				mock := ocm.NewMockClusterServiceClientSpec(ctrl)
				mock.EXPECT().
					ListClusters(wantSearch).
					Return(ocm.NewSimpleClusterListIterator(nil, nil))
				return mock, nil
			},
		},
		{
			name: "not found when cs returns cluster with different resource name",
			setupMockCS: func(t *testing.T, ctrl *gomock.Controller, wantSearch string) (ocm.ClusterServiceClientSpec, *arohcpv1alpha1.Cluster) {
				wantSub := strings.ToLower(defaultSub)
				wantRG := strings.ToLower(defaultRG)
				mismatch := azureTestCluster(t, wantSub, wantRG, "other-name", defaultTenant, defaultMRG)
				mock := ocm.NewMockClusterServiceClientSpec(ctrl)
				mock.EXPECT().
					ListClusters(wantSearch).
					Return(ocm.NewSimpleClusterListIterator([]*arohcpv1alpha1.Cluster{mismatch}, nil))
				return mock, nil
			},
		},
		{
			name: "not found when cs returns cluster with different resource group",
			setupMockCS: func(t *testing.T, ctrl *gomock.Controller, wantSearch string) (ocm.ClusterServiceClientSpec, *arohcpv1alpha1.Cluster) {
				wantSub := strings.ToLower(defaultSub)
				wantName := strings.ToLower(defaultResName)
				mismatch := azureTestCluster(t, wantSub, "other-rg", wantName, defaultTenant, defaultMRG)
				mock := ocm.NewMockClusterServiceClientSpec(ctrl)
				mock.EXPECT().
					ListClusters(wantSearch).
					Return(ocm.NewSimpleClusterListIterator([]*arohcpv1alpha1.Cluster{mismatch}, nil))
				return mock, nil
			},
		},
		{
			name: "not found when cs returns cluster with different subscription",
			setupMockCS: func(t *testing.T, ctrl *gomock.Controller, wantSearch string) (ocm.ClusterServiceClientSpec, *arohcpv1alpha1.Cluster) {
				wantRG := strings.ToLower(defaultRG)
				wantName := strings.ToLower(defaultResName)
				mismatch := azureTestCluster(t, "00000000-0000-0000-0000-000000000001", wantRG, wantName, defaultTenant, defaultMRG)
				mock := ocm.NewMockClusterServiceClientSpec(ctrl)
				mock.EXPECT().
					ListClusters(wantSearch).
					Return(ocm.NewSimpleClusterListIterator([]*arohcpv1alpha1.Cluster{mismatch}, nil))
				return mock, nil
			},
		},
		{
			name: "not found when cs returns cluster with different tenant",
			setupMockCS: func(t *testing.T, ctrl *gomock.Controller, wantSearch string) (ocm.ClusterServiceClientSpec, *arohcpv1alpha1.Cluster) {
				wantSub := strings.ToLower(defaultSub)
				wantRG := strings.ToLower(defaultRG)
				wantName := strings.ToLower(defaultResName)
				mismatch := azureTestCluster(t, wantSub, wantRG, wantName, "cccccccc-cccc-cccc-cccc-cccccccccccc", defaultMRG)
				mock := ocm.NewMockClusterServiceClientSpec(ctrl)
				mock.EXPECT().
					ListClusters(wantSearch).
					Return(ocm.NewSimpleClusterListIterator([]*arohcpv1alpha1.Cluster{mismatch}, nil))
				return mock, nil
			},
		},
		{
			name: "not found when cs returns cluster with different managed resource group",
			setupMockCS: func(t *testing.T, ctrl *gomock.Controller, wantSearch string) (ocm.ClusterServiceClientSpec, *arohcpv1alpha1.Cluster) {
				wantSub := strings.ToLower(defaultSub)
				wantRG := strings.ToLower(defaultRG)
				wantName := strings.ToLower(defaultResName)
				mismatch := azureTestCluster(t, wantSub, wantRG, wantName, defaultTenant, "arohcp-other-mrg")
				mock := ocm.NewMockClusterServiceClientSpec(ctrl)
				mock.EXPECT().
					ListClusters(wantSearch).
					Return(ocm.NewSimpleClusterListIterator([]*arohcpv1alpha1.Cluster{mismatch}, nil))
				return mock, nil
			},
		},
		{
			name: "multiple matches error",
			setupMockCS: func(t *testing.T, ctrl *gomock.Controller, wantSearch string) (ocm.ClusterServiceClientSpec, *arohcpv1alpha1.Cluster) {
				wantSub := strings.ToLower(defaultSub)
				wantRG := strings.ToLower(defaultRG)
				wantName := strings.ToLower(defaultResName)
				a := azureTestCluster(t, wantSub, wantRG, wantName, defaultTenant, defaultMRG)
				b := azureTestCluster(t, wantSub, wantRG, wantName, defaultTenant, defaultMRG)
				mock := ocm.NewMockClusterServiceClientSpec(ctrl)
				mock.EXPECT().
					ListClusters(wantSearch).
					Return(ocm.NewSimpleClusterListIterator([]*arohcpv1alpha1.Cluster{a, b}, nil))
				return mock, nil
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sub := defaultSub
			if tt.sub != "" {
				sub = tt.sub
			}
			rg := defaultRG
			if tt.rg != "" {
				rg = tt.rg
			}
			resName := defaultResName
			if tt.resName != "" {
				resName = tt.resName
			}
			tenant := defaultTenant
			if tt.tenant != "" {
				tenant = tt.tenant
			}
			mrg := defaultMRG
			if tt.mrg != "" {
				mrg = tt.mrg
			}
			wantSearch := searchString(sub, rg, resName, tenant, mrg)

			ctrl := gomock.NewController(t)
			mockCS, want := tt.setupMockCS(t, ctrl, wantSearch)

			got, err := ocm.FindClusterByAzureInfo(ctx, mockCS, sub, rg, resName, tenant, mrg)

			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if want != nil {
				require.Same(t, want, got)
			} else {
				require.Nil(t, got)
			}
		})
	}
}

// fakeDeploymentStackDesireLister returns a fixed DeploymentStackDesire (or error)
// for GetForCluster. Other DeploymentStackDesireLister methods are unimplemented and
// panic if called.
type fakeDeploymentStackDesireLister struct {
	azureresourceslisters.DeploymentStackDesireLister
	desire *azureresourcesapi.DeploymentStackDesire
	err    error
}

func (l *fakeDeploymentStackDesireLister) GetForCluster(context.Context, string, string, string, string) (*azureresourcesapi.DeploymentStackDesire, error) {
	return l.desire, l.err
}

func TestCreatePreconditionMockFPARoleAssignmentsCreated(t *testing.T) {
	const mockFPAPrincipalID = "mock-fpa"
	const ownerRoleDefinitionResourceID = "/providers/Microsoft.Authorization/roleDefinitions/8e3af657-a8ff-443c-a75c-2fe8c4bcb635"

	reserved := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID + "/resourceGroups/" + testManagedResourceGroup + "/providers/Microsoft.Authorization/roleAssignments/22222222-2222-2222-2222-222222222222"))

	// configuredDesire reports reserved as managed under the currently published,
	// successfully applied spec, so MockFPARoleAssignmentsConfigured returns true.
	configuredDesire := func(t *testing.T) *azureresourcesapi.DeploymentStackDesire {
		t.Helper()
		d := &azureresourcesapi.DeploymentStackDesire{
			Spec: azureresourcesapi.DeploymentStackDesireSpec{Action: azureresourcesapi.DeploymentStackDesireActionTypeApply},
			Status: azureresourcesapi.DeploymentStackDesireStatus{
				Stack: &armdeploymentstacks.DeploymentStack{
					Properties: &armdeploymentstacks.DeploymentStackProperties{
						Resources: []*armdeploymentstacks.ManagedResourceReference{
							{ID: ptr.To(reserved.String()), Status: ptr.To(armdeploymentstacks.ResourceStatusModeManaged)},
						},
					},
				},
			},
		}
		hash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(d.Spec)
		require.NoError(t, err)
		d.Status.ObservedSpecHash = hash
		d.Status.Conditions = []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue}}
		return d
	}

	spcWithReservedKey := &coreapi.ServiceProviderCluster{
		Status: coreapi.ServiceProviderClusterStatus{
			MockFirstPartyApplicationRoleAssignmentsOverManagedResourceGroup: map[coreapi.RoleAssignmentKey]*coreapi.MockFPARoleAssignmentStatus{
				{PrincipalID: mockFPAPrincipalID, RoleDefinitionResourceID: ownerRoleDefinitionResourceID}: {ReservedAzureResourceID: reserved},
			},
		},
	}

	tests := []struct {
		name      string
		enabled   bool
		lister    *fakeDeploymentStackDesireLister
		spc       *coreapi.ServiceProviderCluster
		wantReady bool
		wantErr   bool
	}{
		{
			name:      "disabled short-circuits to ready without consulting the lister",
			enabled:   false,
			lister:    nil, // must not be dereferenced
			spc:       &coreapi.ServiceProviderCluster{},
			wantReady: true,
		},
		{
			name:      "enabled and desire not yet published waits",
			enabled:   true,
			lister:    &fakeDeploymentStackDesireLister{err: cosmosstorageutils.NewNotFoundError()},
			spc:       spcWithReservedKey,
			wantReady: false,
		},
		{
			name:      "enabled and grant not yet live waits",
			enabled:   true,
			lister:    &fakeDeploymentStackDesireLister{desire: configuredDesire(t)},
			spc:       &coreapi.ServiceProviderCluster{}, // empty map: intent not recorded yet
			wantReady: false,
		},
		{
			name:      "enabled and grant live is ready",
			enabled:   true,
			lister:    &fakeDeploymentStackDesireLister{desire: configuredDesire(t)},
			spc:       spcWithReservedKey,
			wantReady: true,
		},
		{
			name:    "enabled and lister error is surfaced",
			enabled: true,
			lister:  &fakeDeploymentStackDesireLister{err: fmt.Errorf("boom")},
			spc:     spcWithReservedKey,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
			syncer := &clusterClusterServiceCreateSyncer{
				mockFirstPartyApplicationRoleAssignmentsEnabled: tt.enabled,
			}
			if tt.lister != nil {
				syncer.deploymentStackDesireLister = tt.lister
			}
			key := controllerutils.HCPClusterKey{
				SubscriptionID:    testSubscriptionID,
				ResourceGroupName: testResourceGroupName,
				HCPClusterName:    testClusterName,
			}

			ready, err := syncer.createPreconditionMockFPARoleAssignmentsCreated(ctx, key, tt.spc)

			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantReady, ready)
		})
	}
}
