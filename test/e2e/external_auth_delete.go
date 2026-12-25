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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/util/rand"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"

	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

var _ = Describe("Customer", func() {
	It("should be able to delete an external auth config and have the ARM operation complete",
		labels.RequireNothing,
		labels.High,
		labels.Positive,
		labels.AroRpApiCompatible,
		labels.MIContainers(1),
		func(ctx context.Context) {
			testingPrefix := "ea-del"
			clusterName := testingPrefix + rand.String(6)
			externalAuthName := testingPrefix
			dummyUID := "00000000-0000-0000-0000-000000000000"
			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, testingPrefix, tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for external auth delete test")

			By("creating cluster parameters")
			clusterParams := framework.NewDefaultClusterParams20240610()
			clusterParams.ClusterName = clusterName
			managedResourceGroupName := framework.SuffixName(*resourceGroup.Name, "managed", 64)
			clusterParams.ManagedResourceGroupName = managedResourceGroupName

			By("creating customer resources")
			clusterParams, err = tc.CreateClusterCustomerResources20240610(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for external auth delete test")

			By("creating the HCP cluster")
			err = tc.CreateHCPClusterFromParam20240610(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster for external auth delete test")

			externalAuth := hcpsdk20240610preview.ExternalAuth{
				Name: to.Ptr(externalAuthName),
				Properties: &hcpsdk20240610preview.ExternalAuthProperties{
					Issuer: &hcpsdk20240610preview.TokenIssuerProfile{
						URL:       to.Ptr(fmt.Sprintf("https://login.microsoftonline.com/%s/v2.0", tc.TenantID())),
						Audiences: []*string{to.Ptr(dummyUID)},
					},
					Claim: &hcpsdk20240610preview.ExternalAuthClaimProfile{
						Mappings: &hcpsdk20240610preview.TokenClaimMappingsProfile{
							Username: &hcpsdk20240610preview.UsernameClaimProfile{
								Claim:        to.Ptr("sub"),
								PrefixPolicy: to.Ptr(hcpsdk20240610preview.UsernameClaimPrefixPolicyPrefix),
								Prefix:       to.Ptr(testingPrefix),
							},
							Groups: &hcpsdk20240610preview.GroupClaimProfile{
								Claim: to.Ptr("groups"),
							},
						},
					},
				},
			}

			externalAuthClient := tc.Get20240610ClientFactoryOrDie(ctx).NewExternalAuthsClient()

			By("creating an external auth config")
			_, err = framework.CreateOrUpdateExternalAuthAndWait20240610(
				ctx,
				externalAuthClient,
				*resourceGroup.Name,
				clusterName,
				externalAuthName,
				externalAuth,
				framework.ExternalAuthCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create external auth config %s on cluster %s", externalAuthName, clusterName)

			By("verifying ExternalAuth is in a Succeeded state before delete")
			created, err := framework.GetExternalAuth20240610(
				ctx,
				externalAuthClient,
				*resourceGroup.Name,
				clusterName,
				externalAuthName,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get external auth config %s before delete", externalAuthName)
			Expect(created.Properties).NotTo(BeNil(), "external auth %s Properties was nil before delete", externalAuthName)
			Expect(created.Properties.ProvisioningState).NotTo(BeNil(), "external auth %s ProvisioningState was nil before delete", externalAuthName)
			Expect(*created.Properties.ProvisioningState).To(Equal(hcpsdk20240610preview.ExternalAuthProvisioningStateSucceeded), "external auth %s provisioning state should be Succeeded before delete", externalAuthName)

			By("deleting the external auth config")
			err = framework.DeleteExternalAuthAndWait20240610(
				ctx,
				externalAuthClient,
				*resourceGroup.Name,
				clusterName,
				externalAuthName,
				framework.ExternalAuthDeletionTimeout,
			)
			if err != nil {
				logRemainingExternalAuthAfterFailedDelete(ctx, externalAuthClient, *resourceGroup.Name, clusterName, externalAuthName)
			}
			Expect(err).NotTo(HaveOccurred(), "external auth %s on cluster %s did not finish deleting within %s; ARM still in progress usually means ClusterServiceID was never cleared after Cluster Service stayed Ready instead of returning 404", externalAuthName, clusterName, framework.ExternalAuthDeletionTimeout)

			By("confirming GET returns HTTP 404 after delete")
			_, getErr := framework.GetExternalAuth20240610(
				ctx,
				externalAuthClient,
				*resourceGroup.Name,
				clusterName,
				externalAuthName,
			)
			Expect(getErr).To(HaveOccurred(), "expected error when getting deleted external auth %s on cluster %s", externalAuthName, clusterName)
			var respErr *azcore.ResponseError
			Expect(errors.As(getErr, &respErr)).To(BeTrue(), "expected azcore.ResponseError when getting deleted external auth %s, got: %v", externalAuthName, getErr)
			Expect(respErr.StatusCode).To(Equal(http.StatusNotFound), "expected HTTP 404 when getting deleted external auth %s, got status %d: %s", externalAuthName, respErr.StatusCode, respErr.Error())
		})
})

// logRemainingExternalAuthAfterFailedDelete dumps the ARM ExternalAuth that is
// still present when delete polling times out. A leftover Deleting (or Ready)
// document is the customer-visible symptom of the three-controller deadlock:
// OperationExternalAuthDelete waits for Cosmos delete, ExternalAuthDeletionController
// will not delete Cosmos while ClusterServiceID is set, and the ID clearer used
// to wait forever when Cluster Service stayed Ready after DELETE.
func logRemainingExternalAuthAfterFailedDelete(
	ctx context.Context,
	externalAuthClient *hcpsdk20240610preview.ExternalAuthsClient,
	resourceGroupName string,
	clusterName string,
	externalAuthName string,
) {
	result, getErr := framework.GetExternalAuth20240610(ctx, externalAuthClient, resourceGroupName, clusterName, externalAuthName)
	if getErr != nil {
		GinkgoLogr.Error(getErr, "GET after failed ExternalAuth delete; resource may already be gone",
			"resourceGroup", resourceGroupName,
			"cluster", clusterName,
			"externalAuth", externalAuthName,
		)
		return
	}

	state := "<nil>"
	if result.Properties != nil && result.Properties.ProvisioningState != nil {
		state = string(*result.Properties.ProvisioningState)
	}
	GinkgoWriter.Printf(
		"external auth %s on cluster %s is still present after delete failed: expected the ARM document to be gone, observed provisioningState=%s (stuck Deleting/Succeeded after DELETE is the deadlock: Cluster Service stayed Ready so ClusterServiceID was never cleared)\n",
		externalAuthName, clusterName, state,
	)
}
