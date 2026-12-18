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
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configv1 "github.com/openshift/api/config/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
)

func TestMapToOpenShiftConfigV1OIDCProviders(t *testing.T) {
	now := metav1.Now()
	deleting := mappingExternalAuth("removing", func(externalAuth *coreapi.ExternalAuth) {
		externalAuth.ServiceProviderProperties.DeletionTimestamp = &now
		externalAuth.Properties.Clients = []coreapi.ExternalAuthClientProfile{unsupportedConfidentialClient()}
	})
	kept := mappingExternalAuth("Kept", nil)
	later := mappingExternalAuth("zeta", nil)

	providers, err := mapToOpenShiftConfigV1OIDCProviders([]*coreapi.ExternalAuth{deleting, later, kept})
	require.NoError(t, err, "deleting external auth is omitted before it is mapped")
	require.Equal(t, []string{"zeta", "kept"}, providerNames(providers))

	_, err = mapToOpenShiftConfigV1OIDCProviders([]*coreapi.ExternalAuth{mappingExternalAuth("bad", func(externalAuth *coreapi.ExternalAuth) {
		externalAuth.Properties.Clients = []coreapi.ExternalAuthClientProfile{unsupportedConfidentialClient()}
	})})
	require.ErrorContains(t, err, "not supported")

	providers, err = mapToOpenShiftConfigV1OIDCProviders(nil)
	require.NoError(t, err, "no external auths")
	require.Empty(t, providers)
}

func TestMapToOpenShiftConfigV1OIDCProvider(t *testing.T) {
	externalAuth := mappingExternalAuth("MyAuth", func(externalAuth *coreapi.ExternalAuth) {
		externalAuth.Properties = coreapi.ExternalAuthProperties{
			Issuer: coreapi.TokenIssuerProfile{
				URL:       "https://issuer.example.com",
				Audiences: []string{"aud1", "aud2"},
				CA:        "pem-ca",
			},
			Clients: []coreapi.ExternalAuthClientProfile{
				{
					Component:   consoleComponent(),
					ClientID:    "console-client",
					ExtraScopes: []string{"email", ""},
					Type:        metadataapi.ExternalAuthClientTypeConfidential,
				},
				{
					Component:   consoleComponent(),
					ClientID:    "public-client",
					ExtraScopes: []string{""},
					Type:        metadataapi.ExternalAuthClientTypePublic,
				},
			},
			Claim: coreapi.ExternalAuthClaimProfile{
				Mappings: coreapi.TokenClaimMappingsProfile{
					Username: coreapi.UsernameClaimProfile{
						Claim:        "email",
						Prefix:       "oidc:",
						PrefixPolicy: metadataapi.UsernameClaimPrefixPolicyPrefix,
					},
					Groups: &coreapi.GroupClaimProfile{Claim: "groups", Prefix: "group:"},
				},
				ValidationRules: []coreapi.TokenClaimValidationRule{{
					Type:          metadataapi.TokenValidationRuleTypeRequiredClaim,
					RequiredClaim: coreapi.TokenRequiredClaim{Claim: "hd", RequiredValue: "example.com"},
				}},
			},
		}
	})

	provider, err := mapToOpenShiftConfigV1OIDCProvider(externalAuth)
	require.NoError(t, err)
	require.Equal(t, configv1.OIDCProvider{
		Name: "myauth",
		Issuer: configv1.TokenIssuer{
			URL: "https://issuer.example.com",
			CertificateAuthority: configv1.ConfigMapNameReference{
				Name: "myauth-ca",
			},
			Audiences: []configv1.TokenAudience{"aud1", "aud2"},
		},
		OIDCClients: []configv1.OIDCClientConfig{
			{
				ComponentName:      coreapi.ExternalAuthConsoleClientComponentName,
				ComponentNamespace: coreapi.ExternalAuthConsoleClientComponentNamespace,
				ClientID:           "console-client",
				ClientSecret:       configv1.SecretNameReference{Name: "myauth-console-openshift-console"},
				ExtraScopes:        []string{"email"},
			},
			{
				ComponentName:      coreapi.ExternalAuthConsoleClientComponentName,
				ComponentNamespace: coreapi.ExternalAuthConsoleClientComponentNamespace,
				ClientID:           "public-client",
			},
		},
		ClaimMappings: configv1.TokenClaimMappings{
			Username: configv1.UsernameClaimMapping{
				Claim:        "email",
				Prefix:       &configv1.UsernamePrefix{PrefixString: "oidc:"},
				PrefixPolicy: configv1.Prefix,
			},
			Groups: configv1.PrefixedClaimMapping{
				TokenClaimMapping: configv1.TokenClaimMapping{Claim: "groups"},
				Prefix:            "group:",
			},
		},
		ClaimValidationRules: []configv1.TokenClaimValidationRule{{
			Type: configv1.TokenValidationRuleTypeRequiredClaim,
			RequiredClaim: &configv1.TokenRequiredClaim{
				Claim:         "hd",
				RequiredValue: "example.com",
			},
		}},
	}, provider)
}

func TestMapToOpenShiftConfigV1TokenIssuer(t *testing.T) {
	t.Run("url only", func(t *testing.T) {
		issuer := mapToOpenShiftConfigV1TokenIssuer(mappingExternalAuth("MyAuth", func(externalAuth *coreapi.ExternalAuth) {
			externalAuth.Properties.Issuer.URL = "https://issuer.example.com"
		}))
		require.Equal(t, configv1.TokenIssuer{URL: "https://issuer.example.com"}, issuer)
		require.Empty(t, issuer.CertificateAuthority.Name)
		require.Nil(t, issuer.Audiences)
	})

	t.Run("issuer ca and audiences", func(t *testing.T) {
		issuer := mapToOpenShiftConfigV1TokenIssuer(mappingExternalAuth("MyAuth", func(externalAuth *coreapi.ExternalAuth) {
			externalAuth.Properties.Issuer = coreapi.TokenIssuerProfile{
				URL:       "https://issuer.example.com",
				CA:        "pem-ca",
				Audiences: []string{"aud1"},
			}
		}))
		require.Equal(t, "myauth-ca", issuer.CertificateAuthority.Name)
		require.Equal(t, []configv1.TokenAudience{"aud1"}, issuer.Audiences)
	})
}

func TestMapToOpenShiftConfigV1OIDCClientConfigs(t *testing.T) {
	t.Run("no clients", func(t *testing.T) {
		clients, err := mapToOpenShiftConfigV1OIDCClientConfigs(mappingExternalAuth("MyAuth", nil))
		require.NoError(t, err)
		require.Nil(t, clients)
	})

	t.Run("unsupported confidential client", func(t *testing.T) {
		_, err := mapToOpenShiftConfigV1OIDCClientConfigs(mappingExternalAuth("MyAuth", func(externalAuth *coreapi.ExternalAuth) {
			externalAuth.Properties.Clients = []coreapi.ExternalAuthClientProfile{unsupportedConfidentialClient()}
		}))
		require.ErrorContains(t, err, "not supported")
	})
}

func TestMapToOpenShiftConfigV1TokenClaimMappings(t *testing.T) {
	tests := []struct {
		name     string
		username coreapi.UsernameClaimProfile
		groups   *coreapi.GroupClaimProfile
		want     configv1.TokenClaimMappings
	}{
		{
			name: "prefix",
			username: coreapi.UsernameClaimProfile{
				Claim:        "email",
				Prefix:       "oidc:",
				PrefixPolicy: metadataapi.UsernameClaimPrefixPolicyPrefix,
			},
			want: configv1.TokenClaimMappings{Username: configv1.UsernameClaimMapping{
				Claim:        "email",
				Prefix:       &configv1.UsernamePrefix{PrefixString: "oidc:"},
				PrefixPolicy: configv1.Prefix,
			}},
		},
		{
			name: "no prefix ignores a prefix string",
			username: coreapi.UsernameClaimProfile{
				Claim:        "sub",
				Prefix:       "ignored",
				PrefixPolicy: metadataapi.UsernameClaimPrefixPolicyNoPrefix,
			},
			groups: &coreapi.GroupClaimProfile{Claim: "groups", Prefix: "group:"},
			want: configv1.TokenClaimMappings{
				Username: configv1.UsernameClaimMapping{Claim: "sub", PrefixPolicy: configv1.NoPrefix},
				Groups: configv1.PrefixedClaimMapping{
					TokenClaimMapping: configv1.TokenClaimMapping{Claim: "groups"},
					Prefix:            "group:",
				},
			},
		},
		{
			name:     "none is no opinion",
			username: coreapi.UsernameClaimProfile{Claim: "sub", PrefixPolicy: metadataapi.UsernameClaimPrefixPolicyNone},
			want:     configv1.TokenClaimMappings{Username: configv1.UsernameClaimMapping{Claim: "sub", PrefixPolicy: configv1.NoOpinion}},
		},
		{
			name:     "empty policy is no opinion",
			username: coreapi.UsernameClaimProfile{Claim: "sub"},
			want:     configv1.TokenClaimMappings{Username: configv1.UsernameClaimMapping{Claim: "sub", PrefixPolicy: configv1.NoOpinion}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mappings, err := mapToOpenShiftConfigV1TokenClaimMappings(coreapi.ExternalAuthClaimProfile{
				Mappings: coreapi.TokenClaimMappingsProfile{Username: tt.username, Groups: tt.groups},
			})
			require.NoError(t, err)
			require.Equal(t, tt.want, mappings)
		})
	}

	_, err := mapToOpenShiftConfigV1TokenClaimMappings(coreapi.ExternalAuthClaimProfile{
		Mappings: coreapi.TokenClaimMappingsProfile{Username: coreapi.UsernameClaimProfile{PrefixPolicy: "Other"}},
	})
	require.ErrorContains(t, err, `unsupported username prefix policy "Other"`)
}

func TestMapToOpenShiftConfigV1TokenClaimValidationRules(t *testing.T) {
	rules, err := mapToOpenShiftConfigV1TokenClaimValidationRules(nil)
	require.NoError(t, err)
	require.Nil(t, rules)

	rules, err = mapToOpenShiftConfigV1TokenClaimValidationRules([]coreapi.TokenClaimValidationRule{{
		Type:          metadataapi.TokenValidationRuleTypeRequiredClaim,
		RequiredClaim: coreapi.TokenRequiredClaim{Claim: "hd", RequiredValue: "example.com"},
	}})
	require.NoError(t, err)
	require.Equal(t, []configv1.TokenClaimValidationRule{{
		Type:          configv1.TokenValidationRuleTypeRequiredClaim,
		RequiredClaim: &configv1.TokenRequiredClaim{Claim: "hd", RequiredValue: "example.com"},
	}}, rules)

	_, err = mapToOpenShiftConfigV1TokenClaimValidationRules([]coreapi.TokenClaimValidationRule{
		{Type: metadataapi.TokenValidationRuleTypeRequiredClaim},
		{Type: "Nope"},
	})
	require.ErrorContains(t, err, `validation rule[1] has unsupported type "Nope"`)
}

func mappingExternalAuth(name string, mutate func(*coreapi.ExternalAuth)) *coreapi.ExternalAuth {
	externalAuth := &coreapi.ExternalAuth{
		ProxyResource: coreapi.ProxyResource{Resource: coreapi.Resource{Name: name}},
	}
	if mutate != nil {
		mutate(externalAuth)
	}
	return externalAuth
}

func consoleComponent() coreapi.ExternalAuthClientComponentProfile {
	return coreapi.ExternalAuthClientComponentProfile{
		Name:                coreapi.ExternalAuthConsoleClientComponentName,
		AuthClientNamespace: coreapi.ExternalAuthConsoleClientComponentNamespace,
	}
}

func unsupportedConfidentialClient() coreapi.ExternalAuthClientProfile {
	return coreapi.ExternalAuthClientProfile{
		Component: coreapi.ExternalAuthClientComponentProfile{Name: "other", AuthClientNamespace: "openshift-config"},
		Type:      metadataapi.ExternalAuthClientTypeConfidential,
	}
}
