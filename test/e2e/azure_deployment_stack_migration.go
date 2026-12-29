// Copyright 2025 Microsoft Corporation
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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/util/rand"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v6"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

// This test is the migration dress-rehearsal for the direct-to-stack / stack-to-stack moves
// this effort de-risks: it proves a live resource can change which deployment stack manages it
// WITHOUT being deleted or recreated at any point in the handoff. The ownership moves by
// detaching the resource from the first stack (it survives, unmanaged) and then adopting it
// into a second stack. resourceGuid is the no-recreate witness: it is system-assigned and
// changes only if the resource is recreated, so asserting it is unchanged across the whole
// handoff is what proves "without impact".
var _ = Describe("Deployment stack migration (moving a managed resource between stacks without impact)", func() {
	It("migrates an NSG from one stack to another without deleting or recreating it",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.High, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-migration", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			firstStackName := "stack-a-" + suffix
			secondStackName := "stack-b-" + suffix

			By("creating the NSG via the first stack (onUnmanage=detach) and recording its resourceGuid")
			applied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, firstStackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDetachResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "failed to create the first deployment stack")
			Expect(applied.Properties).NotTo(BeNil(), "applied deployment stack has no properties")
			Expect(applied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after creation")
			created, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should have been created by the first stack")
			Expect(created.Properties).NotTo(BeNil(), "created NSG has no properties")
			Expect(created.Properties.ProvisioningState).To(HaveValue(Equal(armnetwork.ProvisioningStateSucceeded)), "created NSG should be in Succeeded provisioning state")
			Expect(created.Properties.SecurityRules).To(HaveLen(1), "created NSG should have one security rule")
			Expect(created.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "created security rule properties was nil")
			Expect(created.Properties.SecurityRules[0].Properties.Description).To(HaveValue(Equal(azureDeploymentStackTestSecurityRuleDescription)), "created NSG rule description should be the base description")
			Expect(created.Properties.ResourceGUID).NotTo(BeNil(), "created NSG has no resourceGuid (no-recreate witness)")
			originalResourceGUID := *created.Properties.ResourceGUID
			managed := findAzureDeploymentStackManagedResource(applied, *created.ID)
			Expect(managed).NotTo(BeNil(), "NSG should be managed by the first stack")
			Expect(managed.Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should be in managed status")

			By("deleting the first stack (onUnmanage=detach): the NSG must remain and not be recreated")
			err = deleteAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, firstStackName,
				buildAzureDeploymentStackTestDeleteOptions(armdeploymentstacks.UnmanageActionResourceModeDetach, false))
			Expect(err).NotTo(HaveOccurred(), "failed to delete the first stack")
			afterDetach, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should remain after the first stack is detached")
			Expect(afterDetach.Properties.ResourceGUID).To(HaveValue(Equal(originalResourceGUID)),
				"NSG resourceGuid changed on detach: the resource was recreated rather than preserved")

			By("adopting the NSG into the second stack: it takes over the same resource without recreating it")
			adopted, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, secondStackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "second stack failed to adopt the detached NSG")
			Expect(adopted.Properties).NotTo(BeNil(), "adopted deployment stack has no properties")
			Expect(adopted.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after adoption")
			managed = findAzureDeploymentStackManagedResource(adopted, *created.ID)
			Expect(managed).NotTo(BeNil(), "NSG should be managed by the second stack after the migration")
			Expect(managed.Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should be in managed status after the migration")
			afterAdopt, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to re-read NSG after adoption by the second stack")
			Expect(afterAdopt.Properties.ProvisioningState).To(HaveValue(Equal(armnetwork.ProvisioningStateSucceeded)), "adopted NSG should be in Succeeded provisioning state")
			Expect(afterAdopt.Properties.SecurityRules).To(HaveLen(1), "adopted NSG should still have one security rule after migration")
			Expect(afterAdopt.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "adopted security rule properties was nil")
			Expect(afterAdopt.Properties.SecurityRules[0].Properties.Description).To(HaveValue(Equal(azureDeploymentStackTestSecurityRuleDescription)), "adopted NSG rule description should be preserved after migration")
			Expect(afterAdopt.Properties.ResourceGUID).To(HaveValue(Equal(originalResourceGUID)),
				"NSG resourceGuid changed on adoption: the resource was recreated during the migration")

			By("deleting the second stack (onUnmanage=delete): the migrated NSG is now owned by it and is removed")
			err = deleteAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, secondStackName,
				buildAzureDeploymentStackTestDeleteOptions(armdeploymentstacks.UnmanageActionResourceModeDelete, false))
			Expect(err).NotTo(HaveOccurred(), "failed to delete the second stack")
			_, err = nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(isAzureCoreResponseErrorHTTP404(err)).To(BeTrue(), "NSG should be deleted when the owning (second) stack is deleted with onUnmanage=delete")
		})
})
