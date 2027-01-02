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
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilsclock "k8s.io/utils/clock"

	arohcpv1alpha1 "github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1"
	ocmerrors "github.com/openshift-online/ocm-sdk-go/errors"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	operationtesting "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils/operationtesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestOperationExternalAuthDelete_SynchronizeOperation(t *testing.T) {
	fixture := operationtesting.NewExternalAuthTestFixture()

	externalAuthPassingExtraReconcileGate := func() *coreapi.ExternalAuth {
		now := time.Now()
		ea := fixture.NewExternalAuth()
		ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: now}
		ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: now}
		return ea
	}

	testCases := []struct {
		name                 string
		existingExternalAuth *coreapi.ExternalAuth
		wantErr              bool
		verifyDB             func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient)
		setupCSMock          func(ctrl *gomock.Controller, fixture *operationtesting.ExternalAuthTestFixture) ocm.ClusterServiceClientSpec
	}{
		{
			name: "external auth document gone completes operation",
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateSucceeded, op.Status)
			},
		},
		{
			name: "shouldReconcile gate not passed skips cluster service",
			existingExternalAuth: func() *coreapi.ExternalAuth {
				ea := fixture.NewExternalAuth()
				ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				return ea
			}(),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
			},
		},
		{
			name: "shouldReconcile gate not passed when ClusterServiceID is nil",
			existingExternalAuth: func() *coreapi.ExternalAuth {
				ea := fixture.NewExternalAuth()
				ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: time.Now()}
				ea.ServiceProviderProperties.ClusterServiceID = nil
				return ea
			}(),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
			},
		},
		{
			name:                 "extra reconcile gate passed and CS ready waits without updating operation",
			existingExternalAuth: externalAuthPassingExtraReconcileGate(),
			setupCSMock: func(ctrl *gomock.Controller, fixture *operationtesting.ExternalAuthTestFixture) ocm.ClusterServiceClientSpec {
				mockCSClient := ocm.NewMockClusterServiceClientSpec(ctrl)
				csEA, _ := arohcpv1alpha1.NewExternalAuth().
					ID(operationtesting.TestExternalAuthIDStr).
					Status(arohcpv1alpha1.NewExternalAuthStatus().
						State(arohcpv1alpha1.NewExternalAuthState().
							Value(string(operationbase.ExternalAuthStateReady)))).
					Build()
				mockCSClient.EXPECT().
					GetExternalAuth(gomock.Any(), fixture.ExternalAuthInternalID).
					Return(csEA, nil)
				return mockCSClient
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
			},
		},
		{
			name:                 "extra reconcile gate passed and CS uninstalling updates operation to deleting",
			existingExternalAuth: externalAuthPassingExtraReconcileGate(),
			setupCSMock: func(ctrl *gomock.Controller, fixture *operationtesting.ExternalAuthTestFixture) ocm.ClusterServiceClientSpec {
				mockCSClient := ocm.NewMockClusterServiceClientSpec(ctrl)
				csEA, _ := arohcpv1alpha1.NewExternalAuth().
					ID(operationtesting.TestExternalAuthIDStr).
					Status(arohcpv1alpha1.NewExternalAuthStatus().
						State(arohcpv1alpha1.NewExternalAuthState().
							Value(string(operationbase.ExternalAuthStateUninstalling)))).
					Build()
				mockCSClient.EXPECT().
					GetExternalAuth(gomock.Any(), fixture.ExternalAuthInternalID).
					Return(csEA, nil)
				return mockCSClient
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateDeleting, op.Status)
			},
		},
		{
			name:                 "extra reconcile gate passed and CS error marks operation failed",
			existingExternalAuth: externalAuthPassingExtraReconcileGate(),
			setupCSMock: func(ctrl *gomock.Controller, fixture *operationtesting.ExternalAuthTestFixture) ocm.ClusterServiceClientSpec {
				mockCSClient := ocm.NewMockClusterServiceClientSpec(ctrl)
				csEA, _ := arohcpv1alpha1.NewExternalAuth().
					ID(operationtesting.TestExternalAuthIDStr).
					Status(arohcpv1alpha1.NewExternalAuthStatus().
						State(arohcpv1alpha1.NewExternalAuthState().
							Value(string(operationbase.ExternalAuthStateError))).
						Message("something went wrong")).
					Build()
				mockCSClient.EXPECT().
					GetExternalAuth(gomock.Any(), fixture.ExternalAuthInternalID).
					Return(csEA, nil)
				return mockCSClient
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateFailed, op.Status)
				assert.NotNil(t, op.Error)
				assert.Equal(t, "something went wrong", op.Error.Message)
			},
		},
		{
			name:                 "extra reconcile gate passed and CS returns 404 waits for ID clearer",
			existingExternalAuth: externalAuthPassingExtraReconcileGate(),
			setupCSMock: func(ctrl *gomock.Controller, fixture *operationtesting.ExternalAuthTestFixture) ocm.ClusterServiceClientSpec {
				mockCSClient := ocm.NewMockClusterServiceClientSpec(ctrl)
				notFoundErr, _ := ocmerrors.NewError().Status(http.StatusNotFound).Build()
				mockCSClient.EXPECT().
					GetExternalAuth(gomock.Any(), fixture.ExternalAuthInternalID).
					Return(nil, notFoundErr)
				return mockCSClient
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			operation := fixture.NewOperation(cosmosstorageutils.OperationRequestDelete)

			resources := []any{fixture.NewCluster(), operation}
			if tc.existingExternalAuth != nil {
				resources = append(resources, tc.existingExternalAuth)
			}

			mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, resources)
			require.NoError(t, err)

			var mockCSClient ocm.ClusterServiceClientSpec
			if tc.setupCSMock != nil {
				mockCSClient = tc.setupCSMock(ctrl, fixture)
			}

			controller := &operationExternalAuthDelete{
				clock:                utilsclock.RealClock{},
				resourcesDBClient:    mockResourcesDBClient,
				clusterServiceClient: mockCSClient,
				notificationClient:   nil,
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

// TestARO28935OperationExternalAuthDelete_CompletesAfterCosmosGone covers the
// customer-visible end of the delete path: while Cluster Service stays Ready
// the operation waits, and once ExternalAuthDeletionController has removed the
// Cosmos document (after the ID clearer observed CS 404), the operation Succeeds.
// Stuck Ready redispatches via clearing ClusterServiceDeletionTimestamp until
// DeleteOperationCompletionDeadline; that deadline fails the operation.
func TestARO28935OperationExternalAuthDelete_CompletesAfterCosmosGone(t *testing.T) {
	fixture := operationtesting.NewExternalAuthTestFixture()
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	now := time.Now()
	ea := fixture.NewExternalAuth()
	ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: now}
	ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: now}
	ea.Properties.ProvisioningState = coreapi.ProvisioningStateDeleting

	operation := fixture.NewOperation(cosmosstorageutils.OperationRequestDelete)
	db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{
		fixture.NewCluster(),
		ea,
		operation,
	})
	require.NoError(t, err)

	mockCSClient := ocm.NewMockClusterServiceClientSpec(ctrl)
	csReady, err := arohcpv1alpha1.NewExternalAuth().
		ID(operationtesting.TestExternalAuthIDStr).
		Status(arohcpv1alpha1.NewExternalAuthStatus().
			State(arohcpv1alpha1.NewExternalAuthState().
				Value(string(operationbase.ExternalAuthStateReady)))).
		Build()
	require.NoError(t, err)
	mockCSClient.EXPECT().
		GetExternalAuth(gomock.Any(), fixture.ExternalAuthInternalID).
		Return(csReady, nil)

	controller := &operationExternalAuthDelete{
		clock:                utilsclock.RealClock{},
		resourcesDBClient:    db,
		clusterServiceClient: mockCSClient,
		notificationClient:   nil,
	}

	// Phase 1: stuck Ready (ARO-28935) — operation must stay pending.
	require.NoError(t, controller.SynchronizeOperation(ctx, fixture.OperationKey()))
	op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
	require.NoError(t, err)
	assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status,
		"operation must wait while ClusterServiceID is set and CS is still Ready")

	// Phase 2: clearer + deletion controller removed the Cosmos document.
	err = db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).
		ExternalAuth(operationtesting.TestClusterName).Delete(ctx, operationtesting.TestExternalAuthName)
	require.NoError(t, err)

	require.NoError(t, controller.SynchronizeOperation(ctx, fixture.OperationKey()))
	op, err = db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
	require.NoError(t, err)
	assert.Equal(t, coreapi.ProvisioningStateSucceeded, op.Status,
		"ARM delete operation must Succeed once the Cosmos ExternalAuth document is gone")
}
