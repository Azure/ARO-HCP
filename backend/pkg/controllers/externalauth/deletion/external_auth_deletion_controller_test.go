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

package deletion

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/kubeappliercosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestExternalAuthDeletionController_SyncOnce(t *testing.T) {
	fixedNow := time.Now().UTC().Truncate(time.Second)
	readyToDeleteExternalAuthOptsFunc := func(ea *coreapi.ExternalAuth) {
		ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-time.Hour)}
		ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-30 * time.Minute)}
		ea.ServiceProviderProperties.ClusterServiceID = nil
	}

	verifyExternalAuthStillExists := func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
		t.Helper()
		_, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).
			ExternalAuth(testClusterName).Get(ctx, testExternalAuthName)
		require.NoError(t, err, "expected external auth to still exist in Cosmos")
	}

	verifyExternalAuthDeleted := func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
		t.Helper()
		_, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).
			ExternalAuth(testClusterName).Get(ctx, testExternalAuthName)
		assert.True(t, cosmosstorageutils.IsNotFoundError(err), "expected external auth to be deleted from Cosmos")
	}

	managementClusterResourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default"))
	newTestSPCWithManagementCluster := func(mcResourceID *azcorearm.ResourceID) *coreapi.ServiceProviderCluster {
		spcResourceID := metadataapi.Must(azcorearm.ParseResourceID(
			coreapihelpers.ToServiceProviderClusterResourceIDString(testSubscriptionID, testResourceGroupName, testClusterName)))
		return &coreapi.ServiceProviderCluster{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   spcResourceID,
				PartitionKey: strings.ToLower(spcResourceID.SubscriptionID),
			},
			Status: coreapi.ServiceProviderClusterStatus{
				ManagementClusterResourceID: mcResourceID,
			},
		}
	}
	newTestExternalAuthScopedDesire := func(apply bool, name string) any {
		if apply {
			resourceID := metadataapi.Must(azcorearm.ParseResourceID(
				kubeapplierapihelpers.ToExternalAuthScopedApplyDesireResourceIDString(
					testSubscriptionID, testResourceGroupName, testClusterName, testExternalAuthName, name)))
			return &kubeapplierapi.ApplyDesire{
				CosmosMetadata: coreapi.CosmosMetadata{
					ResourceID:   resourceID,
					PartitionKey: strings.ToLower(managementClusterResourceID.String()),
				},
				Spec: kubeapplierapi.ApplyDesireSpec{ManagementCluster: managementClusterResourceID},
			}
		}
		resourceID := metadataapi.Must(azcorearm.ParseResourceID(
			kubeapplierapihelpers.ToExternalAuthScopedReadDesireResourceIDString(
				testSubscriptionID, testResourceGroupName, testClusterName, testExternalAuthName, name)))
		return &kubeapplierapi.ReadDesire{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   resourceID,
				PartitionKey: strings.ToLower(managementClusterResourceID.String()),
			},
			Spec: kubeapplierapi.ReadDesireSpec{ManagementCluster: managementClusterResourceID},
		}
	}

	testCases := []struct {
		name                    string
		existingExternalAuth    *coreapi.ExternalAuth
		childResources          []any
		serviceProviderClusters []*coreapi.ServiceProviderCluster
		kubeApplierDesires      []any
		wantErr                 bool
		verifyDB                func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient)
	}{
		{
			name:                 "no DeletionTimestamp -- no-op",
			existingExternalAuth: newTestExternalAuth(t, nil),
			verifyDB:             verifyExternalAuthStillExists,
		},
		{
			name: "DeletionTimestamp set but ClusterServiceDeletionTimestamp not -- no-op",
			existingExternalAuth: newTestExternalAuth(t, func(ea *coreapi.ExternalAuth) {
				ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-time.Hour)}
			}),
			verifyDB: verifyExternalAuthStillExists,
		},
		{
			name: "ClusterServiceID still set -- no-op",
			existingExternalAuth: newTestExternalAuth(t, func(ea *coreapi.ExternalAuth) {
				ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-time.Hour)}
				ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-30 * time.Minute)}
			}),
			verifyDB: verifyExternalAuthStillExists,
		},
		{
			name:                 "all conditions met, no children -- deletes external auth from Cosmos",
			existingExternalAuth: newTestExternalAuth(t, readyToDeleteExternalAuthOptsFunc),
			verifyDB:             verifyExternalAuthDeleted,
		},
		{
			name:                 "all conditions met, only controller children -- deletes external auth",
			existingExternalAuth: newTestExternalAuth(t, readyToDeleteExternalAuthOptsFunc),
			childResources:       []any{newTestExternalAuthController(t, "test-controller")},
			verifyDB:             verifyExternalAuthDeleted,
		},
		{
			name:                 "external auth not found -- no-op",
			existingExternalAuth: nil,
		},
		{
			name:                    "external-auth-scoped apply and read desires remain -- external auth is kept",
			existingExternalAuth:    newTestExternalAuth(t, readyToDeleteExternalAuthOptsFunc),
			serviceProviderClusters: []*coreapi.ServiceProviderCluster{newTestSPCWithManagementCluster(managementClusterResourceID)},
			kubeApplierDesires: []any{
				newTestExternalAuthScopedDesire(true, "apply-external-auth"),
				newTestExternalAuthScopedDesire(false, "read-external-auth"),
			},
			verifyDB: verifyExternalAuthStillExists,
		},
		{
			name:                    "only an external-auth-scoped apply desire remains -- external auth is kept",
			existingExternalAuth:    newTestExternalAuth(t, readyToDeleteExternalAuthOptsFunc),
			serviceProviderClusters: []*coreapi.ServiceProviderCluster{newTestSPCWithManagementCluster(managementClusterResourceID)},
			kubeApplierDesires: []any{
				newTestExternalAuthScopedDesire(true, "apply-external-auth"),
			},
			verifyDB: verifyExternalAuthStillExists,
		},
		{
			name:                    "only an external-auth-scoped read desire remains -- external auth is kept",
			existingExternalAuth:    newTestExternalAuth(t, readyToDeleteExternalAuthOptsFunc),
			serviceProviderClusters: []*coreapi.ServiceProviderCluster{newTestSPCWithManagementCluster(managementClusterResourceID)},
			kubeApplierDesires: []any{
				newTestExternalAuthScopedDesire(false, "read-external-auth"),
			},
			verifyDB: verifyExternalAuthStillExists,
		},
		{
			name:                    "service provider cluster is placed and no external-auth-scoped desires remain -- deletes external auth",
			existingExternalAuth:    newTestExternalAuth(t, readyToDeleteExternalAuthOptsFunc),
			serviceProviderClusters: []*coreapi.ServiceProviderCluster{newTestSPCWithManagementCluster(managementClusterResourceID)},
			verifyDB:                verifyExternalAuthDeleted,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

			resources := []any{}
			if tc.existingExternalAuth != nil {
				resources = append(resources, tc.existingExternalAuth)
			}
			resources = append(resources, tc.childResources...)
			mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, resources)
			require.NoError(t, err)

			externalAuthsForLister := []*coreapi.ExternalAuth{}
			if tc.existingExternalAuth != nil {
				externalAuthsForLister = append(externalAuthsForLister, tc.existingExternalAuth)
			}

			mockKubeApplierDBClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
			mockKubeApplierClient, err := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClientWithResources(ctx, tc.kubeApplierDesires)
			require.NoError(t, err)
			mockKubeApplierDBClients.Register(managementClusterResourceID, mockKubeApplierClient)

			syncer := &externalAuthDeletionController{
				externalAuthLister:           &corelistertesting.SliceExternalAuthLister{ExternalAuths: externalAuthsForLister},
				serviceProviderClusterLister: &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: tc.serviceProviderClusters},
				resourcesDBClient:            mockResourcesDBClient,
				kubeApplierDBClients:         mockKubeApplierDBClients,
			}

			key := controllerutils.HCPExternalAuthKey{
				SubscriptionID:      testSubscriptionID,
				ResourceGroupName:   testResourceGroupName,
				HCPClusterName:      testClusterName,
				HCPExternalAuthName: testExternalAuthName,
			}

			err = syncer.SyncOnce(ctx, key)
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
