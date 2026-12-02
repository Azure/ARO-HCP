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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/util/rand"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/msi/armmsi"

	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

// dataPlaneFICCleanupTimeout bounds the wait for the resource provider to
// remove the federated identity credentials. The resource provider deconfigures
// them only after Cluster Service is gone, so this exceeds the cluster deletion
// window.
const dataPlaneFICCleanupTimeout = 30 * time.Minute

var _ = Describe("Customer", func() {
	It("should remove the data plane federated identity credentials when deleting an HCP cluster",
		labels.RequireNothing,
		labels.High,
		labels.Positive,
		// This test inspects the credentials on the cluster's own identities, so it
		// creates dedicated identities (useMsiPool=false). Pooled identity containers
		// have their credentials swept by the test framework, which would hide a
		// resource provider that leaves them behind.
		labels.MIContainers(0),
		labels.StartPriority(30),
		func(ctx context.Context) {
			const customerClusterName = "data-plane-fic-hcp-cluster"
			tc := framework.NewTestContext()

			By("creating the customer resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "delete-fic-rg", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resource group")

			clusterParams := framework.NewDefaultClusterParams20240610()
			clusterParams.ClusterName = customerClusterName
			managedResourceGroupName := framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.ManagedResourceGroupName = managedResourceGroupName

			By("deploying customer infrastructure (NSG, VNet, subnet, KeyVault)")
			customerInfraResult, err := tc.CreateBicepTemplateAndWait(ctx,
				framework.WithTemplateFromFS(TestArtifactsFS, "test-artifacts/generated-test-artifacts/modules/customer-infra.json"),
				framework.WithDeploymentName("customer-infra-"+customerClusterName),
				framework.WithScope(framework.BicepDeploymentScopeResourceGroup),
				framework.WithClusterResourceGroup(*resourceGroup.Name),
				framework.WithParameters(map[string]interface{}{
					"clusterName": customerClusterName,
				}),
				framework.WithTimeout(45*time.Minute),
			)
			Expect(err).NotTo(HaveOccurred(), "failed to deploy customer infrastructure")
			clusterParams, err = framework.PopulateClusterParamsFromCustomerInfraDeployment20240610(clusterParams, customerInfraResult)
			Expect(err).NotTo(HaveOccurred(), "failed to populate cluster params from customer infra deployment")

			By("deploying dedicated managed identities in the customer resource group")
			identities := framework.NewDefaultIdentitiesWithSuffix(customerClusterName)
			managedIdentitiesResult, err := tc.CreateBicepTemplateAndWait(ctx,
				framework.WithTemplateFromFS(TestArtifactsFS, "test-artifacts/generated-test-artifacts/modules/managed-identities.json"),
				framework.WithDeploymentName(fmt.Sprintf("mi-%s-%s", customerClusterName, rand.String(6))),
				framework.WithScope(framework.BicepDeploymentScopeSubscription),
				framework.WithLocation(tc.Location()),
				framework.WithParameters(map[string]interface{}{
					"useMsiPool":               false,
					"clusterResourceGroupName": *resourceGroup.Name,
					"msiResourceGroupName":     *resourceGroup.Name,
					"identities":               identities,
					"rbacScope":                framework.RBACScopeResourceGroup,
					"nsgName":                  clusterParams.NsgName,
					"vnetName":                 clusterParams.VnetName,
					"subnetName":               clusterParams.SubnetName,
					"keyVaultName":             clusterParams.KeyVaultName,
					"clusterName":              customerClusterName,
				}),
				framework.WithTimeout(45*time.Minute),
			)
			Expect(err).NotTo(HaveOccurred(), "failed to deploy dedicated managed identities")
			clusterParams, err = framework.PopulateClusterParamsFromManagedIdentitiesDeployment20240610(clusterParams, managedIdentitiesResult)
			Expect(err).NotTo(HaveOccurred(), "failed to populate cluster params from managed identities deployment")

			By("reading the data plane operator identities from the cluster payload")
			dataPlaneIdentityIDs, err := framework.DataPlaneOperatorIdentityIDs(clusterParams)
			Expect(err).NotTo(HaveOccurred(), "failed to read the data plane operator identities from the cluster payload")
			Expect(dataPlaneIdentityIDs).NotTo(BeEmpty(), "expected the cluster payload to declare data plane operator identities")

			By("creating the HCP cluster")
			err = tc.CreateHCPClusterFromParam20240610(
				ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster %q", customerClusterName)

			hcpClient := tc.Get20240610ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient()
			cluster, err := hcpClient.Get(ctx, *resourceGroup.Name, customerClusterName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get cluster %q", customerClusterName)
			Expect(cluster.Properties).NotTo(BeNil(), "cluster %q properties were nil", customerClusterName)
			Expect(cluster.Properties.ProvisioningState).NotTo(BeNil(), "cluster %q provisioning state was nil", customerClusterName)
			Expect(*cluster.Properties.ProvisioningState).To(Equal(hcpsdk20240610preview.ProvisioningStateSucceeded),
				"expected cluster %q to be Succeeded", customerClusterName)
			Expect(cluster.Properties.Platform).NotTo(BeNil(), "cluster %q platform was nil", customerClusterName)
			Expect(cluster.Properties.Platform.IssuerURL).NotTo(BeNil(), "cluster %q has no OIDC issuer URL", customerClusterName)
			oidcIssuerURL := *cluster.Properties.Platform.IssuerURL

			msiFactory, err := tc.MSIClientFactory(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to create the managed identity client factory")
			ficClient := msiFactory.NewFederatedIdentityCredentialsClient()

			By("verifying the data plane operator identities have federated identity credentials before deletion")
			for operatorName, identityID := range dataPlaneIdentityIDs {
				credentials, err := framework.ListFederatedIdentityCredentials(
					ctx, ficClient, identityID.ResourceGroupName, identityID.Name)
				Expect(err).NotTo(HaveOccurred(),
					"failed to list federated identity credentials for operator %q", operatorName)
				Expect(credentials).NotTo(BeEmpty(),
					"expected federated identity credentials on the data plane identity for operator %q", operatorName)
				for _, credential := range credentials {
					Expect(dataPlaneFederatedCredentialProblem(credential, oidcIssuerURL)).To(Succeed(),
						"unexpected federated identity credential %q for operator %q", *credential.Name, operatorName)
				}
			}

			By("deleting the HCP cluster")
			err = tc.DeleteHCPCluster20240610(
				ctx,
				hcpClient,
				*resourceGroup.Name,
				customerClusterName,
				framework.HCPClusterDeletionTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to delete HCP cluster %q", customerClusterName)

			By("verifying the cluster resource is deleted (Not Found)")
			_, err = hcpClient.Get(ctx, *resourceGroup.Name, customerClusterName, nil)
			var responseErr *azcore.ResponseError
			Expect(errors.As(err, &responseErr)).To(BeTrue(),
				"expected azcore.ResponseError when getting deleted cluster %q, got %v", customerClusterName, err)
			Expect(responseErr.StatusCode).To(Equal(http.StatusNotFound),
				"expected HTTP 404 when getting deleted cluster %q", customerClusterName)

			By("waiting for the data plane federated identity credentials to be removed")
			// Delta-only logging: Eventually discards intermediate errors, so without
			// this a long wait produces no output at all.
			lastObserved := ""
			logObservedDelta := func(observed string) {
				if observed == lastObserved {
					return
				}
				lastObserved = observed
				GinkgoLogr.Info("waiting for data plane federated identity credential cleanup", "observed", observed)
			}
			Eventually(func() error {
				for operatorName, identityID := range dataPlaneIdentityIDs {
					credentials, err := framework.ListFederatedIdentityCredentials(
						ctx, ficClient, identityID.ResourceGroupName, identityID.Name)
					if err != nil {
						logObservedDelta(fmt.Sprintf("failed to list credentials for operator %s: %v", operatorName, err))
						return err
					}
					if len(credentials) == 0 {
						continue
					}
					names := make([]string, 0, len(credentials))
					for _, credential := range credentials {
						names = append(names, *credential.Name)
					}
					logObservedDelta(fmt.Sprintf("operator %s still has %d credential(s): %s",
						operatorName, len(names), strings.Join(names, ", ")))
					return fmt.Errorf("data plane identity for operator %q still has %d federated identity credential(s): %s",
						operatorName, len(names), strings.Join(names, ", "))
				}
				return nil
			}).WithContext(ctx).WithTimeout(dataPlaneFICCleanupTimeout).WithPolling(30*time.Second).Should(Succeed(),
				"expected the data plane federated identity credentials to be removed after deleting cluster %q", customerClusterName)

			By("verifying the data plane operator identities still exist")
			uamiClient := msiFactory.NewUserAssignedIdentitiesClient()
			for operatorName, identityID := range dataPlaneIdentityIDs {
				_, err := uamiClient.Get(ctx, identityID.ResourceGroupName, identityID.Name, nil)
				Expect(err).NotTo(HaveOccurred(),
					"expected the data plane identity for operator %q to survive cluster deletion", operatorName)
			}

			By("verifying cluster deletion preserved the customer resource group")
			rgClient := tc.GetARMResourcesClientFactoryOrDie(ctx).NewResourceGroupsClient()
			_, err = rgClient.Get(ctx, *resourceGroup.Name, nil)
			Expect(err).NotTo(HaveOccurred(),
				"expected customer resource group %q to survive after cluster %q was deleted", *resourceGroup.Name, customerClusterName)
		})
})

// dataPlaneFederatedCredentialProblem reports why a federated identity
// credential does not look like one issued by ARO HCP.
func dataPlaneFederatedCredentialProblem(credential *armmsi.FederatedIdentityCredential, oidcIssuerURL string) error {
	if credential == nil || credential.Properties == nil {
		return fmt.Errorf("federated identity credential has no properties")
	}
	properties := credential.Properties
	if properties.Issuer == nil || *properties.Issuer != oidcIssuerURL {
		return fmt.Errorf("federated identity credential issuer does not match the cluster OIDC issuer %q", oidcIssuerURL)
	}
	if properties.Subject == nil || !strings.HasPrefix(*properties.Subject, "system:serviceaccount:") {
		return fmt.Errorf("federated identity credential has no service account subject")
	}
	for _, audience := range properties.Audiences {
		if audience != nil && *audience == "openshift" {
			return nil
		}
	}
	return fmt.Errorf("federated identity credential does not carry the openshift audience")
}
