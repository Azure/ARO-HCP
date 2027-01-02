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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	configv1 "github.com/openshift/api/config/v1"
	hsv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
)

const testReleaseImage = "quay.io/openshift-release-dev/ocp-release@sha256:abc"

func TestDesiredHostedClusterExternalAuth(t *testing.T) {
	externalAuth := newExternalAuth(t, "MyAuth", func(externalAuth *coreapi.ExternalAuth) {
		externalAuth.Properties = coreapi.ExternalAuthProperties{
			Issuer: coreapi.TokenIssuerProfile{
				URL:       "https://issuer.example.com",
				Audiences: []string{"aud1"},
				CA:        "pem-ca",
			},
			Clients: []coreapi.ExternalAuthClientProfile{{
				Component: coreapi.ExternalAuthClientComponentProfile{
					Name:                coreapi.ExternalAuthConsoleClientComponentName,
					AuthClientNamespace: coreapi.ExternalAuthConsoleClientComponentNamespace,
				},
				ClientID:    "console-client",
				ExtraScopes: []string{"email", ""},
				Type:        metadataapi.ExternalAuthClientTypeConfidential,
			}},
			Claim: coreapi.ExternalAuthClaimProfile{
				Mappings: coreapi.TokenClaimMappingsProfile{
					Username: coreapi.UsernameClaimProfile{
						Claim:        "email",
						Prefix:       "oidc:",
						PrefixPolicy: metadataapi.UsernameClaimPrefixPolicyPrefix,
					},
				},
				ValidationRules: []coreapi.TokenClaimValidationRule{{
					Type: metadataapi.TokenValidationRuleTypeRequiredClaim,
					RequiredClaim: coreapi.TokenRequiredClaim{
						Claim:         "hd",
						RequiredValue: "example.com",
					},
				}},
			},
		}
	})
	syncer, serviceProvider := newSyncer(t, externalAuth)

	require.NoError(t, syncer.SyncOnce(t.Context(), clusterKey()))
	require.NoError(t, syncer.SyncOnce(t.Context(), clusterKey()))

	updated := currentServiceProvider(t, syncer)
	require.Equal(t, testReleaseImage, updated.Spec.DesiredHostedCluster.Spec.Release.Image)
	require.Equal(t, serviceProvider.Status, updated.Status)
	require.Equal(t, configv1.AuthenticationTypeOIDC, updated.Spec.DesiredHostedCluster.Spec.Configuration.Authentication.Type)
	providers := updated.Spec.DesiredHostedCluster.Spec.Configuration.Authentication.OIDCProviders
	require.Equal(t, []configv1.OIDCProvider{{
		Name: "myauth",
		Issuer: configv1.TokenIssuer{
			URL: "https://issuer.example.com",
			CertificateAuthority: configv1.ConfigMapNameReference{
				Name: "myauth-ca",
			},
			Audiences: []configv1.TokenAudience{"aud1"},
		},
		OIDCClients: []configv1.OIDCClientConfig{{
			ComponentName:      coreapi.ExternalAuthConsoleClientComponentName,
			ComponentNamespace: coreapi.ExternalAuthConsoleClientComponentNamespace,
			ClientID:           "console-client",
			ClientSecret:       configv1.SecretNameReference{Name: "myauth-console-openshift-console"},
			ExtraScopes:        []string{"email"},
		}},
		ClaimMappings: configv1.TokenClaimMappings{
			Username: configv1.UsernameClaimMapping{
				Claim:        "email",
				Prefix:       &configv1.UsernamePrefix{PrefixString: "oidc:"},
				PrefixPolicy: configv1.Prefix,
			},
		},
		ClaimValidationRules: []configv1.TokenClaimValidationRule{{
			Type: configv1.TokenValidationRuleTypeRequiredClaim,
			RequiredClaim: &configv1.TokenRequiredClaim{
				Claim:         "hd",
				RequiredValue: "example.com",
			},
		}},
	}}, providers)
}

func TestDesiredHostedClusterOmitsDeletingExternalAuth(t *testing.T) {
	kept := newExternalAuth(t, "kept", nil)
	deleting := newExternalAuth(t, "removing", func(externalAuth *coreapi.ExternalAuth) {
		now := metav1.Now()
		externalAuth.ServiceProviderProperties.DeletionTimestamp = &now
	})
	syncer, _ := newSyncer(t, deleting, kept)

	require.NoError(t, syncer.SyncOnce(t.Context(), clusterKey()))

	providers := currentServiceProvider(t, syncer).Spec.DesiredHostedCluster.Spec.Configuration.Authentication.OIDCProviders
	require.Equal(t, []string{"kept"}, providerNames(providers))
}

func TestDesiredHostedClusterSortsProviders(t *testing.T) {
	syncer, _ := newSyncer(t, newExternalAuth(t, "zeta", nil), newExternalAuth(t, "alpha", nil))

	require.NoError(t, syncer.SyncOnce(t.Context(), clusterKey()))

	providers := currentServiceProvider(t, syncer).Spec.DesiredHostedCluster.Spec.Configuration.Authentication.OIDCProviders
	require.Equal(t, []string{"alpha", "zeta"}, providerNames(providers))
}

func TestDesiredHostedClusterRejectsUnsupportedConfidentialClient(t *testing.T) {
	externalAuth := newExternalAuth(t, "MyAuth", func(externalAuth *coreapi.ExternalAuth) {
		externalAuth.Properties.Clients = []coreapi.ExternalAuthClientProfile{{
			Component: coreapi.ExternalAuthClientComponentProfile{Name: "other", AuthClientNamespace: "openshift-config"},
			Type:      metadataapi.ExternalAuthClientTypeConfidential,
		}}
	})
	syncer, _ := newSyncer(t, externalAuth)

	err := syncer.SyncOnce(t.Context(), clusterKey())
	require.ErrorContains(t, err, "not supported")
	require.Nil(t, currentServiceProvider(t, syncer).Spec.DesiredHostedCluster.Spec.Configuration)
}

func TestDesiredHostedClusterWaitsForServiceProviderCluster(t *testing.T) {
	syncer := &externalAuthDesiredHostedClusterSyncer{
		externalAuthLister:           &corelistertesting.SliceExternalAuthLister{},
		serviceProviderClusterLister: &corelistertesting.SliceServiceProviderClusterLister{},
	}
	require.NoError(t, syncer.SyncOnce(t.Context(), clusterKey()))
}

func newSyncer(t *testing.T, externalAuths ...*coreapi.ExternalAuth) (*externalAuthDesiredHostedClusterSyncer, *coreapi.ServiceProviderCluster) {
	t.Helper()
	serviceProviderID := metadataapi.Must(azcorearm.ParseResourceID(coreapihelpers.ToServiceProviderClusterResourceIDString(testSubscriptionID, testResourceGroup, testClusterName)))
	serviceProvider := &coreapi.ServiceProviderCluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   serviceProviderID,
			PartitionKey: strings.ToLower(testSubscriptionID),
		},
		Spec: coreapi.ServiceProviderClusterSpec{
			DesiredHostedCluster: &hsv1beta1.HostedCluster{
				Spec: hsv1beta1.HostedClusterSpec{Release: hsv1beta1.Release{Image: testReleaseImage}},
			},
		},
	}
	database, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(t.Context(), []any{serviceProvider})
	require.NoError(t, err)
	return &externalAuthDesiredHostedClusterSyncer{
		resourcesDBClient:            database,
		externalAuthLister:           &corelistertesting.SliceExternalAuthLister{ExternalAuths: externalAuths},
		serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: database},
	}, serviceProvider
}

func newExternalAuth(t *testing.T, name string, mutate func(*coreapi.ExternalAuth)) *coreapi.ExternalAuth {
	t.Helper()
	resourceID, err := coreapihelpers.ToExternalAuthResourceID(testSubscriptionID, testResourceGroup, testClusterName, name)
	require.NoError(t, err)
	externalAuth := &coreapi.ExternalAuth{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID},
		ProxyResource:  coreapi.ProxyResource{Resource: coreapi.Resource{ID: resourceID, Name: name}},
	}
	if mutate != nil {
		mutate(externalAuth)
	}
	return externalAuth
}

func currentServiceProvider(t *testing.T, syncer *externalAuthDesiredHostedClusterSyncer) *coreapi.ServiceProviderCluster {
	t.Helper()
	serviceProvider, err := syncer.resourcesDBClient.ServiceProviderClusters(testSubscriptionID, testResourceGroup, testClusterName).Get(t.Context(), coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	return serviceProvider
}

func clusterKey() controllerutils.HCPClusterKey {
	return controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroup,
		HCPClusterName:    testClusterName,
	}
}

func providerNames(providers []configv1.OIDCProvider) []string {
	names := make([]string, len(providers))
	for i := range providers {
		names[i] = providers[i].Name
	}
	return names
}
