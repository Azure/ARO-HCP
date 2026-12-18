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

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

// These tests exercise the ActionOnUnmanage behavior of an Azure Deployment Stack: when a
// resource leaves the stack (here, by deleting the stack), whether it is deleted or detached
// depends on the stack's ActionOnUnmanage for resources. Resources that detach are left in the
// test resource group and cleaned up by the framework's resource-group teardown.
var _ = Describe("Deployment stack unmanage behavior", func() {
	// A resource created by a stack with onUnmanage=delete is deleted when the stack is deleted.
	It("deletes a stack-managed NSG when the stack (onUnmanage=delete) is deleted",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-unmanage-delete", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG via a deployment stack with onUnmanage=delete")
			applied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "failed to create the deployment stack")
			Expect(applied.Properties).NotTo(BeNil(), "applied deployment stack has no properties")
			Expect(applied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after creation")
			nsg, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should have been created by the stack")
			managed := findAzureDeploymentStackManagedResource(applied, *nsg.ID)
			Expect(managed).NotTo(BeNil(), "NSG should be managed by the stack")
			Expect(managed.Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should be in managed status")

			By("deleting the stack with onUnmanage=delete")
			err = deleteAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				buildAzureDeploymentStackTestDeleteOptions(armdeploymentstacks.UnmanageActionResourceModeDelete, false))
			Expect(err).NotTo(HaveOccurred(), "failed to delete the stack")

			By("verifying the NSG was deleted")
			_, err = nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(isAzureCoreResponseErrorHTTP404(err)).To(BeTrue(), "NSG should be deleted when the stack is deleted with onUnmanage=delete")
		})

	// A resource created by a stack with onUnmanage=detach remains when the stack is deleted.
	// The detached NSG stays in the test resource group and is removed by the RG teardown.
	It("leaves a stack-managed NSG in place when the stack (onUnmanage=detach) is deleted",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-unmanage-detach", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG via a deployment stack with onUnmanage=detach")
			applied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDetachResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "failed to create the deployment stack")
			Expect(applied.Properties).NotTo(BeNil(), "applied deployment stack has no properties")
			Expect(applied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after creation")
			nsg, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should have been created by the stack")
			managed := findAzureDeploymentStackManagedResource(applied, *nsg.ID)
			Expect(managed).NotTo(BeNil(), "NSG should be managed by the stack")
			Expect(managed.Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should be in managed status")

			By("deleting the stack with onUnmanage=detach")
			err = deleteAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				buildAzureDeploymentStackTestDeleteOptions(armdeploymentstacks.UnmanageActionResourceModeDetach, false))
			Expect(err).NotTo(HaveOccurred(), "failed to delete the stack")

			By("verifying the NSG remains (detached, cleaned up by the resource-group teardown)")
			_, err = nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should remain after the stack is deleted with onUnmanage=detach")
		})

})
