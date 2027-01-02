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

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"

	hcpsdk20261001 "github.com/Azure/ARO-HCP/test/sdk/v20261001/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	"github.com/Azure/ARO-HCP/test/util/timing"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

var _ = Describe("Cluster Etcd Managed HSM Encryption", func() {
	It("should create a cluster with Managed HSM keyVaultType",
		labels.RequireNothing,
		labels.Critical,
		labels.Positive,
		labels.AroRpApiCompatible,
		labels.Slow,
		labels.CreateCluster,
		labels.MIContainers(1),
		labels.StartPriority(70),
		func(ctx context.Context) {
			const customerClusterName = "etcd-mhsm"

			tc := framework.NewTestContext()

			By("probing v20261001 API availability before creating any Azure resources")
			probePager := tc.Get20261001ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient().NewListBySubscriptionPager(nil)
			_, probeErr := probePager.NextPage(ctx)
			Expect(probeErr).NotTo(HaveOccurred(), "failed to probe v20261001 API availability")

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "etcd-mhsm", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for etcd mHSM test")

			By("generating security domain quorum certificates for Managed HSM activation")
			certDir := GinkgoT().TempDir()
			wrappingCertPaths, err := generateMHSMSecurityDomainCertificates(certDir)
			Expect(err).NotTo(HaveOccurred(), "failed to generate mHSM security domain certificates")

			By("resolving the deploying principal for Managed HSM admin access")
			deployerIdentity, err := tc.GetCurrentAzureIdentityDetails(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve deploying principal identity")
			Expect(deployerIdentity.ObjectID).NotTo(BeEmpty(), "deploying principal object ID was empty")

			// The customer resources do not depend on the Managed HSM: the cluster network and
			// identities are separate deployments in the same resource group, and the HSM only
			// supplies the KMS key. Deploying them alongside the HSM keeps the customer-resources
			// deployment off the path of the HSM provisioning and activation waits.
			By("creating cluster parameters")
			clusterParams := framework.NewDefaultClusterParams20261001()
			clusterParams.ClusterName = customerClusterName
			clusterParams.ManagedResourceGroupName = framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			// Managed HSM etcd encryption requires OCP >= 4.22
			openshiftVersionID, err := framework.PickAtLeastOpenshiftVersionId(clusterParams.OpenshiftVersionId, "4.22")
			// If the default is nightly which isn't >= 4.22, skip this test with an explanation.
			// Log the reason before calling Skip: Skip() stores its message internally and the
			// Ginkgo reporter only emits file:line in verbose mode, never the message text itself.
			if framework.IsIncompatibleNightlyVersionError(err) {
				skipMsg := fmt.Sprintf("etcd mHSM encryption requires OCP >= 4.22, but default version %q does not satisfy it: %v", clusterParams.OpenshiftVersionId, err)
				GinkgoLogr.Info(skipMsg)
				Skip(skipMsg)
			}
			Expect(err).NotTo(HaveOccurred(), "failed to select OpenShift version >= 4.22 for etcd mHSM encryption (default version: %q)", clusterParams.OpenshiftVersionId)
			clusterParams.OpenshiftVersionId = openshiftVersionID
			// KMS requires VNet integration; DisableSwift=false provides vnetIntegrationSubnetId (see test/e2e/README.md).
			clusterParams.DisableSwift = false

			By("deploying cluster customer resources alongside the Managed HSM")
			type customerResourcesResult struct {
				clusterParams framework.ClusterParams20261001
				err           error
			}
			customerResourcesCtx, cancelCustomerResources := context.WithCancel(ctx)
			customerResourcesDone := make(chan customerResourcesResult, 1)
			customerResourcesStopped := make(chan struct{})
			// Cancel the deployment and wait for its worker before the spec ends, so it cannot
			// outlive the spec or record deployments and timing spans while framework cleanup runs.
			defer func() {
				cancelCustomerResources()
				<-customerResourcesStopped
			}()
			go func() {
				defer close(customerResourcesStopped)
				params, deployErr := tc.CreateClusterCustomerResources20261001(customerResourcesCtx,
					resourceGroup,
					clusterParams,
					map[string]interface{}{},
					TestArtifactsFS,
					framework.RBACScopeResourceGroup,
				)
				customerResourcesDone <- customerResourcesResult{clusterParams: params, err: deployErr}
			}()

			By("deploying an un-activated Managed HSM with the test principal as initial administrator")
			keyName := "etcd-cmk"
			mhsmDeploymentName := fmt.Sprintf("mhsm-deploy-%s", customerClusterName)
			Expect(resourceGroup.ID).NotTo(BeNil(), "test resource group ID was nil")

			hsmName, mhsmURL, err := deployMHSMWithRetry(ctx, *resourceGroup.ID, mhsmDeploymentName, 30*time.Second,
				func(ctx context.Context, deploymentName, hsmName string) (*armresources.DeploymentExtended, error) {
					return tc.CreateBicepTemplateAndWait(ctx,
						framework.WithTemplateFromFS(TestArtifactsFS, "test-artifacts/generated-test-artifacts/managed-hsm-bootstrap.json"),
						framework.WithDeploymentName(deploymentName),
						framework.WithScope(framework.BicepDeploymentScopeResourceGroup),
						framework.WithClusterResourceGroup(*resourceGroup.Name),
						framework.WithParameters(map[string]interface{}{
							"hsmName":                   hsmName,
							"location":                  tc.Location(),
							"adminObjectIds":            []interface{}{deployerIdentity.ObjectID},
							"enablePurgeProtection":     false,
							"softDeleteRetentionInDays": 7,
						}),
						framework.WithTimeout(mhsmDeploymentTimeout),
						// Customer-side resource: a transient Azure-internal error must not fail the spec.
						framework.WithResubmitOnAzureInternalError(true),
					)
				},
				func(ctx context.Context, deploymentName string) ([]*armresources.DeploymentOperation, error) {
					return framework.ListAllOperations(ctx,
						tc.GetARMResourcesClientFactoryOrDie(ctx).NewDeploymentOperationsClient(),
						*resourceGroup.Name, deploymentName, time.Minute)
				},
			)
			Expect(err).NotTo(HaveOccurred(), "failed to deploy Managed HSM")

			// Activation runs from the test process rather than an ARM deploymentScript, whose
			// Azure Container Instance intermittently never starts (AROSLSRE-2510). The download
			// returns before ARM reports the HSM as Active, so once a download has succeeded the
			// loop only polls the status instead of downloading the security domain again.
			By("activating the Managed HSM by downloading its security domain")
			// The HSM lives in the test's customer subscription, which may differ from the az CLI default.
			subscriptionID, err := tc.SubscriptionID(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve test subscription ID")
			const activationTimeout = time.Hour
			activationCtx, cancelActivation := context.WithTimeout(ctx, activationTimeout)
			defer cancelActivation()
			activationAttempt := 0
			securityDomainDownloaded := false
			Eventually(func() error {
				status, statusErr := mhsmActivationStatus(activationCtx, subscriptionID, *resourceGroup.Name, hsmName)
				if statusErr != nil {
					return statusErr
				}
				if status == mhsmActivationStatusActive {
					return nil
				}
				if securityDomainDownloaded {
					return fmt.Errorf("security domain downloaded; activation status is %q, waiting for %q", status, mhsmActivationStatusActive)
				}
				activationAttempt++
				securityDomainFile := filepath.Join(certDir, fmt.Sprintf("security-domain-%d.json", activationAttempt))
				if downloadErr := downloadMHSMSecurityDomain(activationCtx, subscriptionID, hsmName, securityDomainFile, wrappingCertPaths, 2); downloadErr != nil {
					return fmt.Errorf("activation attempt %d (status %q): %w", activationAttempt, status, downloadErr)
				}
				securityDomainDownloaded = true
				return fmt.Errorf("security domain downloaded on attempt %d; waiting for activation status %q", activationAttempt, mhsmActivationStatusActive)
			}).WithContext(activationCtx).WithTimeout(activationTimeout).WithPolling(30*time.Second).
				Should(Succeed(), "failed to activate Managed HSM %s", hsmName)
			cancelActivation()
			GinkgoLogr.Info("Managed HSM activated", "hsmName", hsmName, "attempts", activationAttempt)

			// Detect the deployer's principal type so local User accounts and Prow's ServicePrincipal both work.
			deployerPrincipalType := "ServicePrincipal"
			if deployerIdentity.PrincipalType == framework.PrincipalTypeDSTSUser {
				deployerPrincipalType = "User"
			}

			// grantMHSMCryptoUser grants a principal the "Managed HSM Crypto User" role at the given
			// mHSM data-plane scope. mHSM has its own per-HSM data-plane RBAC, so a subscription-scope
			// grant cannot cover this HSM. Retried because the data plane of a freshly activated
			// HSM can briefly reject role assignments.
			grantMHSMCryptoUser := func(principalID, principalType, scope string) {
				Eventually(func() error {
					return ensureMHSMCryptoUser(ctx, subscriptionID, hsmName, principalID, principalType, scope)
				}, 10*time.Minute, 15*time.Second).Should(Succeed(), "failed to grant Managed HSM Crypto User role to %s at %s", principalID, scope)
				GinkgoLogr.Info("Granted Managed HSM Crypto User role", "principalID", principalID, "scope", scope)
			}

			By("granting the test principal Managed HSM Crypto User to create key versions")
			grantMHSMCryptoUser(deployerIdentity.ObjectID, deployerPrincipalType, "/keys")

			cred, err := tc.AzureCredential()
			Expect(err).NotTo(HaveOccurred(), "failed to get Azure credential for Managed HSM key client")
			keyClient, err := azkeys.NewClient(mhsmURL, cred, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to create Managed HSM key client")

			createKeyVersion := func(label string) string {
				var keyID string
				var operationErr error
				createStart := time.Now()
				defer func() {
					tc.RecordTestOperation(timing.KindDataPlaneKey, fmt.Sprintf("Create Managed HSM key version (%s)", label), createStart, time.Now(), operationErr)
				}()
				Eventually(func() error {
					createKeyResp, createErr := keyClient.CreateKey(ctx, keyName, azkeys.CreateKeyParameters{
						Kty:     to.Ptr(azkeys.KeyTypeRSAHSM),
						KeySize: to.Ptr(int32(3072)),
						KeyOps:  []*azkeys.KeyOperation{to.Ptr(azkeys.KeyOperationEncrypt), to.Ptr(azkeys.KeyOperationDecrypt), to.Ptr(azkeys.KeyOperationWrapKey), to.Ptr(azkeys.KeyOperationUnwrapKey)},
					}, nil)
					if createErr != nil {
						operationErr = createErr
						return createErr
					}
					if createKeyResp.Key == nil || createKeyResp.Key.KID == nil {
						operationErr = fmt.Errorf("created key response was missing key ID")
						return operationErr
					}
					keyID = string(*createKeyResp.Key.KID)
					operationErr = nil
					return nil
				}, 10*time.Minute, 15*time.Second).Should(Succeed(), "failed to create Managed HSM key version (mHSM RBAC may still be propagating)")
				Expect(keyID).NotTo(BeEmpty(), "created key ID was empty")
				return keyID
			}

			By("creating the initial key in the Managed HSM")
			keyID := createKeyVersion("initial")
			GinkgoLogr.Info("Managed HSM key created",
				"hsmName", hsmName,
				"keyName", keyName,
				"keyID", keyID)

			By("parsing key version from Managed HSM key ID")
			keyVersion, keyVaultName, err := parseMHSMKeyIDComponents(keyID)
			Expect(err).NotTo(HaveOccurred(), "failed to parse key version from key ID %q", keyID)

			By("waiting for cluster customer resources")
			customerResources := <-customerResourcesDone
			Expect(customerResources.err).NotTo(HaveOccurred(), "failed to create customer resources for etcd mHSM cluster")
			clusterParams = customerResources.clusterParams

			By("granting Managed HSM Crypto User role on the key to the runtime KMS caller(s)")
			Expect(clusterParams.UserAssignedIdentitiesProfile).NotTo(BeNil(), "cluster params UserAssignedIdentitiesProfile was nil")
			kmsIdentityResourceID := clusterParams.UserAssignedIdentitiesProfile.ControlPlaneOperators[framework.KmsMiName]
			Expect(kmsIdentityResourceID).NotTo(BeNil(), "KMS control plane operator identity resource ID was nil")
			kmsIdentityPrincipalID, err := tc.GetUserAssignedIdentityPrincipalID(ctx, *kmsIdentityResourceID)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve KMS identity principal ID")
			Expect(kmsIdentityPrincipalID).NotTo(BeEmpty(), "KMS identity principalId was empty")

			// Grant the per-cluster KMS managed identity — the real runtime caller in environments with a
			// live Managed Identities Data Plane (stage/prod). In dev/CI that dataplane is mocked, so every
			// operator (including the KMS plugin) authenticates as the MSI mock service principal instead;
			// there we must also grant that principal (MI_MOCK_PRINCIPAL_ID) or the encrypt call gets 403.
			miMockPrincipalID, err := framework.MIMockPrincipalID()
			Expect(err).NotTo(HaveOccurred(), "failed to resolve MSI mock principal for MHSM roles")
			grantMHSMCryptoUser(kmsIdentityPrincipalID, "ServicePrincipal", fmt.Sprintf("/keys/%s", keyName))
			if miMockPrincipalID != "" {
				grantMHSMCryptoUser(miMockPrincipalID, "ServicePrincipal", fmt.Sprintf("/keys/%s", keyName))
			}

			clusterParams.EtcdEncryptionKeyName = keyName
			clusterParams.EtcdEncryptionKeyVersion = keyVersion
			clusterParams.KeyVaultName = keyVaultName
			clusterParams.KeyVaultType = string(hcpsdk20261001.KmsKeyVaultTypeManagedHSM)

			By("creating HCP cluster with Managed HSM keyVaultType via v20261001")
			err = tc.CreateHCPClusterFromParam20261001(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				nil,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster %q with mHSM keyVaultType", customerClusterName)

			By("verifying keyVaultType was stored correctly via GET")
			cluster, err := framework.GetHCPCluster20261001(ctx,
				tc.Get20261001ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				customerClusterName,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to GET cluster %q after creation", customerClusterName)
			Expect(cluster.Properties).NotTo(BeNil(), "cluster %q Properties was nil", customerClusterName)
			Expect(cluster.Properties.Etcd).NotTo(BeNil(), "cluster %q Properties.Etcd was nil", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption).NotTo(BeNil(), "cluster %q Properties.Etcd.DataEncryption was nil", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption.CustomerManaged).NotTo(BeNil(), "cluster %q Properties.Etcd.DataEncryption.CustomerManaged was nil", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption.CustomerManaged.Kms).NotTo(BeNil(), "cluster %q Properties.Etcd.DataEncryption.CustomerManaged.Kms was nil", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption.CustomerManaged.Kms.KeyVaultType).NotTo(BeNil(), "cluster %q Kms.KeyVaultType was nil", customerClusterName)
			Expect(*cluster.Properties.Etcd.DataEncryption.CustomerManaged.Kms.KeyVaultType).To(Equal(hcpsdk20261001.KmsKeyVaultTypeManagedHSM),
				"cluster %q keyVaultType should be ManagedHSM", customerClusterName)

			By("getting admin credentials for the cluster")
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20261001(
				ctx,
				tc.Get20261001ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				customerClusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for mHSM cluster %q", customerClusterName)

			By("verifying the cluster is viable (etcd encryption with mHSM key is functional)")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "cluster viability check failed — etcd encryption with mHSM key should be working")

			GinkgoLogr.Info("Cluster with Managed HSM etcd encryption created successfully",
				"clusterName", customerClusterName,
				"hsmName", hsmName,
				"keyVersion", keyVersion)
		},
	)
})

const mhsmDeploymentTimeout = 45 * time.Minute

// AROSLSRE-2988: allow one fresh HSM after incomplete readiness or the known provisioning failure.
// Retain both HSMs and deployment records in the test-owned RG for framework diagnostics and teardown.
// Recovery does not delete or purge resources, including resources named by a mismatched ARM error.
func deployMHSMWithRetry(ctx context.Context, resourceGroupID, deploymentName string, retryDelay time.Duration,
	deploy func(context.Context, string, string) (*armresources.DeploymentExtended, error),
	listOperations func(context.Context, string) ([]*armresources.DeploymentOperation, error),
) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, mhsmDeploymentTimeout)
	defer cancel()

	hsmPrefix := "mhsm-" + utilrand.String(12)
	var attemptErrors []error
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", "", errors.Join(append(attemptErrors, err)...)
		}
		attemptName := deploymentName
		if attempt > 1 {
			attemptName = fmt.Sprintf("%s-retry-%d", deploymentName, attempt)
		}
		hsmName := fmt.Sprintf("%s-%d", hsmPrefix, attempt)
		hsmID := resourceGroupID + "/providers/Microsoft.KeyVault/managedHSMs/" + hsmName
		start := time.Now()
		result, err := deploy(ctx, attemptName, hsmName)
		logger := GinkgoLogr.WithValues("attempt", attempt, "deployment", attemptName,
			"hsmName", hsmName, "resourceID", hsmID, "duration", time.Since(start))
		if result != nil && result.Properties != nil {
			logger = logger.WithValues("correlationID", ptr.Deref(result.Properties.CorrelationID, ""))
		}
		var responseErr *azcore.ResponseError
		if errors.As(err, &responseErr) && responseErr.RawResponse != nil {
			logger = logger.WithValues(
				"responseCorrelationID", responseErr.RawResponse.Header.Get("x-ms-correlation-request-id"),
				"requestID", responseErr.RawResponse.Header.Get("x-ms-request-id"))
		}
		retry := false
		if err == nil {
			var uri string
			uri, err = mhsmDeploymentURI(result)
			if err == nil {
				logger.Info("Managed HSM deployment ready")
				return hsmName, uri, nil
			}
			retry = true
		} else if isMHSMProvisioningFailure(err) && ctx.Err() == nil {
			operations, operationsErr := listOperations(ctx, attemptName)
			for _, operation := range operations {
				if operation == nil || operation.Properties == nil {
					continue
				}
				p := operation.Properties
				targetID := ""
				if p.TargetResource != nil {
					targetID = ptr.Deref(p.TargetResource.ID, "")
				}
				logger.Info("Managed HSM deployment child operation",
					"operationID", ptr.Deref(operation.OperationID, ""),
					"serviceRequestID", ptr.Deref(p.ServiceRequestID, ""),
					"targetResourceID", targetID, "state", ptr.Deref(p.ProvisioningState, ""),
					"operationDuration", ptr.Deref(p.Duration, ""))
			}
			retry = operationsErr == nil && isFailedMHSMOperation(operations, hsmID)
			if operationsErr != nil {
				err = errors.Join(err, fmt.Errorf("cannot verify failed HSM child operation: %w", operationsErr))
			} else if !retry {
				err = errors.Join(err, fmt.Errorf("failed child operation does not match expected HSM %q", hsmID))
			}
		}
		logger.Error(err, "Managed HSM deployment attempt failed", "retryEligible", retry)
		attemptErrors = append(attemptErrors, fmt.Errorf("attempt %d (deployment %q, HSM %q): %w", attempt, attemptName, hsmName, err))
		if ctx.Err() != nil {
			return "", "", errors.Join(append(attemptErrors, ctx.Err())...)
		}
		if attempt == 2 || !retry {
			return "", "", errors.Join(attemptErrors...)
		}
		logger.Info("Retrying Managed HSM setup with a fresh HSM", "retryDelay", retryDelay)
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", "", errors.Join(append(attemptErrors, ctx.Err())...)
		case <-timer.C:
		}
	}
}

func mhsmDeploymentURI(result *armresources.DeploymentExtended) (string, error) {
	if result == nil || result.Properties == nil {
		return "", fmt.Errorf("managed HSM deployment returned no properties; expected Succeeded and managedHsmUri")
	}
	if state := ptr.Deref(result.Properties.ProvisioningState, ""); state != "Succeeded" {
		return "", fmt.Errorf("managed HSM deployment state is %q, expected Succeeded", state)
	}
	uri, err := framework.GetOutputValueString(result, "managedHsmUri")
	if err != nil {
		return "", fmt.Errorf("managed HSM deployment is missing its URI: %w", err)
	}
	if strings.TrimSpace(uri) == "" {
		return "", fmt.Errorf("managed HSM deployment returned a blank managedHsmUri")
	}
	return strings.TrimSpace(uri), nil
}

func isFailedMHSMOperation(operations []*armresources.DeploymentOperation, hsmID string) bool {
	found := false
	for _, operation := range operations {
		if operation == nil || operation.Properties == nil {
			return false
		}
		p := operation.Properties
		if ptr.Deref(p.ProvisioningState, "") != "Failed" {
			continue
		}
		target := p.TargetResource
		if found || target == nil || !strings.EqualFold(ptr.Deref(target.ID, ""), hsmID) ||
			!strings.EqualFold(ptr.Deref(target.ResourceType, ""), "Microsoft.KeyVault/managedHSMs") ||
			ptr.Deref(p.ProvisioningOperation, "") != armresources.ProvisioningOperationCreate ||
			ptr.Deref(p.StatusCode, "") != "Conflict" || p.StatusMessage == nil ||
			!isGenericMHSMFailure(p.StatusMessage) {
			return false
		}
		found = true
	}
	return found
}

func isMHSMProvisioningFailure(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var responseErr *azcore.ResponseError
	if !errors.As(err, &responseErr) || responseErr.ErrorCode != "DeploymentFailed" || responseErr.RawResponse == nil {
		return false
	}
	var failure struct {
		Error *armresources.ErrorResponse `json:"error"`
	}
	if runtime.UnmarshalAsJSON(responseErr.RawResponse, &failure) != nil ||
		failure.Error == nil || ptr.Deref(failure.Error.Code, "") != "DeploymentFailed" || len(failure.Error.Details) != 1 {
		return false
	}
	detail := failure.Error.Details[0]
	if detail == nil || ptr.Deref(detail.Code, "") != "Conflict" {
		return false
	}
	var inner armresources.StatusMessage
	if json.Unmarshal([]byte(ptr.Deref(detail.Message, "")), &inner) != nil {
		return false
	}
	return isGenericMHSMFailure(&inner)
}

func isGenericMHSMFailure(status *armresources.StatusMessage) bool {
	return ptr.Deref(status.Status, "") == "Failed" && status.Error != nil &&
		ptr.Deref(status.Error.Code, "") == "ResourceDeploymentFailure" &&
		len(status.Error.Details) == 0 &&
		ptr.Deref(status.Error.Message, "") == "The resource write operation failed to complete successfully, because it reached terminal provisioning state 'Failed'."
}

func parseMHSMKeyIDComponents(keyID string) (version, vaultName string, err error) {
	// mHSM key ID format: https://<vault-name>.managedhsm.azure.net/keys/<key-name>/<version>
	u, err := url.Parse(keyID)
	if err != nil {
		return "", "", fmt.Errorf("parsing key ID %q: %w", keyID, err)
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "keys" {
		return "", "", fmt.Errorf("unexpected key ID path %q: want /keys/<name>/<version>", u.Path)
	}
	version = parts[2]
	dotIdx := strings.IndexByte(u.Hostname(), '.')
	if dotIdx < 0 {
		return "", "", fmt.Errorf("unexpected hostname %q in key ID %q", u.Hostname(), keyID)
	}
	vaultName = u.Hostname()[:dotIdx]
	return version, vaultName, nil
}

const mhsmActivationStatusActive = "Active"

// mhsmActivationStatus returns the security-domain activation status of a Managed HSM
// (for example NotActivated or Active) as reported by ARM.
func mhsmActivationStatus(ctx context.Context, subscriptionID, resourceGroup, hsmName string) (string, error) {
	cmd := exec.CommandContext(ctx, "az", "keyvault", "show",
		"--subscription", subscriptionID,
		"--resource-group", resourceGroup,
		"--hsm-name", hsmName,
		"--query", "properties.securityDomainProperties.activationStatus",
		"--only-show-errors",
		"--output", "tsv")
	output, err := cmd.Output()
	if err != nil {
		stderr := ""
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			stderr = string(exitErr.Stderr)
		}
		return "", fmt.Errorf("failed to read activation status of Managed HSM %s: %w: %s", hsmName, err, stderr)
	}
	return strings.TrimSpace(string(output)), nil
}

// downloadMHSMSecurityDomain activates a Managed HSM by downloading its security domain
// encrypted with the given wrapping certificates. The caller must be an initial administrator.
func downloadMHSMSecurityDomain(ctx context.Context, subscriptionID, hsmName, securityDomainFile string, wrappingCertPaths []string, quorum int) error {
	args := []string{"keyvault", "security-domain", "download",
		"--subscription", subscriptionID,
		"--hsm-name", hsmName,
		"--security-domain-file", securityDomainFile,
		"--sd-quorum", strconv.Itoa(quorum),
		"--sd-wrapping-keys"}
	args = append(args, wrappingCertPaths...)
	args = append(args, "--only-show-errors", "--output", "none")
	output, err := exec.CommandContext(ctx, "az", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("security domain download failed: %w: %s", err, string(output))
	}
	return nil
}

// ensureMHSMCryptoUser assigns "Managed HSM Crypto User" to a principal at the given data-plane
// scope unless an assignment already exists, so it is safe to retry.
func ensureMHSMCryptoUser(ctx context.Context, subscriptionID, hsmName, principalID, principalType, scope string) error {
	listOutput, err := exec.CommandContext(ctx, "az", "keyvault", "role", "assignment", "list",
		"--subscription", subscriptionID,
		"--hsm-name", hsmName,
		"--assignee-object-id", principalID,
		"--role", "Managed HSM Crypto User",
		"--scope", scope,
		"--only-show-errors",
		"--output", "json").Output()
	var existing []json.RawMessage
	if err == nil && json.Unmarshal(listOutput, &existing) == nil && len(existing) > 0 {
		return nil
	}

	createOutput, err := exec.CommandContext(ctx, "az", "keyvault", "role", "assignment", "create",
		"--subscription", subscriptionID,
		"--hsm-name", hsmName,
		"--assignee-object-id", principalID,
		"--assignee-principal-type", principalType,
		"--role", "Managed HSM Crypto User",
		"--scope", scope,
		"--only-show-errors",
		"--output", "none").CombinedOutput()
	if err != nil {
		// A previous attempt may have created the assignment after the list above was served.
		if strings.Contains(string(createOutput), "MatchingRoleAssignmentExists") {
			return nil
		}
		return fmt.Errorf("role assignment create failed: %w: %s", err, string(createOutput))
	}
	return nil
}

// generateMHSMSecurityDomainCertificates writes three self-signed wrapping certificates
// (and their private keys) to certDir and returns the certificate paths.
func generateMHSMSecurityDomainCertificates(certDir string) ([]string, error) {
	certPaths := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		privateKeyPath := filepath.Join(certDir, fmt.Sprintf("cert_%d.key", i))
		publicCertPath := filepath.Join(certDir, fmt.Sprintf("cert_%d.cer", i))

		cmd := exec.Command("openssl", "req",
			"-newkey", "rsa:3072",
			"-nodes",
			"-keyout", privateKeyPath,
			"-x509",
			"-sha256",
			"-days", "3650",
			"-subj", fmt.Sprintf("/CN=mhsm-security-domain-%d", i),
			"-out", publicCertPath)

		output, execErr := cmd.CombinedOutput()
		if execErr != nil {
			return nil, fmt.Errorf("failed to generate certificate %d: %w (output: %s)", i, execErr, string(output))
		}

		if err := os.Chmod(privateKeyPath, 0600); err != nil {
			return nil, fmt.Errorf("failed to chmod private key %d: %w", i, err)
		}
		certPaths = append(certPaths, publicCertPath)
	}

	return certPaths, nil
}
