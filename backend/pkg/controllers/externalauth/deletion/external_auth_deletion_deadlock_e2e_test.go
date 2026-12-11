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

// TestARO28935ExternalAuthDeletionPaths_EndToEnd checks clearer → Cosmos deleter
// chaining for Option 2. Ready-branch variants live in the clearer unit tests;
// this covers the cross-controller outcomes that matter:
//
//	AC1: CS 404 → clear ID → Cosmos deleted
//	Ready past grace → clear dispatch stamp (keep ID; deleter idle)
//	Ready past delete deadline → keep stamp (stop redispatches; deleter idle)
func TestARO28935ExternalAuthDeletionPaths_EndToEnd(t *testing.T) {
	fixedNow := time.Date(2026, time.August, 6, 13, 50, 0, 0, time.UTC)
	csID := metadataapi.Must(metadataapi.NewInternalID(testExternalAuthCSIDStr))

	withDeletingPastGrace := func(ea *coreapi.ExternalAuth) {
		ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-30 * time.Minute)}
		ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-29 * time.Minute)}
		ea.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted = ptr.To(true)
		ea.Properties.ProvisioningState = coreapi.ProvisioningStateDeleting
	}

	testCases := []struct {
		name                         string
		mutateEA                     func(*coreapi.ExternalAuth)
		setupMockCS                  func(mock *ocm.MockClusterServiceClientSpec)
		wantClusterServiceID         bool
		wantClusterServiceDeletionTs bool
		wantCosmosDeleted            bool
		wantDeletionNeedsWork        bool
	}{
		{
			name:     "AC1: CS 404 clears ClusterServiceID and Cosmos document is deleted",
			mutateEA: withDeletingPastGrace,
			setupMockCS: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().GetExternalAuth(gomock.Any(), csID).Return(nil, fakeOCMNotFoundError())
			},
			wantClusterServiceID:         false,
			wantClusterServiceDeletionTs: true,
			wantCosmosDeleted:            true,
			wantDeletionNeedsWork:        true,
		},
		{
			name:     "Ready past grace clears ClusterServiceDeletionTimestamp for dispatch redispatch",
			mutateEA: withDeletingPastGrace,
			setupMockCS: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().GetExternalAuth(gomock.Any(), csID).
					Return(newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateReady)), nil)
			},
			wantClusterServiceID:         true,
			wantClusterServiceDeletionTs: false,
			wantCosmosDeleted:            false,
			wantDeletionNeedsWork:        false,
		},
		{
			name: "Ready past grace past delete deadline keeps ClusterServiceDeletionTimestamp",
			mutateEA: func(ea *coreapi.ExternalAuth) {
				withDeletingPastGrace(ea)
				ea.ServiceProviderProperties.DeleteOperationCompletionDeadline = &metav1.Time{Time: fixedNow.Add(-time.Minute)}
			},
			setupMockCS: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().GetExternalAuth(gomock.Any(), csID).
					Return(newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateReady)), nil)
			},
			wantClusterServiceID:         true,
			wantClusterServiceDeletionTs: true,
			wantCosmosDeleted:            false,
			wantDeletionNeedsWork:        false,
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
			tc.setupMockCS(mockCS)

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
				require.NotNil(t, afterClear.ServiceProviderProperties.ClusterServiceID)
				assert.Equal(t, testExternalAuthCSIDStr, afterClear.ServiceProviderProperties.ClusterServiceID.String())
			} else {
				assert.Nil(t, afterClear.ServiceProviderProperties.ClusterServiceID)
			}
			if tc.wantClusterServiceDeletionTs {
				require.NotNil(t, afterClear.ServiceProviderProperties.ClusterServiceDeletionTimestamp)
			} else {
				assert.Nil(t, afterClear.ServiceProviderProperties.ClusterServiceDeletionTimestamp)
				assert.Nil(t, afterClear.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted)
			}

			assert.Equal(t, tc.wantDeletionNeedsWork, (&externalAuthDeletionController{}).NeedsWork(afterClear))

			deleter := &externalAuthDeletionController{
				externalAuthLister: &corelistertesting.SliceExternalAuthLister{ExternalAuths: []*coreapi.ExternalAuth{afterClear}},
				resourcesDBClient:  db,
			}
			require.NoError(t, deleter.SyncOnce(ctx, key))

			_, err = db.HCPClusters(testSubscriptionID, testResourceGroupName).
				ExternalAuth(testClusterName).Get(ctx, testExternalAuthName)
			if tc.wantCosmosDeleted {
				require.True(t, cosmosstorageutils.IsNotFoundError(err), "expected Cosmos ExternalAuth deleted")
			} else {
				require.NoError(t, err, "Cosmos ExternalAuth must remain")
			}
		})
	}
}
