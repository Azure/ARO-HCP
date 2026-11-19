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

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v6"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

// These tests exercise how an Azure Deployment Stack reconciles the managed resources
// toward the template: dropping a resource from the template applies ActionOnUnmanage to it,
// and adopting a resource whose attributes differ from the template reconciles it to the
// template.
var _ = Describe("Deployment stack reconcile behavior", func() {
	// Dropping a managed resource from the template deletes it when onUnmanage=delete.
	It("deletes a resource dropped from the template when the stack uses onUnmanage=delete",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-reconcile-drop-delete", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG via a deployment stack (onUnmanage=delete)")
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

			By("re-applying the stack with the NSG dropped from the template")
			updated, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNoResourcesTestStack(azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "re-apply with an empty template should succeed")
			Expect(updated.Properties).NotTo(BeNil(), "updated deployment stack has no properties")
			Expect(updated.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after re-apply")
			Expect(findAzureDeploymentStackManagedResource(updated, *nsg.ID)).To(BeNil(), "NSG should no longer be listed as managed after being dropped from the template")

			By("verifying the dropped NSG was deleted")
			_, err = nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(isAzureCoreResponseErrorHTTP404(err)).To(BeTrue(), "NSG dropped from the template should be deleted with onUnmanage=delete")
		})

	// Dropping a managed resource from the template detaches it when onUnmanage=detach;
	// the detached NSG stays in the test RG and is cleaned up by the resource-group teardown.
	It("leaves a resource dropped from the template in place when the stack uses onUnmanage=detach",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-reconcile-drop-detach", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG via a deployment stack (onUnmanage=detach)")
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

			By("re-applying the stack with the NSG dropped from the template")
			updated, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNoResourcesTestStack(azureDeploymentStackTestDetachResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "re-apply with an empty template should succeed")
			Expect(updated.Properties).NotTo(BeNil(), "updated deployment stack has no properties")
			Expect(updated.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after re-apply")
			Expect(findAzureDeploymentStackManagedResource(updated, *nsg.ID)).To(BeNil(), "NSG should no longer be listed as managed after being dropped from the template")

			By("verifying the dropped NSG remains (detached, cleaned up by the resource-group teardown)")
			_, err = nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG dropped from the template should remain with onUnmanage=detach")
		})

	// Adopting a pre-existing resource whose rule description differs from the template
	// reconciles it to the template's value in place (no recreation). BypassStackOutOfSyncError
	// is false — adoption itself does not trigger out-of-sync handling; it applies the template.
	It("reconciles a pre-existing resource's rule description to the template on adoption (BypassStackOutOfSyncError=false, no recreation)",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-reconcile-diff", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG directly with one security rule (drifted description)")
			createPoller, err := nsgClient.BeginCreateOrUpdate(ctx, rgName, nsgName, azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescriptionVariant), nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin NSG creation")
			created, err := createPoller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
			Expect(err).NotTo(HaveOccurred(), "failed to create NSG")
			beforeResourceGUID := *created.Properties.ResourceGUID

			By("adopting it into a stack whose template declares the base rule description")
			applied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "failed to adopt the NSG into the stack")
			Expect(applied.Properties).NotTo(BeNil(), "applied deployment stack has no properties")
			Expect(applied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after adoption")
			managed := findAzureDeploymentStackManagedResource(applied, *created.ID)
			Expect(managed).NotTo(BeNil(), "NSG should be managed by the stack after adoption")
			Expect(managed.Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should be in managed status after adoption")

			By("verifying adoption overwrote the rule description to match the template")
			nsg, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to re-read NSG after adoption")
			Expect(nsg.Properties.ProvisioningState).To(HaveValue(Equal(armnetwork.ProvisioningStateSucceeded)), "adopted NSG should be in Succeeded provisioning state")
			Expect(nsg.Properties.SecurityRules).To(HaveLen(1), "adopted NSG should have one security rule after adoption")
			Expect(nsg.Properties.SecurityRules[0].Properties.Description).To(HaveValue(Equal(azureDeploymentStackTestSecurityRuleDescription)), "adoption should reconcile the rule description to the template value")
			Expect(nsg.Properties.ResourceGUID).To(HaveValue(Equal(beforeResourceGUID)),
				"adoption should update the resource in place, not recreate it")
		})

	// Nested deployment in same RG is flattened: stack manages the leaf NSG, not the wrapper.
	It("flattens a nested deployment in the same resource group (manages the leaf NSG, not the deployment)",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-reconcile-nested-same", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			nestedTemplate := map[string]any{
				"$schema":        "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
				"contentVersion": "1.0.0.0",
				"resources": []any{
					map[string]any{
						"type":       "Microsoft.Resources/deployments",
						"apiVersion": "2021-04-01",
						"name":       "nested-same-" + suffix,
						"properties": map[string]any{
							"mode":     "Incremental",
							"template": azureDeploymentStackTestNSGTemplate(nsgName, location, azureDeploymentStackTestSecurityRuleDescription),
						},
					},
				},
			}
			nestedStack := armdeploymentstacks.DeploymentStack{
				Properties: &armdeploymentstacks.DeploymentStackProperties{
					Template:                  nestedTemplate,
					BypassStackOutOfSyncError: to.Ptr(false),
					ActionOnUnmanage:          azureDeploymentStackTestDeleteResourcesOnUnmanage(),
					DenySettings:              &armdeploymentstacks.DenySettings{Mode: to.Ptr(armdeploymentstacks.DenySettingsModeNone)},
				},
			}

			By("creating the NSG via a deployment stack that wraps it in a nested deployment in the same RG")
			applied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName, nestedStack, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to create the deployment stack with nested deployment")
			Expect(applied.Properties).NotTo(BeNil(), "applied deployment stack has no properties")
			Expect(applied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state")
			nsg, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should have been created via the nested deployment")

			By("verifying the stack manages the leaf NSG, not the deployment wrapper")
			nestedDeploymentID := *rg.ID + "/providers/Microsoft.Resources/deployments/nested-same-" + suffix
			Expect(findAzureDeploymentStackManagedResource(applied, nestedDeploymentID)).To(BeNil(), "nested deployment wrapper should not be listed as managed (leaf is)")
			Expect(findAzureDeploymentStackManagedResource(applied, *nsg.ID)).NotTo(BeNil(), "leaf NSG should be managed by the stack (flattened)")
			Expect(findAzureDeploymentStackManagedResource(applied, *nsg.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "leaf NSG should be in managed status")
		})
})

// azureDeploymentStackWithNoResourcesTestStack builds a DeploymentStack with an empty template
// (no resources), used to drop a previously-managed resource so the stack's ActionOnUnmanage
// applies to it.
func azureDeploymentStackWithNoResourcesTestStack(actionOnUnmanage *armdeploymentstacks.ActionOnUnmanage, bypassStackOutOfSyncError bool) armdeploymentstacks.DeploymentStack {
	return armdeploymentstacks.DeploymentStack{
		Properties: &armdeploymentstacks.DeploymentStackProperties{
			Template: map[string]any{
				"$schema":        "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
				"contentVersion": "1.0.0.0",
				"resources":      []any{},
			},
			BypassStackOutOfSyncError: to.Ptr(bypassStackOutOfSyncError),
			ActionOnUnmanage:          actionOnUnmanage,
			DenySettings:              &armdeploymentstacks.DenySettings{Mode: to.Ptr(armdeploymentstacks.DenySettingsModeNone)},
		},
	}
}
