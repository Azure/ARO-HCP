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
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilsclock "k8s.io/utils/clock"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	arohcpv1alpha1 "github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1"
	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	externalk8sresources "github.com/Azure/ARO-HCP/backend/pkg/controllers/externalauth/k8sresources"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	operationtesting "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils/operationtesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestOperationExternalAuthUpdate_SynchronizeOperation(t *testing.T) {
	testClockNow := time.Now()
	fixture := operationtesting.NewExternalAuthTestFixture()

	newExternalAuth := func(mutate ...func(*coreapi.ExternalAuth)) *coreapi.ExternalAuth {
		externalAuth := fixture.NewExternalAuth()
		for _, fn := range mutate {
			if fn != nil {
				fn(externalAuth)
			}
		}
		return externalAuth
	}

	newOperationAccepted := func() *coreapi.Operation {
		return fixture.NewOperation(cosmosstorageutils.OperationRequestUpdate)
	}

	preconditionExistingOperation := fixture.NewOperation(cosmosstorageutils.OperationRequestUpdate)
	preconditionListerOperation := fixture.NewOperation(cosmosstorageutils.OperationRequestUpdate)
	preconditionListerOperation.CosmosETag = "stale-etag"
	// Not seeded to Cosmos, so PrepareForCreate never runs. operationbase.UpdateOperationStatus still
	// requires a non-zero InstanceVersion before it will attempt the etag-checked replace.
	preconditionListerOperation.InstanceVersion = 1

	newPassingCachedHostedClusterReadDesire := func() *kubeapplierapi.ReadDesire {
		return operationtesting.NewHostedClusterReadDesire(t, &v1beta1.HostedCluster{
			Spec: operationtesting.ExternalAuthUpdateMatchingHostedClusterSpec(),
		})
	}

	newPassingCSExternalAuth := func(t *testing.T, externalAuth *coreapi.ExternalAuth) *arohcpv1alpha1.ExternalAuth {
		t.Helper()
		builder, err := ocm.BuildCSExternalAuth(context.Background(), externalAuth, true)
		require.NoError(t, err)
		csExternalAuth, err := builder.Build()
		require.NoError(t, err)
		return csExternalAuth
	}

	newPassingExternalAuth := func(mutate ...func(*coreapi.ExternalAuth)) *coreapi.ExternalAuth {
		return operationtesting.NewExternalAuthUpdateTestExternalAuth(mutate...)
	}

	passingCAApplyDesires := func() []*kubeapplierapi.ApplyDesire {
		return []*kubeapplierapi.ApplyDesire{
			successfullyAppliedExternalAuthApplyDesire(newPassingExternalAuth(), kubeapplierhelpers.ExternalAuthIssuerCertificateAuthorityConfigMapDesireName),
		}
	}

	verifyOperationAndExternalAuthUpdating := func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
		t.Helper()
		op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
		require.NoError(t, err)
		assert.Equal(t, coreapi.ProvisioningStateUpdating, op.Status)
		assert.Nil(t, op.Error)

		externalAuth, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).ExternalAuth(operationtesting.TestClusterName).Get(ctx, operationtesting.TestExternalAuthName)
		require.NoError(t, err)
		assert.Equal(t, coreapi.ProvisioningStateUpdating, externalAuth.Properties.ProvisioningState)
		assert.Equal(t, operationtesting.TestOperationName, externalAuth.ServiceProviderProperties.ActiveOperationID)
	}

	testCases := []struct {
		name                          string
		existingExternalAuth          *coreapi.ExternalAuth
		existingOperation             *coreapi.Operation
		externalAuthLister            corelisters.ExternalAuthLister
		activeOperationsLister        corelisters.ActiveOperationLister
		cachedHostedClusterReadDesire *kubeapplierapi.ReadDesire
		applyDesires                  []*kubeapplierapi.ApplyDesire
		setupMockCSClient             func(*ocm.MockClusterServiceClientSpec)
		wantErr                       bool
		verifyDB                      func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient)
	}{
		{
			name:                          "external auth update succeeds when CS and hypershift specs match desired",
			existingExternalAuth:          newPassingExternalAuth(),
			existingOperation:             newOperationAccepted(),
			cachedHostedClusterReadDesire: newPassingCachedHostedClusterReadDesire(),
			applyDesires:                  passingCAApplyDesires(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				passingExternalAuth := newPassingExternalAuth()
				mock.EXPECT().
					GetExternalAuth(gomock.Any(), fixture.ExternalAuthInternalID).
					Return(newPassingCSExternalAuth(t, passingExternalAuth), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateSucceeded, op.Status)

				externalAuth, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).ExternalAuth(operationtesting.TestClusterName).Get(ctx, operationtesting.TestExternalAuthName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateSucceeded, externalAuth.Properties.ProvisioningState)
				assert.Empty(t, externalAuth.ServiceProviderProperties.ActiveOperationID)
			},
		},
		{
			name:                          "cs external auth spec mismatch keeps operation updating",
			existingExternalAuth:          newPassingExternalAuth(),
			existingOperation:             newOperationAccepted(),
			cachedHostedClusterReadDesire: newPassingCachedHostedClusterReadDesire(),
			applyDesires:                  passingCAApplyDesires(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				staleCSExternalAuth := newPassingCSExternalAuth(t, newPassingExternalAuth(func(ea *coreapi.ExternalAuth) {
					ea.Properties.Issuer.URL = "https://stale.example.com"
				}))
				mock.EXPECT().
					GetExternalAuth(gomock.Any(), fixture.ExternalAuthInternalID).
					Return(staleCSExternalAuth, nil)
			},
			verifyDB: verifyOperationAndExternalAuthUpdating,
		},
		{
			name:                 "hypershift not observed keeps operation updating",
			existingExternalAuth: newPassingExternalAuth(),
			existingOperation:    newOperationAccepted(),
			applyDesires:         passingCAApplyDesires(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				passingExternalAuth := newPassingExternalAuth()
				mock.EXPECT().
					GetExternalAuth(gomock.Any(), fixture.ExternalAuthInternalID).
					Return(newPassingCSExternalAuth(t, passingExternalAuth), nil)
			},
			verifyDB: verifyOperationAndExternalAuthUpdating,
		},
		{
			name:                 "hypershift issuer spec mismatch keeps operation updating",
			existingExternalAuth: newPassingExternalAuth(),
			existingOperation:    newOperationAccepted(),
			cachedHostedClusterReadDesire: operationtesting.NewHostedClusterReadDesire(t, &v1beta1.HostedCluster{
				Spec: func() v1beta1.HostedClusterSpec {
					spec := operationtesting.ExternalAuthUpdateMatchingHostedClusterSpec()
					provider := operationtesting.ExternalAuthUpdateMatchingOIDCProvider()
					provider.Issuer.URL = "https://stale.example.com"
					spec.Configuration.Authentication.OIDCProviders = []configv1.OIDCProvider{provider}
					return spec
				}(),
			}),
			applyDesires: passingCAApplyDesires(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				passingExternalAuth := newPassingExternalAuth()
				mock.EXPECT().
					GetExternalAuth(gomock.Any(), fixture.ExternalAuthInternalID).
					Return(newPassingCSExternalAuth(t, passingExternalAuth), nil)
			},
			verifyDB: verifyOperationAndExternalAuthUpdating,
		},
		{
			name:                          "cs external auth get error returns error",
			existingExternalAuth:          newExternalAuth(),
			existingOperation:             newOperationAccepted(),
			cachedHostedClusterReadDesire: newPassingCachedHostedClusterReadDesire(),
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				mock.EXPECT().
					GetExternalAuth(gomock.Any(), fixture.ExternalAuthInternalID).
					Return(nil, fmt.Errorf("cluster service error"))
			},
			wantErr: true,
		},
		{
			name:                 "external auth not in lister cache leaves operation unchanged",
			existingExternalAuth: newExternalAuth(),
			existingOperation:    newOperationAccepted(),
			externalAuthLister:   &corelistertesting.SliceExternalAuthLister{},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)

				externalAuth, err := db.HCPClusters(operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName).ExternalAuth(operationtesting.TestClusterName).Get(ctx, operationtesting.TestExternalAuthName)
				require.NoError(t, err)
				assert.Equal(t, operationtesting.TestOperationName, externalAuth.ServiceProviderProperties.ActiveOperationID)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, externalAuth.Properties.ProvisioningState)
			},
		},
		{
			name: "active operation id mismatch leaves operation unchanged",
			existingExternalAuth: newExternalAuth(func(ea *coreapi.ExternalAuth) {
				ea.ServiceProviderProperties.ActiveOperationID = "other-operation"
			}),
			existingOperation: newOperationAccepted(),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
			},
		},
		{
			name: "missing ClusterServiceID keeps update pending",
			existingExternalAuth: newExternalAuth(func(ea *coreapi.ExternalAuth) {
				ea.ServiceProviderProperties.ClusterServiceID = nil
			}),
			existingOperation: newOperationAccepted(),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateUpdating, op.Status)
			},
		},
		{
			name: "shouldReconcile gate not passed when external auth is deleting",
			existingExternalAuth: newExternalAuth(func(ea *coreapi.ExternalAuth) {
				ea.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: testClockNow}
			}),
			existingOperation: newOperationAccepted(),
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status)
			},
		},
		{
			name:                          "precondition failed on status update is ignored",
			existingExternalAuth:          newPassingExternalAuth(),
			existingOperation:             preconditionExistingOperation,
			cachedHostedClusterReadDesire: newPassingCachedHostedClusterReadDesire(),
			applyDesires:                  passingCAApplyDesires(),
			activeOperationsLister: &corelistertesting.SliceActiveOperationLister{
				Operations: []*coreapi.Operation{preconditionListerOperation},
			},
			setupMockCSClient: func(mock *ocm.MockClusterServiceClientSpec) {
				passingExternalAuth := newPassingExternalAuth()
				mock.EXPECT().
					GetExternalAuth(gomock.Any(), fixture.ExternalAuthInternalID).
					Return(newPassingCSExternalAuth(t, passingExternalAuth), nil)
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
				op, err := db.Operations(operationtesting.TestSubscriptionID).Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				assert.Equal(t, coreapi.ProvisioningStateAccepted, op.Status, "operation should be unchanged after optimistic concurrency conflict")
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
			ctrl := gomock.NewController(t)

			resources := []any{fixture.NewCluster()}
			if tc.existingExternalAuth != nil {
				resources = append(resources, tc.existingExternalAuth)
			}
			if tc.existingOperation != nil {
				resources = append(resources, tc.existingOperation)
			}

			mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, resources)
			require.NoError(t, err)

			var readDesireLister kubeapplierlistertesting.SliceReadDesireLister
			if tc.cachedHostedClusterReadDesire != nil {
				readDesireLister = kubeapplierlistertesting.SliceReadDesireLister{
					Desires: []*kubeapplierapi.ReadDesire{tc.cachedHostedClusterReadDesire},
				}
			}

			externalAuthLister := tc.externalAuthLister
			if externalAuthLister == nil {
				externalAuthLister = &corelistertesting.DBExternalAuthLister{ResourcesDBClient: mockResourcesDBClient}
			}
			activeOperationsLister := tc.activeOperationsLister
			if activeOperationsLister == nil {
				activeOperationsLister = &corelistertesting.DBActiveOperationLister{ResourcesDBClient: mockResourcesDBClient}
			}

			mockCSClient := ocm.NewMockClusterServiceClientSpec(ctrl)
			if tc.setupMockCSClient != nil {
				tc.setupMockCSClient(mockCSClient)
			}

			controller := &operationExternalAuthUpdate{
				clock:                  utilsclock.RealClock{},
				resourcesDBClient:      mockResourcesDBClient,
				clusterServiceClient:   mockCSClient,
				externalAuthLister:     externalAuthLister,
				readDesireLister:       &readDesireLister,
				applyDesireLister:      &kubeapplierlistertesting.SliceApplyDesireLister{Desires: tc.applyDesires},
				activeOperationsLister: activeOperationsLister,
				notificationClient:     nil,
			}
			controller.statusCalculators, err = controller.newStatusCalculators()
			require.NoError(t, err)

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

func successfullyAppliedExternalAuthApplyDesire(externalAuth *coreapi.ExternalAuth, desireName string) *kubeapplierapi.ApplyDesire {
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(kubeapplierapihelpers.ToExternalAuthScopedApplyDesireResourceIDString(
		externalAuth.ID.SubscriptionID,
		externalAuth.ID.ResourceGroupName,
		externalAuth.ID.Parent.Name,
		externalAuth.ID.Name,
		desireName,
	)))
	desire := &kubeapplierapi.ApplyDesire{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID},
		Spec: kubeapplierapi.ApplyDesireSpec{
			Type: kubeapplierapi.ApplyDesireTypeServerSideApply,
		},
		Status: kubeapplierapi.ApplyDesireStatus{
			Conditions: []metav1.Condition{{
				Type:   kubeapplierapi.ConditionTypeSuccessfullyApplied,
				Status: metav1.ConditionTrue,
			}},
		},
	}
	if desireName == kubeapplierhelpers.ExternalAuthIssuerCertificateAuthorityConfigMapDesireName {
		content, err := json.Marshal(&corev1.ConfigMap{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
			ObjectMeta: metav1.ObjectMeta{Name: externalk8sresources.IssuerCAConfigMapObjectName(externalAuth.Name)},
			Data:       map[string]string{"ca-bundle.crt": externalAuth.Properties.Issuer.CA},
		})
		if err != nil {
			panic(err)
		}
		desire.Spec.ServerSideApply = &kubeapplierapi.ServerSideApplyConfig{
			KubeContent: &runtime.RawExtension{Raw: content},
		}
	}
	return desire
}
