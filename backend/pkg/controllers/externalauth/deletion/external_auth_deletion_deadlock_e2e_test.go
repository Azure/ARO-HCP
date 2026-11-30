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
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	arohcpv1alpha1 "github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// TestARO28935ExternalAuthDeletionPaths_EndToEnd walks clearer → Cosmos deleter
// for every acceptance / deadlock path that must not leave ARM delete hung:
//
//  AC1: CS 404 → clear ClusterServiceID → Cosmos document deleted
//  AC2: CS Ready past grace after accepted DELETE → clear → Cosmos deleted
//  grace: Ready inside the 2m window → ID kept, Cosmos not deleted yet
//  rejected: parent-cluster uninstall stamped delete-not-accepted → wait for 404
func TestARO28935ExternalAuthDeletionPaths_EndToEnd(t *testing.T) {
	fixedNow := time.Date(2026, time.August, 6, 13, 50, 0, 0, time.UTC)

	type csResponse struct {
		ea  *arohcpv1alpha1.ExternalAuth
		err error
	}

	testCases := []struct {
		name                  string
		mutateEA              func(*coreapi.ExternalAuth)
		cs                    csResponse
		wantClusterServiceID  bool
		wantCosmosDeleted     bool
		wantDeletionNeedsWork bool
	}{
		{
			name: "AC1: CS 404 clears ClusterServiceID and Cosmos document is deleted",
			mutateEA: func(ea *coreapi.ExternalAuth) {
				ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-30 * time.Minute)}
				ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-29 * time.Minute)}
				ea.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted = ptr.To(true)
				ea.Properties.ProvisioningState = coreapi.ProvisioningStateDeleting
			},
			cs:                    csResponse{err: fakeOCMNotFoundError()},
			wantClusterServiceID:  false,
			wantCosmosDeleted:     true,
			wantDeletionNeedsWork: true,
		},
		{
			name: "AC2: Ready past grace after accepted delete clears ClusterServiceID and Cosmos document is deleted",
			mutateEA: func(ea *coreapi.ExternalAuth) {
				ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-30 * time.Minute)}
				ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-29 * time.Minute)}
				ea.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted = ptr.To(true)
				ea.Properties.ProvisioningState = coreapi.ProvisioningStateDeleting
			},
			cs:                    csResponse{ea: newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateReady))},
			wantClusterServiceID:  false,
			wantCosmosDeleted:     true,
			wantDeletionNeedsWork: true,
		},
		{
			name: "AC2 pre-field: Ready past grace with nil accepted flag clears ClusterServiceID and Cosmos document is deleted",
			mutateEA: func(ea *coreapi.ExternalAuth) {
				ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-30 * time.Minute)}
				ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-29 * time.Minute)}
				ea.Properties.ProvisioningState = coreapi.ProvisioningStateDeleting
			},
			cs:                    csResponse{ea: newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateReady))},
			wantClusterServiceID:  false,
			wantCosmosDeleted:     true,
			wantDeletionNeedsWork: true,
		},
		{
			name: "Ready within grace after accepted delete keeps ClusterServiceID and Cosmos document",
			mutateEA: func(ea *coreapi.ExternalAuth) {
				ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-time.Minute)}
				ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-time.Second)}
				ea.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted = ptr.To(true)
				ea.Properties.ProvisioningState = coreapi.ProvisioningStateDeleting
			},
			cs:                    csResponse{ea: newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateReady))},
			wantClusterServiceID:  true,
			wantCosmosDeleted:     false,
			wantDeletionNeedsWork: false,
		},
		{
			name: "Ready after parent-cluster uninstall (delete not accepted) keeps ClusterServiceID and Cosmos document",
			mutateEA: func(ea *coreapi.ExternalAuth) {
				ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-30 * time.Minute)}
				ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-29 * time.Minute)}
				ea.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted = ptr.To(false)
				ea.Properties.ProvisioningState = coreapi.ProvisioningStateDeleting
			},
			cs:                    csResponse{ea: newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateReady))},
			wantClusterServiceID:  true,
			wantCosmosDeleted:     false,
			wantDeletionNeedsWork: false,
		},
		{
			name: "CS uninstalling keeps ClusterServiceID and Cosmos document",
			mutateEA: func(ea *coreapi.ExternalAuth) {
				ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-30 * time.Minute)}
				ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-29 * time.Minute)}
				ea.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted = ptr.To(true)
				ea.Properties.ProvisioningState = coreapi.ProvisioningStateDeleting
			},
			cs:                    csResponse{ea: newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateUninstalling))},
			wantClusterServiceID:  true,
			wantCosmosDeleted:     false,
			wantDeletionNeedsWork: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
			ctrl := gomock.NewController(t)

			ea := newTestExternalAuth(t, tc.mutateEA)
			db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{ea})
			require.NoError(t, err)

			key := controllerutils.HCPExternalAuthKey{
				SubscriptionID:      testSubscriptionID,
				ResourceGroupName:   testResourceGroupName,
				HCPClusterName:      testClusterName,
				HCPExternalAuthName: testExternalAuthName,
			}

			stored, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).
				ExternalAuth(testClusterName).Get(ctx, testExternalAuthName)
			require.NoError(t, err)
			require.NotNil(t, stored.ServiceProviderProperties.ClusterServiceID)
			assert.False(t, (&externalAuthDeletionController{}).NeedsWork(stored),
				"deletion controller must not delete while ClusterServiceID is set")

			mockCS := ocm.NewMockClusterServiceClientSpec(ctrl)
			mockCS.EXPECT().
				GetExternalAuth(gomock.Any(), metadataapi.Must(metadataapi.NewInternalID(testExternalAuthCSIDStr))).
				Return(tc.cs.ea, tc.cs.err)

			clearer := &externalAuthClusterServiceIDClearer{
				clock:                clocktesting.NewFakePassiveClock(fixedNow),
				externalAuthLister:   &corelistertesting.SliceExternalAuthLister{ExternalAuths: []*coreapi.ExternalAuth{ea}},
				resourcesDBClient:    db,
				clusterServiceClient: mockCS,
			}
			require.NoError(t, clearer.SyncOnce(ctx, key))

			afterClear, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).
				ExternalAuth(testClusterName).Get(ctx, testExternalAuthName)
			require.NoError(t, err)
			if tc.wantClusterServiceID {
				require.NotNil(t, afterClear.ServiceProviderProperties.ClusterServiceID,
					"ClusterServiceID must remain set until clearer decides to unblock deletion")
				assert.Equal(t, testExternalAuthCSIDStr, afterClear.ServiceProviderProperties.ClusterServiceID.String())
			} else {
				assert.Nil(t, afterClear.ServiceProviderProperties.ClusterServiceID,
					"ClusterServiceID must be cleared so ExternalAuthDeletionController can delete Cosmos")
			}

			assert.Equal(t, tc.wantDeletionNeedsWork, (&externalAuthDeletionController{}).NeedsWork(afterClear),
				"deletion controller NeedsWork mismatch after clearer")

			deleter := &externalAuthDeletionController{
				externalAuthLister: &corelistertesting.SliceExternalAuthLister{ExternalAuths: []*coreapi.ExternalAuth{afterClear}},
				resourcesDBClient:  db,
			}
			require.NoError(t, deleter.SyncOnce(ctx, key))

			_, err = db.HCPClusters(testSubscriptionID, testResourceGroupName).
				ExternalAuth(testClusterName).Get(ctx, testExternalAuthName)
			if tc.wantCosmosDeleted {
				assert.True(t, cosmosstorageutils.IsNotFoundError(err),
					"Cosmos ExternalAuth document must be gone so OperationExternalAuthDelete can Succeed")
			} else {
				require.NoError(t, err, "Cosmos ExternalAuth document must remain until ClusterServiceID is cleared")
			}
		})
	}
}
