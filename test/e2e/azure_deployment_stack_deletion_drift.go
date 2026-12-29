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
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v6"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

// These tests exercise how an Azure Deployment Stack reacts when a managed resource is
// DELETED out of band (as opposed to modified - see the out-of-sync file), then the stack is
// re-applied with the resource still in the template or dropped from it, with
// BypassStackOutOfSyncError off and on.
var _ = Describe("Deployment stack deletion-drift behavior", func() {
	// Delete out of band, re-apply WITH the NSG still in the template, bypass=false.
	// Observed: re-apply does NOT experience an out-of-sync error. It recreates the NSG (provisioningState Succeeded)
	// even with bypass=false. Deletion is treated as "needs recreate", not blocked.
	It("recreates the NSG on re-apply (BypassStackOutOfSyncError=false, NSG still in template) after the managed NSG is deleted out of band",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-deldrift-1a", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
			desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false)
			azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)
			azureDeploymentStackTestDeleteNSGOutOfBand(ctx, nsgClient, rgName, nsgName)

			By("re-applying with the NSG still in the template and BypassStackOutOfSyncError=false")
			reapplied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "re-apply with bypass=false and NSG still in template should recreate the deleted NSG")
			Expect(reapplied.Properties).NotTo(BeNil(), "re-applied deployment stack has no properties")
			Expect(reapplied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after re-apply")
			Expect(reapplied.Properties.Error).To(BeNil(), "re-applied stack should have no error when recreating the deleted NSG with bypass=false")
			recreated, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should be recreated by the re-apply (it is in the template)")
			Expect(recreated.Properties.ProvisioningState).To(HaveValue(Equal(armnetwork.ProvisioningStateSucceeded)), "recreated NSG should be in Succeeded provisioning state")
			managed := findAzureDeploymentStackManagedResource(reapplied, *recreated.ID)
			Expect(managed).NotTo(BeNil(), "recreated NSG should be listed as managed after re-apply")
			Expect(managed.Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "recreated NSG should be in managed status")
		})

	// Delete out of band, re-apply WITH the NSG in the template, bypass=true. The re-apply
	// should tolerate the drift and recreate the NSG (it is in the template).
	It("recreates the NSG on re-apply (BypassStackOutOfSyncError=true, NSG in template) after it is deleted out of band",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-deldrift-1b", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
			desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), true)
			azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)
			azureDeploymentStackTestDeleteNSGOutOfBand(ctx, nsgClient, rgName, nsgName)

			By("re-applying with the NSG still in the template and BypassStackOutOfSyncError=true")
			reapplied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), true), nil)
			Expect(err).NotTo(HaveOccurred(), "re-apply with bypass=true should tolerate the drift and succeed")
			Expect(reapplied.Properties).NotTo(BeNil(), "re-applied deployment stack has no properties")
			Expect(reapplied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after re-apply")
			Expect(reapplied.Properties.Error).To(BeNil(), "re-applied stack should have no error when recreating the deleted NSG with bypass=true")
			recreated, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "NSG should be recreated by the re-apply (it is in the template)")
			Expect(recreated.Properties.ProvisioningState).To(HaveValue(Equal(armnetwork.ProvisioningStateSucceeded)), "recreated NSG should be in Succeeded provisioning state")
			managed := findAzureDeploymentStackManagedResource(reapplied, *recreated.ID)
			Expect(managed).NotTo(BeNil(), "recreated NSG should be listed as managed after re-apply")
			Expect(managed.Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "recreated NSG should be in managed status")
		})

	// Delete out of band, re-apply WITHOUT the NSG in the template (dropped), bypass=false.
	// Observed: re-apply does NOT experience an out-of-sync error even with bypass=false; dropping a deleted resource
	// converges (desired [] matches actual gone), same as bypass=true.
	It("converges on re-apply (BypassStackOutOfSyncError=false, NSG dropped from template) after it is deleted out of band",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-deldrift-2a", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
			desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false)
			adoptedNSG := azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)
			azureDeploymentStackTestDeleteNSGOutOfBand(ctx, nsgClient, rgName, nsgName)

			By("re-applying with the NSG dropped from the template and BypassStackOutOfSyncError=false")
			converged, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNoResourcesTestStack(azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "re-apply with bypass=false and the NSG dropped should converge and succeed")
			Expect(converged.Properties).NotTo(BeNil(), "converged deployment stack has no properties")
			Expect(converged.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after converge")
			Expect(converged.Properties.Error).To(BeNil(), "converged stack should have no error when dropping the deleted NSG with bypass=false")
			Expect(findAzureDeploymentStackManagedResource(converged, *adoptedNSG.ID)).To(BeNil(), "deleted NSG should no longer be listed as managed after converging to an empty template")
			GinkgoLogr.Info("re-apply (NSG dropped from template) result after out-of-band delete, BypassStackOutOfSyncError=false", "error", azureDeploymentStackTestErrString(err))

			By("verifying the NSG remains deleted")
			_, err = nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(isAzureCoreResponseErrorHTTP404(err)).To(BeTrue(), "NSG should remain deleted after converging")
		})

	// Delete out of band, re-apply WITHOUT the NSG in the template (dropped), bypass=true.
	// The re-apply should tolerate the drift and converge (the NSG is already gone and no longer
	// wanted).
	It("converges on re-apply (BypassStackOutOfSyncError=true, NSG dropped from template) after it is deleted out of band",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-deldrift-2b", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
			desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), true)
			adoptedNSG := azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)
			azureDeploymentStackTestDeleteNSGOutOfBand(ctx, nsgClient, rgName, nsgName)

			By("re-applying with the NSG dropped from the template and BypassStackOutOfSyncError=true")
			converged, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNoResourcesTestStack(azureDeploymentStackTestDeleteResourcesOnUnmanage(), true), nil)
			Expect(err).NotTo(HaveOccurred(), "re-apply with bypass=true and the NSG dropped should converge and succeed")
			Expect(converged.Properties).NotTo(BeNil(), "converged deployment stack has no properties")
			Expect(converged.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after converge")
			Expect(findAzureDeploymentStackManagedResource(converged, *adoptedNSG.ID)).To(BeNil(), "deleted NSG should no longer be listed as managed after converging to an empty template with bypass=true")

			By("verifying the NSG remains deleted")
			_, err = nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(isAzureCoreResponseErrorHTTP404(err)).To(BeTrue(), "NSG should remain deleted after converging")
		})
})

// azureDeploymentStackTestDeleteNSGOutOfBand deletes the NSG via a direct ARM delete (bypassing
// the stack), asserting the delete itself succeeds.
func azureDeploymentStackTestDeleteNSGOutOfBand(ctx context.Context, nsgClient *armnetwork.SecurityGroupsClient, rgName, nsgName string) {
	GinkgoHelper()
	poller, err := nsgClient.BeginDelete(ctx, rgName, nsgName, nil)
	Expect(err).NotTo(HaveOccurred(), "failed to begin out-of-band NSG delete")
	_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
	Expect(err).NotTo(HaveOccurred(), "out-of-band NSG delete should succeed (DenySettings is None)")
}
