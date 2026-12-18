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

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v6"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

// These tests exercise Azure Deployment Stack co-management and cross-resource-group scope behavior.
// They cover two RG-scoped stacks co-managing the same NSG with DenySettings None (identical
// template succeeds with both stacks listing the NSG as Managed, and variant description
// overwrites with last-writer-wins), and an RG-scoped stack targeting another resource
// group via a nested deployment that creates a resource within it (the stack succeeds, only
// the leaf NSG is Managed — the deployment wrapper is not listed — and the NSG is created
// in the other resource group).
var _ = Describe("Deployment stack scope behavior", func() {
	// Two RG-scoped stacks declaring the same NSG with identical template can co-manage it
	// when DenySettings is None (no deny assignment). Both stacks end Succeeded and list the NSG
	// as Managed — second apply does not fail.
	It("allows a second deployment stack to declare the same resource with an identical template (no deny)",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-conflict-twostacks", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			firstStackName := "stack-a-" + suffix
			secondStackName := "stack-b-" + suffix

			By("creating the NSG via a first deployment stack")
			first, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, firstStackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "first stack should create and manage the NSG")
			Expect(first.Properties).NotTo(BeNil(), "first stack has no properties")
			Expect(first.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "first stack did not reach Succeeded provisioning state")
			Expect(first.Properties.Error).To(BeNil(), "first stack should have no error on creation")

			By("verifying the first stack lists the NSG as Managed")
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			nsg, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should be created by the first stack")
			firstGot, err := getAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, firstStackName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get first stack after creation")
			Expect(firstGot.Properties).NotTo(BeNil(), "first stack has no properties on GET")
			Expect(firstGot.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "first stack did not reach Succeeded on GET after creation")
			Expect(findAzureDeploymentStackManagedResource(firstGot, *nsg.ID)).NotTo(BeNil(), "NSG should be managed by the first stack")
			Expect(findAzureDeploymentStackManagedResource(firstGot, *nsg.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should be in managed status on first stack")

			By("applying a second deployment stack that declares the same NSG with an identical template")
			second, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, secondStackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "second stack declaring the same NSG with an identical template should succeed (no deny, co-manage allowed)")
			Expect(second.Properties).NotTo(BeNil(), "second stack has no properties")
			Expect(second.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "second stack did not reach Succeeded provisioning state")
			Expect(second.Properties.Error).To(BeNil(), "second stack should have no error after co-manage")
			Expect(findAzureDeploymentStackManagedResource(second, *nsg.ID)).NotTo(BeNil(), "NSG should be managed by the second stack after creation")
			Expect(findAzureDeploymentStackManagedResource(second, *nsg.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should be in managed status on second stack after creation")
			GinkgoLogr.Info("second stack apply result (same resource as first stack)", "error", azureDeploymentStackTestErrString(err))

			By("verifying both stacks list the NSG as Managed after the second apply")
			firstGot, err = getAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, firstStackName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to re-get first stack after second co-manage")
			Expect(firstGot.Properties).NotTo(BeNil(), "first stack has no properties on re-GET after second co-manage")
			Expect(firstGot.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "first stack should still be Succeeded after second co-manage")
			Expect(firstGot.Properties.Error).To(BeNil(), "first stack should have no error after second co-manage")
			secondGot, err := getAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, secondStackName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get second stack")
			Expect(secondGot.Properties).NotTo(BeNil(), "second stack has no properties on GET")
			Expect(secondGot.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "second stack should be Succeeded on GET")
			Expect(secondGot.Properties.Error).To(BeNil(), "second stack should have no error on GET")
			nsg, err = nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should exist after both stacks co-manage it")
			Expect(findAzureDeploymentStackManagedResource(firstGot, *nsg.ID)).NotTo(BeNil(), "NSG should still be managed by the first stack after second co-manage")
			Expect(findAzureDeploymentStackManagedResource(firstGot, *nsg.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should still be in managed status on first stack after second co-manage")
			Expect(findAzureDeploymentStackManagedResource(secondGot, *nsg.ID)).NotTo(BeNil(), "NSG should be managed by the second stack")
			Expect(findAzureDeploymentStackManagedResource(secondGot, *nsg.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should be in managed status on second stack")
		})

	// Same NSG, different rule description (variant) — last writer wins with DenySettings None.
	// Both stacks still Succeed, both list the NSG as Managed, but the NSG's description is the
	// second stack's value (variant), proving no exclusive lock and drift for the first.
	It("allows a second stack to overwrite the same resource with a different description (variant)",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-conflict-twostacks-variant", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			firstStackName := "stack-a-" + suffix
			secondStackName := "stack-b-" + suffix

			By("creating the NSG via a first deployment stack (base description)")
			first, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, firstStackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "first stack should create and manage the NSG")
			Expect(first.Properties).NotTo(BeNil(), "first stack has no properties")
			Expect(first.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "first stack did not reach Succeeded provisioning state")
			Expect(first.Properties.Error).To(BeNil(), "first stack should have no error on creation")

			By("verifying the first stack lists the NSG as Managed")
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			nsg, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should be created by the first stack")
			firstGot, err := getAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, firstStackName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get first stack after creation")
			Expect(firstGot.Properties).NotTo(BeNil(), "first stack has no properties on GET")
			Expect(findAzureDeploymentStackManagedResource(firstGot, *nsg.ID)).NotTo(BeNil(), "NSG should be managed by the first stack")
			Expect(findAzureDeploymentStackManagedResource(firstGot, *nsg.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should be in managed status on first stack")

			By("applying a second stack declaring the same NSG with a different description (variant)")
			second, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, secondStackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescriptionVariant, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "second stack with variant description should still succeed (no deny, last writer wins)")
			Expect(second.Properties).NotTo(BeNil(), "second stack has no properties")
			Expect(second.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "second stack did not reach Succeeded provisioning state")
			Expect(second.Properties.Error).To(BeNil(), "second stack should have no error after variant overwrite")
			Expect(findAzureDeploymentStackManagedResource(second, *nsg.ID)).NotTo(BeNil(), "NSG should be managed by the second stack after creation")
			Expect(findAzureDeploymentStackManagedResource(second, *nsg.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should be in managed status on second stack after creation")
			GinkgoLogr.Info("second stack apply result (same resource, different description)", "error", azureDeploymentStackTestErrString(err))

			By("verifying both stacks still list the NSG as Managed but the NSG reflects the second writer")
			firstGot, err = getAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, firstStackName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to re-get first stack after second variant")
			Expect(firstGot.Properties).NotTo(BeNil(), "first stack has no properties on re-GET after second variant")
			Expect(firstGot.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "first stack should still be Succeeded after second variant")
			Expect(firstGot.Properties.Error).To(BeNil(), "first stack should have no error after second variant")
			secondGot, err := getAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, secondStackName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get second stack")
			Expect(secondGot.Properties).NotTo(BeNil(), "second stack has no properties on GET")
			Expect(secondGot.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "second stack should be Succeeded on GET after variant")
			Expect(secondGot.Properties.Error).To(BeNil(), "second stack should have no error on GET after variant")
			nsg, err = nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should exist after both stacks co-manage it with differing descriptions")
			Expect(findAzureDeploymentStackManagedResource(firstGot, *nsg.ID)).NotTo(BeNil(), "NSG should still be managed by the first stack")
			Expect(findAzureDeploymentStackManagedResource(firstGot, *nsg.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should still be in managed status on first stack after second variant")
			Expect(findAzureDeploymentStackManagedResource(secondGot, *nsg.ID)).NotTo(BeNil(), "NSG should be managed by the second stack")
			Expect(findAzureDeploymentStackManagedResource(secondGot, *nsg.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should be in managed status on second stack")
			desc, err := azureDeploymentStackTestGetNSGSecurityRuleDescription(ctx, nsgClient, rgName, nsgName)
			Expect(err).NotTo(HaveOccurred(), "failed to re-read NSG rule description after second stack")
			Expect(desc).To(Equal(azureDeploymentStackTestSecurityRuleDescriptionVariant), "NSG should reflect the second stack's variant description (last writer wins)")
		})

	// An RG-scoped stack CAN target another RG via a nested deployment resource
	// (type Microsoft.Resources/deployments with resourceGroup) if the other RG is pre-existing, and it creates resources defined within it. The
	// stack manages the NSG within the nested deployment, not the deployment itself.
	It("succeeds when an RG-scoped stack uses a nested deployment that references a pre-existing different RG, and it defines a new resource within it",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			stackRG, err := tc.NewResourceGroup(ctx, "ds-conflict-crossrg-stack", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create the stack resource group")
			otherRG, err := tc.NewResourceGroup(ctx, "ds-conflict-crossrg-other", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create the other resource group")
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			crossRGTemplate := map[string]any{
				"$schema":        "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
				"contentVersion": "1.0.0.0",
				"resources": []any{
					map[string]any{
						"type":          "Microsoft.Resources/deployments",
						"apiVersion":    "2021-04-01",
						"name":          "cross-rg-" + suffix,
						"resourceGroup": *otherRG.Name,
						"properties": map[string]any{
							"mode":     "Incremental",
							"template": azureDeploymentStackTestNSGTemplate(nsgName, location, azureDeploymentStackTestSecurityRuleDescription),
						},
					},
				},
			}
			crossRGStack := armdeploymentstacks.DeploymentStack{
				Properties: &armdeploymentstacks.DeploymentStackProperties{
					Template:                  crossRGTemplate,
					BypassStackOutOfSyncError: to.Ptr(false),
					ActionOnUnmanage:          azureDeploymentStackTestDeleteResourcesOnUnmanage(),
					DenySettings:              &armdeploymentstacks.DenySettings{Mode: to.Ptr(armdeploymentstacks.DenySettingsModeNone)},
				},
			}

			By("applying an RG-scoped stack that targets another resource group via a nested deployment")
			applied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, *stackRG.Name, stackName, crossRGStack, nil)
			Expect(err).NotTo(HaveOccurred(), "RG-scoped stack with a cross-RG nested deployment should succeed")
			Expect(applied.Properties).NotTo(BeNil(), "applied deployment stack has no properties")
			Expect(applied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state")
			Expect(applied.Properties.Error).To(BeNil(), "deployment stack should have no error on cross-RG nested deployment")

			By("verifying the stack manages the NSG in the other resource group (nested deployment is the wrapper, not the managed ID)")
			crossRGNsgID := *otherRG.ID + "/providers/Microsoft.Network/networkSecurityGroups/" + nsgName
			crossNSG := findAzureDeploymentStackManagedResource(applied, crossRGNsgID)
			Expect(crossNSG).NotTo(BeNil(), "cross-RG NSG should be listed as managed by the RG-scoped stack (leaf resource, not the deployment wrapper)")
			Expect(crossNSG.Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "cross-RG NSG should be in managed status")
			nestedDeploymentID := *otherRG.ID + "/providers/Microsoft.Resources/deployments/cross-rg-" + suffix
			Expect(findAzureDeploymentStackManagedResource(applied, nestedDeploymentID)).To(BeNil(), "nested deployment wrapper should not be listed as managed (leaf resources are)")

			By("verifying the NSG was actually created in the other resource group")
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			otherNSG, err := nsgClient.Get(ctx, *otherRG.Name, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should be created in the other resource group via the nested deployment")
			Expect(otherNSG.Properties).NotTo(BeNil(), "cross-RG NSG has no properties")
			Expect(otherNSG.Properties.ProvisioningState).To(HaveValue(Equal(armnetwork.ProvisioningStateSucceeded)), "cross-RG NSG should be in Succeeded provisioning state")
			_, err = nsgClient.Get(ctx, *stackRG.Name, nsgName, nil)
			Expect(isAzureCoreResponseErrorHTTP404(err)).To(BeTrue(), "NSG should not exist in the stack's own resource group")
		})

})
