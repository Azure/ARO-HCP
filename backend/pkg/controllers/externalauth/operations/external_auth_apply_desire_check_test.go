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
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	operationtesting "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils/operationtesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
)

func TestExternalAuthApplyDesireChecks(t *testing.T) {
	testCases := []struct {
		name           string
		issuerCA       string
		clientType     metadataapi.ExternalAuthClientType
		confidential   bool
		includeDesire  bool
		cachedIssuerCA string
		applied        bool
		wantState      coreapi.ProvisioningState
		wantMessage    string
	}{
		{
			name:        "issuer certificate authority is absent",
			issuerCA:    "pem-ca",
			wantState:   coreapi.ProvisioningStateProvisioning,
			wantMessage: "Waiting for the issuer certificate authority to be configured.",
		},
		{
			name:           "issuer certificate authority is not applied",
			issuerCA:       "pem-ca",
			includeDesire:  true,
			cachedIssuerCA: "pem-ca",
			wantState:      coreapi.ProvisioningStateProvisioning,
			wantMessage:    "Waiting for the issuer certificate authority to be configured.",
		},
		{
			name:           "issuer certificate authority matches the applied desire",
			issuerCA:       "pem-ca",
			includeDesire:  true,
			cachedIssuerCA: "pem-ca",
			applied:        true,
			wantState:      coreapi.ProvisioningStateSucceeded,
		},
		{
			name:           "issuer certificate authority changed since the desire was applied",
			issuerCA:       "new-pem-ca",
			includeDesire:  true,
			cachedIssuerCA: "pem-ca",
			applied:        true,
			wantState:      coreapi.ProvisioningStateProvisioning,
			wantMessage:    "Waiting for the issuer certificate authority to be configured.",
		},
		{
			name:           "updated issuer certificate authority matches the applied desire",
			issuerCA:       "new-pem-ca",
			includeDesire:  true,
			cachedIssuerCA: "new-pem-ca",
			applied:        true,
			wantState:      coreapi.ProvisioningStateSucceeded,
		},
		{
			name:           "cleared issuer certificate authority waits for removal",
			includeDesire:  true,
			cachedIssuerCA: "pem-ca",
			applied:        true,
			wantState:      coreapi.ProvisioningStateProvisioning,
			wantMessage:    "Waiting for the issuer certificate authority to be removed.",
		},
		{
			name:      "cleared issuer certificate authority is gone",
			wantState: coreapi.ProvisioningStateSucceeded,
		},
		{
			name:          "confidential client secret is applied",
			clientType:    metadataapi.ExternalAuthClientTypeConfidential,
			confidential:  true,
			includeDesire: true,
			applied:       true,
			wantState:     coreapi.ProvisioningStateSucceeded,
		},
		{
			name:          "public client waits for the secret to be removed",
			clientType:    metadataapi.ExternalAuthClientTypePublic,
			confidential:  true,
			includeDesire: true,
			applied:       true,
			wantState:     coreapi.ProvisioningStateUpdating,
			wantMessage:   "Waiting for the client secret to be removed.",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			externalAuth := operationtesting.NewExternalAuthTestFixture().NewExternalAuth()
			externalAuth.Properties.Issuer.CA = tc.issuerCA
			if len(tc.clientType) != 0 {
				externalAuth.Properties.Clients = []coreapi.ExternalAuthClientProfile{{
					Component: coreapi.ExternalAuthClientComponentProfile{
						Name:                coreapi.ExternalAuthConsoleClientComponentName,
						AuthClientNamespace: coreapi.ExternalAuthConsoleClientComponentNamespace,
					},
					Type: tc.clientType,
				}}
			}
			waitingState := coreapi.ProvisioningStateProvisioning
			payload := externalAuth
			desireName := kubeapplierhelpers.ExternalAuthIssuerCertificateAuthorityConfigMapDesireName
			if tc.confidential {
				waitingState = coreapi.ProvisioningStateUpdating
				desireName = kubeapplierhelpers.ExternalAuthConfidentialClientSecretDesireName
			} else if tc.includeDesire {
				cached := *externalAuth
				cached.Properties.Issuer.CA = tc.cachedIssuerCA
				payload = &cached
			}
			var desires []*kubeapplierapi.ApplyDesire
			if tc.includeDesire {
				desire := successfullyAppliedExternalAuthApplyDesire(payload, desireName)
				if !tc.applied {
					desire.Status.Conditions = nil
				}
				desires = []*kubeapplierapi.ApplyDesire{desire}
			}
			lister := &corelistertesting.SliceExternalAuthLister{ExternalAuths: []*coreapi.ExternalAuth{externalAuth}}
			state, err := externalAuthApplyDesireStatus(t, externalAuth, lister, desires, tc.confidential, waitingState)
			require.NoError(t, err)
			require.Equal(t, tc.wantState, state.ProvisioningState)
			require.Equal(t, tc.wantMessage, state.Message)
		})
	}
}

func externalAuthApplyDesireStatus(t *testing.T, externalAuth *coreapi.ExternalAuth, lister *corelistertesting.SliceExternalAuthLister, desires []*kubeapplierapi.ApplyDesire, confidential bool, waitingState coreapi.ProvisioningState) (*operationbase.OperationState, error) {
	t.Helper()
	applyDesires := &kubeapplierlistertesting.SliceApplyDesireLister{Desires: desires}
	if confidential {
		return newExternalAuthConfidentialClientSecretCheck[*struct{}](lister, applyDesires, waitingState).CalculateOperationStatus(t.Context(), &coreapi.Operation{ExternalID: externalAuth.ID}, nil)
	}
	return newExternalAuthIssuerCertificateAuthorityConfigMapCheck[*struct{}](lister, applyDesires, waitingState).CalculateOperationStatus(t.Context(), &coreapi.Operation{ExternalID: externalAuth.ID}, nil)
}
