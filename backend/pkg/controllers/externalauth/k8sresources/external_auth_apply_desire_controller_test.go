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

package k8sresources

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/kubeappliercosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/fleetlistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
)

const (
	testSubscriptionID = "00000000-0000-0000-0000-000000000001"
	testResourceGroup  = "group"
	testClusterName    = "cluster"
	testExternalAuth   = "MyAuth"
	testNamespace      = "hosted-cluster-namespace"
	testClusterService = "/api/clusters_mgmt/v1/clusters/abc123"
)

func TestExternalAuthCAConfigMapApplyDesire(t *testing.T) {
	testCases := []struct {
		name     string
		issuerCA string
		clearCA  bool
		syncs    int
		wantType kubeapplierapi.ApplyDesireType
		wantCA   string
	}{
		{
			name:     "applies the issuer certificate authority",
			issuerCA: "pem-ca",
			syncs:    1,
			wantType: kubeapplierapi.ApplyDesireTypeServerSideApply,
			wantCA:   "pem-ca",
		},
		{
			name:     "leaves the existing desire in place",
			issuerCA: "pem-ca",
			syncs:    2,
			wantType: kubeapplierapi.ApplyDesireTypeServerSideApply,
			wantCA:   "pem-ca",
		},
		{
			name:     "removes the configmap when the issuer CA is cleared",
			issuerCA: "pem-ca",
			clearCA:  true,
			syncs:    1,
			wantType: kubeapplierapi.ApplyDesireTypeDelete,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newExternalAuthFixture(t)
			fixture.externalAuth.Properties.Issuer.CA = tc.issuerCA
			for range tc.syncs {
				require.NoError(t, fixture.ca.SyncOnce(t.Context(), fixture.key))
			}
			if tc.clearCA {
				fixture.externalAuth.Properties.Issuer.CA = ""
				require.NoError(t, fixture.ca.SyncOnce(t.Context(), fixture.key))
			}

			require.Len(t, fixture.applies(t), 1)
			desire := fixture.apply(t, kubeapplierhelpers.ExternalAuthIssuerCertificateAuthorityConfigMapDesireName)
			require.Equal(t, tc.wantType, desire.Spec.Type)
			if tc.wantType != kubeapplierapi.ApplyDesireTypeServerSideApply {
				require.Nil(t, desire.Spec.ServerSideApply)
				return
			}
			require.Equal(t, "configmaps", desire.Spec.TargetItem.Resource)
			require.Equal(t, "myauth-ca", desire.Spec.TargetItem.Name)
			require.Equal(t, testNamespace, desire.Spec.TargetItem.Namespace)
			require.Equal(t, ExternalAuthIssuerCertificateAuthorityConfigMapControllerName, desire.Tags[kubeapplierapi.TagControllerName])
			require.Nil(t, desire.Spec.ServerSideApply.FieldManager)

			var configMap corev1.ConfigMap
			require.NoError(t, json.Unmarshal(desire.Spec.ServerSideApply.KubeContent.Raw, &configMap))
			require.Equal(t, "myauth-ca", configMap.Name)
			require.Equal(t, testNamespace, configMap.Namespace)
			require.Equal(t, tc.wantCA, configMap.Data["ca-bundle.crt"])
			require.Equal(t, "abc123", configMap.Labels["api.openshift.com/id"])
			require.Equal(t, testClusterName, configMap.Labels["api.openshift.com/name"])
			require.Equal(t, "ext-auth", configMap.Labels["api.openshift.com/type"])
		})
	}
}

func TestExternalAuthCAConfigMapRemovedWhenExternalAuthIsDeleting(t *testing.T) {
	now := metav1.Now()
	testCases := []struct {
		name                string
		successfullyDeleted bool
	}{
		{name: "marks the desire for deletion"},
		{name: "drops the desire after it is successfully deleted", successfullyDeleted: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newExternalAuthFixture(t)
			fixture.externalAuth.Properties.Issuer.CA = "pem-ca"
			require.NoError(t, fixture.ca.SyncOnce(t.Context(), fixture.key))
			fixture.externalAuth.ServiceProviderProperties.DeletionTimestamp = &now
			require.NoError(t, fixture.ca.SyncOnce(t.Context(), fixture.key))

			desire := fixture.apply(t, kubeapplierhelpers.ExternalAuthIssuerCertificateAuthorityConfigMapDesireName)
			require.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, desire.Spec.Type)
			if !tc.successfullyDeleted {
				return
			}
			meta.SetStatusCondition(&desire.Status.Conditions, metav1.Condition{
				Type:   kubeapplierapi.ConditionTypeSuccessfullyDeleted,
				Status: metav1.ConditionTrue,
				Reason: "Deleted",
			})
			_, err := fixture.crud.Replace(t.Context(), desire, nil)
			require.NoError(t, err)
			require.NoError(t, fixture.ca.SyncOnce(t.Context(), fixture.key))
			_, err = fixture.crud.Get(t.Context(), kubeapplierhelpers.ExternalAuthIssuerCertificateAuthorityConfigMapDesireName)
			require.True(t, cosmosstorageutils.IsNotFoundError(err))
		})
	}
}

func TestExternalAuthConfidentialClientSecretApplyDesire(t *testing.T) {
	consoleClient := func(clientType metadataapi.ExternalAuthClientType) coreapi.ExternalAuthClientProfile {
		return coreapi.ExternalAuthClientProfile{
			Component: coreapi.ExternalAuthClientComponentProfile{
				Name:                coreapi.ExternalAuthConsoleClientComponentName,
				AuthClientNamespace: coreapi.ExternalAuthConsoleClientComponentNamespace,
			},
			Type: clientType,
		}
	}
	testCases := []struct {
		name       string
		clients    []coreapi.ExternalAuthClientProfile
		makePublic bool
		wantErr    string
		wantType   kubeapplierapi.ApplyDesireType
	}{
		{
			name:     "applies the confidential client secret",
			clients:  []coreapi.ExternalAuthClientProfile{consoleClient(metadataapi.ExternalAuthClientTypeConfidential)},
			wantType: kubeapplierapi.ApplyDesireTypeServerSideApply,
		},
		{
			name:       "removes the secret when the client becomes public",
			clients:    []coreapi.ExternalAuthClientProfile{consoleClient(metadataapi.ExternalAuthClientTypeConfidential)},
			makePublic: true,
			wantType:   kubeapplierapi.ApplyDesireTypeDelete,
		},
		{
			name: "rejects an unsupported confidential client",
			clients: []coreapi.ExternalAuthClientProfile{{
				Component: coreapi.ExternalAuthClientComponentProfile{Name: "other", AuthClientNamespace: "openshift-config"},
				Type:      metadataapi.ExternalAuthClientTypeConfidential,
			}},
			wantErr: "not supported",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newExternalAuthFixture(t)
			fixture.externalAuth.Properties.Clients = tc.clients
			err := fixture.secret.SyncOnce(t.Context(), fixture.key)
			if len(tc.wantErr) != 0 {
				require.ErrorContains(t, err, tc.wantErr)
				_, getErr := fixture.crud.Get(t.Context(), kubeapplierhelpers.ExternalAuthConfidentialClientSecretDesireName)
				require.True(t, cosmosstorageutils.IsNotFoundError(getErr))
				return
			}
			require.NoError(t, err)
			if tc.makePublic {
				fixture.externalAuth.Properties.Clients[0].Type = metadataapi.ExternalAuthClientTypePublic
				require.NoError(t, fixture.secret.SyncOnce(t.Context(), fixture.key))
			}
			desire := fixture.apply(t, kubeapplierhelpers.ExternalAuthConfidentialClientSecretDesireName)
			require.Equal(t, tc.wantType, desire.Spec.Type)
			if tc.wantType != kubeapplierapi.ApplyDesireTypeServerSideApply {
				return
			}
			require.Equal(t, "secrets", desire.Spec.TargetItem.Resource)
			require.Equal(t, "myauth-console-openshift-console", desire.Spec.TargetItem.Name)
			require.Equal(t, ExternalAuthConfidentialClientSecretControllerName, desire.Tags[kubeapplierapi.TagControllerName])

			var secret corev1.Secret
			require.NoError(t, json.Unmarshal(desire.Spec.ServerSideApply.KubeContent.Raw, &secret))
			require.Equal(t, corev1.SecretTypeOpaque, secret.Type)
			require.Empty(t, secret.Data)
			require.Equal(t, "true", secret.Annotations["hypershift.openshift.io/hosted-cluster-sourced"])
			require.Equal(t, "abc123", secret.Labels["api.openshift.com/id"])
			require.Equal(t, testClusterName, secret.Labels["api.openshift.com/name"])
			require.Equal(t, "ext-auth", secret.Labels["api.openshift.com/type"])
		})
	}
}

func TestExternalAuthApplyDesireSkipsRemovalWhenAbsentFromCache(t *testing.T) {
	testCases := []struct {
		name     string
		cached   bool
		wantType kubeapplierapi.ApplyDesireType
	}{
		{
			name:     "skips removal when the cache has not observed the ApplyDesire",
			wantType: kubeapplierapi.ApplyDesireTypeServerSideApply,
		},
		{
			name:     "removes the desire once the cache observes it",
			cached:   true,
			wantType: kubeapplierapi.ApplyDesireTypeDelete,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newExternalAuthFixture(t)
			desire, err := newExternalAuthApplyDesire(
				fixture.key,
				ExternalAuthIssuerCertificateAuthorityConfigMapControllerName,
				kubeapplierhelpers.ExternalAuthIssuerCertificateAuthorityConfigMapDesireName,
				fixture.serviceProvider.Status.ManagementClusterResourceID,
				testNamespace,
				"configmaps",
				"myauth-ca",
				&corev1.ConfigMap{},
			)
			require.NoError(t, err)
			_, err = fixture.crud.Create(t.Context(), desire, nil)
			require.NoError(t, err)

			cache := &kubeapplierlistertesting.SliceApplyDesireLister{}
			if tc.cached {
				cache.Desires = []*kubeapplierapi.ApplyDesire{desire}
			}
			fixture.ca.applyDesireLister = cache
			require.NoError(t, fixture.ca.SyncOnce(t.Context(), fixture.key))
			stored := fixture.apply(t, kubeapplierhelpers.ExternalAuthIssuerCertificateAuthorityConfigMapDesireName)
			require.Equal(t, tc.wantType, stored.Spec.Type)
			if tc.wantType == kubeapplierapi.ApplyDesireTypeServerSideApply {
				require.NotNil(t, stored.Spec.ServerSideApply)
				return
			}
			require.Nil(t, stored.Spec.ServerSideApply)
		})
	}
}

func TestExternalAuthApplySyncerNeedsWork(t *testing.T) {
	now := metav1.Now()
	managementClusterID := metadataapi.Must(azcorearm.ParseResourceID("/providers/Microsoft.RedHatOpenShift/stamps/test/managementClusters/default"))
	csID := metadataapi.Must(metadataapi.NewInternalID(testClusterService))
	withClusterServiceID := &coreapi.Cluster{ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{ClusterServiceID: &csID}}
	deletingCluster := &coreapi.Cluster{ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{DeletionTimestamp: &now}}
	externalAuth := &coreapi.ExternalAuth{}
	deletingExternalAuth := &coreapi.ExternalAuth{ServiceProviderProperties: coreapi.ExternalAuthServiceProviderProperties{DeletionTimestamp: &now}}
	testCases := []struct {
		name                   string
		externalAuth           *coreapi.ExternalAuth
		cluster                *coreapi.Cluster
		serviceProviderCluster *coreapi.ServiceProviderCluster
		want                   bool
	}{
		{
			name:         "ready external auth",
			externalAuth: externalAuth,
			cluster:      withClusterServiceID,
			serviceProviderCluster: &coreapi.ServiceProviderCluster{Status: coreapi.ServiceProviderClusterStatus{
				ManagementClusterResourceID: managementClusterID,
				HostedClusterNamespace:      testNamespace,
			}},
			want: true,
		},
		{
			name:         "missing management cluster",
			externalAuth: externalAuth,
			cluster:      withClusterServiceID,
			serviceProviderCluster: &coreapi.ServiceProviderCluster{Status: coreapi.ServiceProviderClusterStatus{
				HostedClusterNamespace: testNamespace,
			}},
		},
		{
			name:         "missing hosted cluster namespace",
			externalAuth: externalAuth,
			cluster:      withClusterServiceID,
			serviceProviderCluster: &coreapi.ServiceProviderCluster{Status: coreapi.ServiceProviderClusterStatus{
				ManagementClusterResourceID: managementClusterID,
			}},
		},
		{
			name:         "missing Cluster Service ID",
			externalAuth: externalAuth,
			cluster:      &coreapi.Cluster{},
			serviceProviderCluster: &coreapi.ServiceProviderCluster{Status: coreapi.ServiceProviderClusterStatus{
				ManagementClusterResourceID: managementClusterID,
				HostedClusterNamespace:      testNamespace,
			}},
		},
		{
			name:         "external auth deletion",
			externalAuth: deletingExternalAuth,
			cluster:      &coreapi.Cluster{},
			serviceProviderCluster: &coreapi.ServiceProviderCluster{Status: coreapi.ServiceProviderClusterStatus{
				ManagementClusterResourceID: managementClusterID,
			}},
			want: true,
		},
		{
			name:         "cluster deletion",
			externalAuth: externalAuth,
			cluster:      deletingCluster,
			serviceProviderCluster: &coreapi.ServiceProviderCluster{Status: coreapi.ServiceProviderClusterStatus{
				ManagementClusterResourceID: managementClusterID,
			}},
			want: true,
		},
		{
			name:         "deletion without management cluster",
			externalAuth: deletingExternalAuth,
			cluster:      deletingCluster,
			serviceProviderCluster: &coreapi.ServiceProviderCluster{Status: coreapi.ServiceProviderClusterStatus{
				HostedClusterNamespace: testNamespace,
			}},
		},
	}
	syncer := &externalAuthApplySyncer{}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, syncer.needsWork(tc.externalAuth, tc.cluster, tc.serviceProviderCluster))
		})
	}
}

type externalAuthFixture struct {
	key             controllerutils.HCPExternalAuthKey
	externalAuth    *coreapi.ExternalAuth
	serviceProvider *coreapi.ServiceProviderCluster
	ca              *externalAuthApplySyncer
	secret          *externalAuthApplySyncer
	crud            cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire]
}

func newExternalAuthFixture(t *testing.T) *externalAuthFixture {
	t.Helper()
	key := controllerutils.HCPExternalAuthKey{
		SubscriptionID:      testSubscriptionID,
		ResourceGroupName:   testResourceGroup,
		HCPClusterName:      testClusterName,
		HCPExternalAuthName: testExternalAuth,
	}
	clusterID := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID + "/resourceGroups/" + testResourceGroup + "/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName))
	externalAuthID := metadataapi.Must(coreapihelpers.ToExternalAuthResourceID(testSubscriptionID, testResourceGroup, testClusterName, testExternalAuth))
	serviceProviderID := metadataapi.Must(azcorearm.ParseResourceID(clusterID.String() + "/serviceProviderClusters/" + coreapi.ServiceProviderClusterResourceName))
	managementClusterID := metadataapi.Must(azcorearm.ParseResourceID("/providers/Microsoft.RedHatOpenShift/stamps/test/managementClusters/default"))
	csID := metadataapi.Must(metadataapi.NewInternalID(testClusterService))

	cluster := &coreapi.Cluster{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: clusterID},
		TrackedResource: coreapi.TrackedResource{Resource: coreapi.Resource{
			ID: clusterID,
		}},
		ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{ClusterServiceID: &csID},
	}
	externalAuth := &coreapi.ExternalAuth{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: externalAuthID},
		ProxyResource: coreapi.ProxyResource{Resource: coreapi.Resource{
			ID:   externalAuthID,
			Name: testExternalAuth,
		}},
	}
	serviceProvider := &coreapi.ServiceProviderCluster{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: serviceProviderID},
		Status: coreapi.ServiceProviderClusterStatus{
			ManagementClusterResourceID: managementClusterID,
			HostedClusterNamespace:      testNamespace,
		},
	}
	managementCluster := &fleetapi.ManagementCluster{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: managementClusterID}}
	client := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
	clients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
	clients.Register(managementClusterID, client)
	managementClusters := &fleetlistertesting.SliceManagementClusterLister{ManagementClusters: []*fleetapi.ManagementCluster{managementCluster}}
	applyLister := &kubeapplierlistertesting.DBApplyDesireLister{Clients: clients, Lister: managementClusters}
	crud, err := client.ApplyDesiresForExternalAuth(testSubscriptionID, testResourceGroup, testClusterName, testExternalAuth)
	require.NoError(t, err)
	syncer := func(name, desireName, targetItemResource string, build desiredK8sManifestBuilder) *externalAuthApplySyncer {
		return &externalAuthApplySyncer{
			controllerName:               name,
			desireName:                   desireName,
			targetItemResource:           targetItemResource,
			kubeApplierDBClients:         clients,
			desiredK8sManifestBuilder:    build,
			externalAuthLister:           &corelistertesting.SliceExternalAuthLister{ExternalAuths: []*coreapi.ExternalAuth{externalAuth}},
			clusterLister:                &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}},
			serviceProviderClusterLister: &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: []*coreapi.ServiceProviderCluster{serviceProvider}},
			applyDesireLister:            applyLister,
		}
	}
	return &externalAuthFixture{
		key:             key,
		externalAuth:    externalAuth,
		serviceProvider: serviceProvider,
		ca:              syncer(ExternalAuthIssuerCertificateAuthorityConfigMapControllerName, kubeapplierhelpers.ExternalAuthIssuerCertificateAuthorityConfigMapDesireName, "configmaps", buildIssuerCAConfigMap),
		secret:          syncer(ExternalAuthConfidentialClientSecretControllerName, kubeapplierhelpers.ExternalAuthConfidentialClientSecretDesireName, "secrets", buildClientSecret),
		crud:            crud,
	}
}

func (f *externalAuthFixture) apply(t *testing.T, name string) *kubeapplierapi.ApplyDesire {
	t.Helper()
	desire, err := f.crud.Get(t.Context(), name)
	require.NoError(t, err)
	return desire
}

func (f *externalAuthFixture) applies(t *testing.T) []*kubeapplierapi.ApplyDesire {
	t.Helper()
	iter, err := f.crud.List(t.Context(), nil)
	require.NoError(t, err)
	var desires []*kubeapplierapi.ApplyDesire
	for _, desire := range iter.Items(t.Context()) {
		desires = append(desires, desire)
	}
	require.NoError(t, iter.GetError())
	return desires
}
