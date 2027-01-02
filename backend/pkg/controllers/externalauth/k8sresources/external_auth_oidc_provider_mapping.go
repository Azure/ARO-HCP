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
	"fmt"
	"strings"

	configv1 "github.com/openshift/api/config/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// mapToOpenShiftConfigV1OIDCProviders maps external auths onto the HostedCluster OIDC provider
// list. An external auth with a deletion timestamp is omitted, which removes
// its provider.
func mapToOpenShiftConfigV1OIDCProviders(externalAuths []*coreapi.ExternalAuth) ([]configv1.OIDCProvider, error) {
	providers := make([]configv1.OIDCProvider, 0, len(externalAuths))
	for _, externalAuth := range externalAuths {
		if externalAuth.ServiceProviderProperties.DeletionTimestamp != nil {
			continue
		}
		provider, err := mapToOpenShiftConfigV1OIDCProvider(externalAuth)
		if err != nil {
			return nil, utils.TrackError(err)
		}
		providers = append(providers, provider)
	}
	return providers, nil
}

func mapToOpenShiftConfigV1OIDCProvider(externalAuth *coreapi.ExternalAuth) (configv1.OIDCProvider, error) {
	clients, err := mapToOpenShiftConfigV1OIDCClientConfigs(externalAuth)
	if err != nil {
		return configv1.OIDCProvider{}, utils.TrackError(err)
	}
	claimMappings, err := mapToOpenShiftConfigV1TokenClaimMappings(externalAuth.Properties.Claim)
	if err != nil {
		return configv1.OIDCProvider{}, utils.TrackError(err)
	}
	validationRules, err := mapToOpenShiftConfigV1TokenClaimValidationRules(externalAuth.Properties.Claim.ValidationRules)
	if err != nil {
		return configv1.OIDCProvider{}, utils.TrackError(err)
	}
	provider := configv1.OIDCProvider{
		Name:                 strings.ToLower(externalAuth.Name),
		Issuer:               mapToOpenShiftConfigV1TokenIssuer(externalAuth),
		OIDCClients:          clients,
		ClaimMappings:        claimMappings,
		ClaimValidationRules: validationRules,
	}
	return provider, nil
}

func mapToOpenShiftConfigV1TokenIssuer(externalAuth *coreapi.ExternalAuth) configv1.TokenIssuer {
	issuer := configv1.TokenIssuer{URL: externalAuth.Properties.Issuer.URL}
	if IssuerCAConfigMapRequired(externalAuth) {
		issuer.CertificateAuthority.Name = IssuerCAConfigMapObjectName(externalAuth.Name)
	}
	if len(externalAuth.Properties.Issuer.Audiences) == 0 {
		return issuer
	}
	issuer.Audiences = make([]configv1.TokenAudience, len(externalAuth.Properties.Issuer.Audiences))
	for i, audience := range externalAuth.Properties.Issuer.Audiences {
		issuer.Audiences[i] = configv1.TokenAudience(audience)
	}
	return issuer
}

func mapToOpenShiftConfigV1OIDCClientConfigs(externalAuth *coreapi.ExternalAuth) ([]configv1.OIDCClientConfig, error) {
	if len(externalAuth.Properties.Clients) == 0 {
		return nil, nil
	}
	clients := make([]configv1.OIDCClientConfig, 0, len(externalAuth.Properties.Clients))
	for _, client := range externalAuth.Properties.Clients {
		oidcClient := configv1.OIDCClientConfig{
			ClientID:           client.ClientID,
			ComponentName:      client.Component.Name,
			ComponentNamespace: client.Component.AuthClientNamespace,
		}
		secretName, wanted, err := ConfidentialClientSecretObjectName(externalAuth.Name, client)
		if err != nil {
			return nil, utils.TrackError(err)
		}
		if wanted {
			oidcClient.ClientSecret.Name = secretName
		}
		for _, scope := range client.ExtraScopes {
			if len(scope) == 0 {
				continue
			}
			oidcClient.ExtraScopes = append(oidcClient.ExtraScopes, scope)
		}
		clients = append(clients, oidcClient)
	}
	return clients, nil
}

func mapToOpenShiftConfigV1TokenClaimMappings(claim coreapi.ExternalAuthClaimProfile) (configv1.TokenClaimMappings, error) {
	prefixPolicy, err := mapToOpenShiftConfigV1UsernamePrefixPolicy(claim.Mappings.Username.PrefixPolicy)
	if err != nil {
		return configv1.TokenClaimMappings{}, utils.TrackError(err)
	}
	mappings := configv1.TokenClaimMappings{
		Username: configv1.UsernameClaimMapping{
			Claim:        claim.Mappings.Username.Claim,
			PrefixPolicy: prefixPolicy,
		},
	}
	if claim.Mappings.Username.PrefixPolicy == metadataapi.UsernameClaimPrefixPolicyPrefix {
		mappings.Username.Prefix = &configv1.UsernamePrefix{PrefixString: claim.Mappings.Username.Prefix}
	}
	if claim.Mappings.Groups != nil {
		mappings.Groups = configv1.PrefixedClaimMapping{
			TokenClaimMapping: configv1.TokenClaimMapping{Claim: claim.Mappings.Groups.Claim},
			Prefix:            claim.Mappings.Groups.Prefix,
		}
	}
	return mappings, nil
}

func mapToOpenShiftConfigV1UsernamePrefixPolicy(policy metadataapi.UsernameClaimPrefixPolicy) (configv1.UsernamePrefixPolicy, error) {
	switch policy {
	case metadataapi.UsernameClaimPrefixPolicyPrefix:
		return configv1.Prefix, nil
	case metadataapi.UsernameClaimPrefixPolicyNoPrefix:
		return configv1.NoPrefix, nil
	case metadataapi.UsernameClaimPrefixPolicyNone, "":
		return configv1.NoOpinion, nil
	default:
		return "", utils.TrackError(fmt.Errorf("unsupported username prefix policy %q", policy))
	}
}

func mapToOpenShiftConfigV1TokenClaimValidationRules(rules []coreapi.TokenClaimValidationRule) ([]configv1.TokenClaimValidationRule, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	out := make([]configv1.TokenClaimValidationRule, 0, len(rules))
	for i, rule := range rules {
		if rule.Type != metadataapi.TokenValidationRuleTypeRequiredClaim {
			return nil, utils.TrackError(fmt.Errorf("external auth validation rule[%d] has unsupported type %q", i, rule.Type))
		}
		out = append(out, configv1.TokenClaimValidationRule{
			Type: configv1.TokenValidationRuleTypeRequiredClaim,
			RequiredClaim: &configv1.TokenRequiredClaim{
				Claim:         rule.RequiredClaim.Claim,
				RequiredValue: rule.RequiredClaim.RequiredValue,
			},
		})
	}
	return out, nil
}
