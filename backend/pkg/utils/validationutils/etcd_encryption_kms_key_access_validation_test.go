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

package validationutils

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"

	"github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils/operationtesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
)

// keyVaultEncryptFailureMessage reproduces a ValidAzureKMSConfig message as HyperShift's control-plane-operator
// writes it: its "failed to encrypt data using KMS (key: <name>/<version>): %v" wrapper around the
// azcore.ResponseError returned by the Key Vault encrypt call, rendered here with the vendored azcore.
func keyVaultEncryptFailureMessage(t *testing.T, keyVersion string, statusCode int, body string) string {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, fmt.Sprintf("https://example-kv.vault.azure.net/keys/etcd-kms-key/%s/encrypt", keyVersion), nil)
	require.NoError(t, err, "failed to build Key Vault request")
	response := &http.Response{
		StatusCode: statusCode,
		Status:     fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    request,
	}
	return fmt.Sprintf("failed to encrypt data using KMS (key: etcd-kms-key/%s): %v", keyVersion, azruntime.NewResponseError(response))
}

func TestEtcdEncryptionKMSKeyAccessValidation(t *testing.T) {
	const (
		keyVersion         = "0123456789abcdef0123456789abcdef"
		previousKeyVersion = "fedcba9876543210fedcba9876543210"

		publicAccessDisabledBody = `{"error":{"code":"Forbidden","message":"Public network access is disabled and request is not from a trusted service nor via an approved private link.\r\nCaller: appid=00000000-0000-0000-0000-000000000001;oid=00000000-0000-0000-0000-000000000002\r\nVault: example-kv;location=eastus2","innererror":{"code":"ForbiddenByConnection"}}}`
		rbacDeniedBody           = `{"error":{"code":"Forbidden","message":"Caller is not authorized to perform action on resource.\r\nIf role assignments, deny assignments or role definitions were changed recently, please observe propagation time.","innererror":{"code":"ForbiddenByRbac"}}}`
		keyNotFoundBody          = `{"error":{"code":"KeyNotFound","message":"A key with (name/id) etcd-kms-key was not found in this key vault."}}`

		networkDeniedUserMessage = `The control plane cannot reach etcd encryption key "etcd-kms-key" in Key Vault "example-kv" because the Key Vault denied network access (HTTP 403 ForbiddenByConnection). ` +
			`Clusters created with etcd.dataEncryption.customerManaged.kms.visibility "Public" require the Key Vault to allow public network access. ` +
			`Either allow public network access on the Key Vault, or delete and recreate the cluster with kms.visibility "Private". ` +
			`See https://learn.microsoft.com/en-us/azure/openshift/howto-create-custom-hosted-cluster for setup steps.`
	)
	publicAccessDisabled := keyVaultEncryptFailureMessage(t, keyVersion, http.StatusForbidden, publicAccessDisabledBody)

	tests := []struct {
		name                   string
		keyManagementMode      metadataapi.EtcdDataEncryptionKeyManagementModeType
		visibility             metadataapi.KeyVaultVisibility
		hostedClusterNotCached bool
		readDesireConditions   []metav1.Condition
		kmsCondition           *metav1.Condition
		expectedOutcome        OutcomeType
		expectedReason         string
		expectedUserMessage    string
	}{
		{
			name:              "platform-managed keys are not applicable",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypePlatformManaged,
			expectedOutcome:   OutcomeTypeSkipped,
			expectedReason:    "NotApplicable",
		},
		{
			name:              "private Key Vaults are not evaluated even if the condition is False",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:        metadataapi.KeyVaultVisibilityPrivate,
			kmsCondition: &metav1.Condition{
				Type:    string(v1beta1.ValidAzureKMSConfig),
				Status:  metav1.ConditionFalse,
				Reason:  v1beta1.AzureErrorReason,
				Message: publicAccessDisabled,
			},
			expectedOutcome: OutcomeTypeSkipped,
			expectedReason:  "NotApplicable",
		},
		{
			name:                   "hosted cluster not cached yet",
			keyManagementMode:      metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:             metadataapi.KeyVaultVisibilityPublic,
			hostedClusterNotCached: true,
			expectedOutcome:        OutcomeTypeSkipped,
			expectedReason:         "HostedClusterNotObserved",
		},
		{
			name:              "hosted cluster read not successful",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:        metadataapi.KeyVaultVisibilityPublic,
			readDesireConditions: []metav1.Condition{
				{Type: kubeapplierapi.ConditionTypeSuccessful, Status: metav1.ConditionFalse, Reason: "Failed"},
			},
			kmsCondition: &metav1.Condition{
				Type:    string(v1beta1.ValidAzureKMSConfig),
				Status:  metav1.ConditionFalse,
				Reason:  v1beta1.AzureErrorReason,
				Message: publicAccessDisabled,
			},
			expectedOutcome: OutcomeTypeSkipped,
			expectedReason:  "HostedClusterNotObserved",
		},
		{
			name:              "condition not reported yet",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:        metadataapi.KeyVaultVisibilityPublic,
			expectedOutcome:   OutcomeTypeSkipped,
			expectedReason:    "NoFailureReported",
		},
		{
			name:              "condition True is not reported as passed because it does not identify the evaluated key",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:        metadataapi.KeyVaultVisibilityPublic,
			kmsCondition: &metav1.Condition{
				Type:    string(v1beta1.ValidAzureKMSConfig),
				Status:  metav1.ConditionTrue,
				Reason:  "AsExpected",
				Message: "All is well",
			},
			expectedOutcome: OutcomeTypeSkipped,
			expectedReason:  "NoFailureReported",
		},
		{
			name:              "public network access disabled: the user message carries no Key Vault response text",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:        metadataapi.KeyVaultVisibilityPublic,
			kmsCondition: &metav1.Condition{
				Type:    string(v1beta1.ValidAzureKMSConfig),
				Status:  metav1.ConditionFalse,
				Reason:  v1beta1.AzureErrorReason,
				Message: publicAccessDisabled,
			},
			expectedOutcome:     OutcomeTypeFailed,
			expectedReason:      "KeyVaultNetworkAccessDenied",
			expectedUserMessage: networkDeniedUserMessage,
		},
		{
			name:              "failure reported for a previous key version is not attributed to the current key",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:        metadataapi.KeyVaultVisibilityPublic,
			kmsCondition: &metav1.Condition{
				Type:    string(v1beta1.ValidAzureKMSConfig),
				Status:  metav1.ConditionFalse,
				Reason:  v1beta1.AzureErrorReason,
				Message: keyVaultEncryptFailureMessage(t, previousKeyVersion, http.StatusForbidden, publicAccessDisabledBody),
			},
			expectedOutcome: OutcomeTypeSkipped,
			expectedReason:  "NotCurrentKey",
		},
		{
			name:              "failure reported for a key with the same name and version in another vault is not attributed to the current key",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:        metadataapi.KeyVaultVisibilityPublic,
			kmsCondition: &metav1.Condition{
				Type:    string(v1beta1.ValidAzureKMSConfig),
				Status:  metav1.ConditionFalse,
				Reason:  v1beta1.AzureErrorReason,
				Message: strings.ReplaceAll(publicAccessDisabled, "https://example-kv.", "https://other-kv."),
			},
			expectedOutcome: OutcomeTypeSkipped,
			expectedReason:  "NotCurrentKey",
		},
		{
			name:              "authorization failures are not attributed to the customer because they can be transient",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:        metadataapi.KeyVaultVisibilityPublic,
			kmsCondition: &metav1.Condition{
				Type:    string(v1beta1.ValidAzureKMSConfig),
				Status:  metav1.ConditionFalse,
				Reason:  v1beta1.AzureErrorReason,
				Message: keyVaultEncryptFailureMessage(t, keyVersion, http.StatusForbidden, rbacDeniedBody),
			},
			expectedOutcome: OutcomeTypeSkipped,
			expectedReason:  "NotAttributable",
		},
		{
			name:              "key not found is not reported by this validation",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:        metadataapi.KeyVaultVisibilityPublic,
			kmsCondition: &metav1.Condition{
				Type:    string(v1beta1.ValidAzureKMSConfig),
				Status:  metav1.ConditionFalse,
				Reason:  v1beta1.AzureErrorReason,
				Message: keyVaultEncryptFailureMessage(t, keyVersion, http.StatusNotFound, keyNotFoundBody),
			},
			expectedOutcome: OutcomeTypeSkipped,
			expectedReason:  "NotAttributable",
		},
		{
			name:              "platform credential failures are not attributed to the customer",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:        metadataapi.KeyVaultVisibilityPublic,
			kmsCondition: &metav1.Condition{
				Type:    string(v1beta1.ValidAzureKMSConfig),
				Status:  metav1.ConditionFalse,
				Reason:  v1beta1.InvalidAzureCredentialsReason,
				Message: publicAccessDisabled,
			},
			expectedOutcome: OutcomeTypeSkipped,
			expectedReason:  "NotAttributable",
		},
		{
			name:              "403 without a Key Vault error body is not attributed to the customer",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:        metadataapi.KeyVaultVisibilityPublic,
			kmsCondition: &metav1.Condition{
				Type:    string(v1beta1.ValidAzureKMSConfig),
				Status:  metav1.ConditionFalse,
				Reason:  v1beta1.AzureErrorReason,
				Message: keyVaultEncryptFailureMessage(t, keyVersion, http.StatusForbidden, ""),
			},
			expectedOutcome: OutcomeTypeSkipped,
			expectedReason:  "NotAttributable",
		},
		{
			name:              "messages without a Key Vault response are not attributed to the customer",
			keyManagementMode: metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
			visibility:        metadataapi.KeyVaultVisibilityPublic,
			kmsCondition: &metav1.Condition{
				Type:    string(v1beta1.ValidAzureKMSConfig),
				Status:  metav1.ConditionFalse,
				Reason:  v1beta1.AzureErrorReason,
				Message: "failed to encrypt data using KMS (key: etcd-kms-key/" + keyVersion + "): Post \"https://example-kv.vault.azure.net/keys\": context deadline exceeded",
			},
			expectedOutcome: OutcomeTypeSkipped,
			expectedReason:  "NotAttributable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &coreapi.Cluster{
				TrackedResource: coreapi.TrackedResource{
					Resource: coreapi.Resource{
						ID: mustParseResourceID(fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/%s",
							operationtesting.TestSubscriptionID, operationtesting.TestResourceGroupName, operationtesting.TestClusterName)),
					},
				},
			}
			cluster.CustomerProperties.Etcd.DataEncryption.KeyManagementMode = tt.keyManagementMode
			if tt.keyManagementMode == metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged {
				cluster.CustomerProperties.Etcd.DataEncryption.CustomerManaged = &coreapi.CustomerManagedEncryptionProfile{
					EncryptionType: metadataapi.CustomerManagedEncryptionTypeKMS,
					Kms: &coreapi.KmsEncryptionProfile{
						Visibility: tt.visibility,
						ActiveKey: coreapi.KmsKey{
							Name:      "etcd-kms-key",
							VaultName: "example-kv",
							Version:   keyVersion,
						},
					},
				}
			}

			var readDesires []*kubeapplierapi.ReadDesire
			if !tt.hostedClusterNotCached {
				hostedCluster := &v1beta1.HostedCluster{}
				if tt.kmsCondition != nil {
					hostedCluster.Status.Conditions = []metav1.Condition{*tt.kmsCondition}
				}
				readDesires = append(readDesires, operationtesting.NewHostedClusterReadDesire(t, hostedCluster, tt.readDesireConditions...))
			}
			validation := NewEtcdEncryptionKMSKeyAccessValidation(&kubeapplierlistertesting.SliceReadDesireLister{Desires: readDesires})

			result := validation.Validate(context.Background(), testSubscription(), cluster)

			require.NoError(t, result.Validate(), "validation returned a malformed result")
			assert.Equal(t, tt.expectedOutcome, result.Outcome.Type, "unexpected outcome; internal message: %s", result.InternalMessage())
			assert.Equal(t, tt.expectedReason, result.Reason(), "unexpected reason")
			if tt.expectedUserMessage != "" {
				assert.Equal(t, tt.expectedUserMessage, result.ToCondition(validation.Name()).Message, "unexpected user message")
			}
		})
	}
}
