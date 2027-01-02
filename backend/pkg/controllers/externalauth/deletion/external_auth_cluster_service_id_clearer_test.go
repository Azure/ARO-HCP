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
	"errors"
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
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestExternalAuthClusterServiceIDClearer_SyncOnce(t *testing.T) {
	fixedNow := time.Now().UTC().Truncate(time.Second)
	withDeletionStampsExternalAuthOptsFunc := func(ea *coreapi.ExternalAuth) {
		ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-time.Hour)}
		ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-30 * time.Minute)}
	}
	withAcceptedCSDeleteExternalAuthOptsFunc := func(ea *coreapi.ExternalAuth) {
		withDeletionStampsExternalAuthOptsFunc(ea)
		ea.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted = ptr.To(true)
	}
	withRecentAcceptedCSDeleteExternalAuthOptsFunc := func(ea *coreapi.ExternalAuth) {
		ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-time.Minute)}
		ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-time.Second)}
		ea.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted = ptr.To(true)
	}
	withRejectedCSDeleteExternalAuthOptsFunc := func(ea *coreapi.ExternalAuth) {
		withDeletionStampsExternalAuthOptsFunc(ea)
		ea.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted = ptr.To(false)
	}
	expectGetCS := func(mock *ocm.MockClusterServiceClientSpec, ea *arohcpv1alpha1.ExternalAuth, err error) {
		mock.EXPECT().
			GetExternalAuth(gomock.Any(), metadataapi.Must(metadataapi.NewInternalID(testExternalAuthCSIDStr))).
			Return(ea, err)
	}

	verifyClusterServiceIDUnchanged := func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
		t.Helper()
		stored, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).
			ExternalAuth(testClusterName).Get(ctx, testExternalAuthName)
		require.NoError(t, err)
		require.NotNil(t, stored.ServiceProviderProperties.ClusterServiceID, "ClusterServiceID should not be nil")
		assert.Equal(t, testExternalAuthCSIDStr, stored.ServiceProviderProperties.ClusterServiceID.String(),
			"ClusterServiceID should be unchanged")
	}
	verifyClusterServiceIDCleared := func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
		t.Helper()
		stored, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).
			ExternalAuth(testClusterName).Get(ctx, testExternalAuthName)
		require.NoError(t, err)
		assert.Nil(t, stored.ServiceProviderProperties.ClusterServiceID, "expected ClusterServiceID to be cleared")
	}
	verifyDeletionTimestampClearedForRedispatch := func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
		t.Helper()
		stored, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).
			ExternalAuth(testClusterName).Get(ctx, testExternalAuthName)
		require.NoError(t, err)
		require.NotNil(t, stored.ServiceProviderProperties.ClusterServiceID, "ClusterServiceID must remain until CS 404")
		assert.Equal(t, testExternalAuthCSIDStr, stored.ServiceProviderProperties.ClusterServiceID.String())
		assert.Nil(t, stored.ServiceProviderProperties.ClusterServiceDeletionTimestamp,
			"ClusterServiceDeletionTimestamp must be cleared so dispatch resends DELETE")
		assert.Nil(t, stored.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted,
			"accepted flag must be cleared with ClusterServiceDeletionTimestamp")
	}
	verifyReadyPastDeadlineNoRedispatch := func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
		t.Helper()
		stored, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).
			ExternalAuth(testClusterName).Get(ctx, testExternalAuthName)
		require.NoError(t, err)
		require.NotNil(t, stored.ServiceProviderProperties.ClusterServiceID)
		require.NotNil(t, stored.ServiceProviderProperties.ClusterServiceDeletionTimestamp,
			"ClusterServiceDeletionTimestamp must remain so dispatch does not resend after deadline")
	}

	testCases := []struct {
		name                 string
		existingExternalAuth *coreapi.ExternalAuth
		setupMockCSClient    func(mock *ocm.MockClusterServiceClientSpec)
		wantErr              bool
		wantErrContain       string
		verifyDB             func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient)
	}{
		{
			name:                 "no DeletionTimestamp -- no-op",
			existingExternalAuth: newTestExternalAuth(t, nil),
			verifyDB:             verifyClusterServiceIDUnchanged,
		},
		{
			name: "DeletionTimestamp set but ClusterServiceDeletionTimestamp not yet -- no-op",
			existingExternalAuth: newTestExternalAuth(t, func(ea *coreapi.ExternalAuth) {
				ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-time.Hour)}
			}),
			verifyDB: verifyClusterServiceIDUnchanged,
		},
		{
			name: "ClusterServiceID already cleared -- no-op",
			existingExternalAuth: newTestExternalAuth(t, func(ea *coreapi.ExternalAuth) {
				withDeletionStampsExternalAuthOptsFunc(ea)
				ea.ServiceProviderProperties.ClusterServiceID = nil
			}),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				stored, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).
					ExternalAuth(testClusterName).Get(ctx, testExternalAuthName)
				require.NoError(t, err)
				assert.Nil(t, stored.ServiceProviderProperties.ClusterServiceID, "ClusterServiceID should remain nil")
			},
		},
		{
			name: "CS returns uninstalling -- wait",
			existingExternalAuth: newTestExternalAuth(t, func(ea *coreapi.ExternalAuth) {
				withDeletionStampsExternalAuthOptsFunc(ea)
			}),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				expectGetCS(mock, newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateUninstalling)), nil)
			},
			verifyDB: verifyClusterServiceIDUnchanged,
		},
		{
			name: "CS returns Ready within grace after accepted delete -- wait",
			existingExternalAuth: newTestExternalAuth(t, func(ea *coreapi.ExternalAuth) {
				withRecentAcceptedCSDeleteExternalAuthOptsFunc(ea)
			}),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				expectGetCS(mock, newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateReady)), nil)
			},
			verifyDB: verifyClusterServiceIDUnchanged,
		},
		{
			name: "CS returns Ready after accepted delete and grace period -- clear ClusterServiceDeletionTimestamp for redispatch",
			existingExternalAuth: newTestExternalAuth(t, func(ea *coreapi.ExternalAuth) {
				withAcceptedCSDeleteExternalAuthOptsFunc(ea)
			}),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				expectGetCS(mock, newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateReady)), nil)
			},
			verifyDB: verifyDeletionTimestampClearedForRedispatch,
		},
		{
			name: "CS returns Ready after parent-cluster uninstall dispatch -- wait",
			existingExternalAuth: newTestExternalAuth(t, func(ea *coreapi.ExternalAuth) {
				withRejectedCSDeleteExternalAuthOptsFunc(ea)
			}),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				expectGetCS(mock, newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateReady)), nil)
			},
			verifyDB: verifyClusterServiceIDUnchanged,
		},
		{
			name: "CS returns Ready after pre-change dispatch and grace period -- clear ClusterServiceDeletionTimestamp for redispatch",
			existingExternalAuth: newTestExternalAuth(t, func(ea *coreapi.ExternalAuth) {
				withDeletionStampsExternalAuthOptsFunc(ea)
			}),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				expectGetCS(mock, newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateReady)), nil)
			},
			verifyDB: verifyDeletionTimestampClearedForRedispatch,
		},
		{
			name: "CS returns Ready after grace past delete deadline -- keep ClusterServiceDeletionTimestamp",
			existingExternalAuth: newTestExternalAuth(t, func(ea *coreapi.ExternalAuth) {
				withAcceptedCSDeleteExternalAuthOptsFunc(ea)
				ea.ServiceProviderProperties.DeleteOperationCompletionDeadline = &metav1.Time{Time: fixedNow.Add(-time.Minute)}
			}),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				expectGetCS(mock, newCSExternalAuthWithState(t, string(operationbase.ExternalAuthStateReady)), nil)
			},
			verifyDB: verifyReadyPastDeadlineNoRedispatch,
		},
		{
			name: "CS returns 404 -- clear ClusterServiceID",
			existingExternalAuth: newTestExternalAuth(t, func(ea *coreapi.ExternalAuth) {
				withDeletionStampsExternalAuthOptsFunc(ea)
			}),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				expectGetCS(mock, nil, fakeOCMNotFoundError())
			},
			verifyDB: verifyClusterServiceIDCleared,
		},
		{
			name: "CS returns one of the not handled errors -- propagated, no clear",
			existingExternalAuth: newTestExternalAuth(t, func(ea *coreapi.ExternalAuth) {
				withDeletionStampsExternalAuthOptsFunc(ea)
			}),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				expectGetCS(mock, nil, errors.New("boom"))
			},
			wantErr:        true,
			wantErrContain: "failed to get cluster-service ExternalAuth",
		},
		{
			name: "external auth not found",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
			ctrl := gomock.NewController(t)

			resources := []any{}
			if tc.existingExternalAuth != nil {
				resources = append(resources, tc.existingExternalAuth)
			}
			mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, resources)
			require.NoError(t, err)

			mockCSClient := ocm.NewMockClusterServiceClientSpec(ctrl)
			if tc.setupMockCSClient != nil {
				tc.setupMockCSClient(mockCSClient)
			}

			externalAuthsForLister := []*coreapi.ExternalAuth{}
			if tc.existingExternalAuth != nil {
				externalAuthsForLister = append(externalAuthsForLister, tc.existingExternalAuth)
			}

			syncer := &externalAuthClusterServiceIDClearer{
				clock:                clocktesting.NewFakePassiveClock(fixedNow),
				externalAuthLister:   &corelistertesting.SliceExternalAuthLister{ExternalAuths: externalAuthsForLister},
				resourcesDBClient:    mockResourcesDBClient,
				clusterServiceClient: mockCSClient,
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
				if len(tc.wantErrContain) > 0 {
					require.ErrorContains(t, err, tc.wantErrContain)
				}
				return
			}
			require.NoError(t, err)

			if tc.verifyDB != nil {
				tc.verifyDB(t, ctx, mockResourcesDBClient)
			}
		})
	}
}

func newCSExternalAuthWithState(t *testing.T, state string) *arohcpv1alpha1.ExternalAuth {
	t.Helper()
	ea, err := arohcpv1alpha1.NewExternalAuth().
		ID(testExternalAuthName).
		Status(arohcpv1alpha1.NewExternalAuthStatus().
			State(arohcpv1alpha1.NewExternalAuthState().Value(state))).
		Build()
	require.NoError(t, err)
	return ea
}
