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

// These learning tests document how an Azure Deployment Stack with DenySettings None
// reacts to a managed resource drifting via an out-of-band modification. With no deny
// assignment, out-of-band modification always succeeds and the stack's subsequent
// re-apply or delete reconciles the drift and succeeds regardless of
// BypassStackOutOfSyncError (re-apply overwrites the description back to the template,
// delete removes the resource). All tests are therefore Positive.
var _ = Describe("Deployment stack out-of-sync behavior", func() {
	// BypassStackOutOfSyncError=false, modify out of band, re-apply the original (non-matching) template.
	// Observed: re-apply does NOT out-of-sync with DenySettings None; a second writer (direct NSG PUT)
	// is allowed and the stack reconciles on re-apply even with bypass=false.
	It("re-applies (BypassStackOutOfSyncError=false) after a managed NSG is modified out of band, reconciling the drift",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-bypass-1a", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG and adopting it into a deployment stack with identical attributes")
			desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
			desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false)
			adoptedNSG := azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)

			By("modifying the NSG out of band")
			got, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get NSG before out-of-band modify")
			Expect(got.Properties).NotTo(BeNil(), "NSG has no properties before out-of-band modify")
			Expect(got.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule before out-of-band modify")
			Expect(got.Properties.SecurityRules[0]).NotTo(BeNil(), "security rule was nil before out-of-band modify")
			Expect(got.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "security rule properties was nil before out-of-band modify")
			got.Properties.SecurityRules[0].Properties.Description = to.Ptr(azureDeploymentStackTestSecurityRuleDescriptionVariant)
			poller, err := nsgClient.BeginCreateOrUpdate(ctx, rgName, nsgName, got.SecurityGroup, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin out-of-band NSG modify")
			_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
			Expect(err).NotTo(HaveOccurred(), "out-of-band NSG modify should succeed (DenySettings is None)")

			By("re-applying the original template with BypassStackOutOfSyncError=false")
			reapplied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName, desiredStack, nil)
			Expect(err).NotTo(HaveOccurred(), "re-apply with bypass=false should still reconcile the drift when DenySettings is None")
			Expect(reapplied.Properties).NotTo(BeNil(), "re-applied deployment stack has no properties")
			Expect(reapplied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after re-apply")
			Expect(reapplied.Properties.Error).To(BeNil(), "re-applied stack should have no error")
			Expect(findAzureDeploymentStackManagedResource(reapplied, *adoptedNSG.ID)).NotTo(BeNil(), "NSG should still be listed as managed after re-apply with bypass=false")
			Expect(findAzureDeploymentStackManagedResource(reapplied, *adoptedNSG.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should still be in managed status after re-apply with bypass=false")

			By("verifying the NSG was reconciled to the template")
			nsg, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to re-read NSG after re-apply")
			Expect(nsg.Properties.ProvisioningState).To(HaveValue(Equal(armnetwork.ProvisioningStateSucceeded)), "reconciled NSG should be in Succeeded provisioning state")
			Expect(nsg.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule after re-apply")
			Expect(nsg.Properties.SecurityRules[0].Properties.Description).To(HaveValue(Equal(azureDeploymentStackTestSecurityRuleDescription)), "NSG should be reconciled to the template's base description after re-apply with bypass=false")
		})

	// BypassStackOutOfSyncError=false, modify out of band, delete. Delete should succeed (drift tolerated), and
	// with unmanage=Delete the managed NSG is removed.
	It("deletes (BypassStackOutOfSyncError=false) after a managed NSG is modified out of band (Deny None, drift tolerated on delete)",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-bypass-1b", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG and adopting it into a deployment stack with identical attributes")
			desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
			desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false)
			azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)

			By("modifying the NSG out of band")
			got, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get NSG before out-of-band modify")
			Expect(got.Properties).NotTo(BeNil(), "NSG has no properties before out-of-band modify")
			Expect(got.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule before out-of-band modify")
			Expect(got.Properties.SecurityRules[0]).NotTo(BeNil(), "security rule was nil before out-of-band modify")
			Expect(got.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "security rule properties was nil before out-of-band modify")
			got.Properties.SecurityRules[0].Properties.Description = to.Ptr(azureDeploymentStackTestSecurityRuleDescriptionVariant)
			poller, err := nsgClient.BeginCreateOrUpdate(ctx, rgName, nsgName, got.SecurityGroup, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin out-of-band NSG modify")
			_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
			Expect(err).NotTo(HaveOccurred(), "out-of-band NSG modify should succeed (DenySettings is None)")

			By("deleting the stack with BypassStackOutOfSyncError=false")
			err = deleteAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				buildAzureDeploymentStackTestDeleteOptions(armdeploymentstacks.UnmanageActionResourceModeDelete, false))
			Expect(err).NotTo(HaveOccurred(), "delete with BypassStackOutOfSyncError=false should still succeed when DenySettings is None (drift tolerated on delete)")

			_, err = nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(isAzureCoreResponseErrorHTTP404(err)).To(BeTrue(), "NSG should be deleted by unmanage=delete even after out-of-band modify with bypass=false")
		})

	// BypassStackOutOfSyncError=true, modify out of band, re-apply the original template. The re-apply should
	// succeed (drift tolerated). We then record whether the NSG still has the security rule to exercise
	// whether a successful re-apply reconciles the resource back to the template (no rule) or
	// leaves the out-of-band value (has rule).
	It("re-applies (BypassStackOutOfSyncError=true) after a managed NSG is modified out of band",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-bypass-2a", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG and adopting it into a deployment stack with identical attributes")
			desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
			desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), true)
			adoptedNSG := azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)

			By("modifying the NSG out of band")
			got, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get NSG before out-of-band modify")
			Expect(got.Properties).NotTo(BeNil(), "NSG has no properties before out-of-band modify")
			Expect(got.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule before out-of-band modify")
			Expect(got.Properties.SecurityRules[0]).NotTo(BeNil(), "security rule was nil before out-of-band modify")
			Expect(got.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "security rule properties was nil before out-of-band modify")
			got.Properties.SecurityRules[0].Properties.Description = to.Ptr(azureDeploymentStackTestSecurityRuleDescriptionVariant)
			poller, err := nsgClient.BeginCreateOrUpdate(ctx, rgName, nsgName, got.SecurityGroup, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin out-of-band NSG modify")
			_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
			Expect(err).NotTo(HaveOccurred(), "out-of-band NSG modify should succeed (DenySettings is None)")

			By("re-applying the original template with BypassStackOutOfSyncError=true")
			reapplied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				desiredStack, nil)
			Expect(err).NotTo(HaveOccurred(), "re-apply with BypassStackOutOfSyncError=true should tolerate the drift and succeed")
			Expect(reapplied.Properties).NotTo(BeNil(), "re-applied deployment stack has no properties")
			Expect(reapplied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after re-apply")
			Expect(reapplied.Properties.Error).To(BeNil(), "re-applied stack should have no error")
			Expect(findAzureDeploymentStackManagedResource(reapplied, *adoptedNSG.ID)).NotTo(BeNil(), "NSG should still be listed as managed after re-apply with bypass=true")
			Expect(findAzureDeploymentStackManagedResource(reapplied, *adoptedNSG.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should still be in managed status after re-apply with bypass=true")

			By("verifying the NSG was reconciled to the template")
			nsg, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to re-read NSG after re-apply")
			Expect(nsg.Properties.ProvisioningState).To(HaveValue(Equal(armnetwork.ProvisioningStateSucceeded)), "reconciled NSG should be in Succeeded provisioning state")
			Expect(nsg.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule after re-apply")
			Expect(nsg.Properties.SecurityRules[0]).NotTo(BeNil(), "security rule was nil after re-apply")
			Expect(nsg.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "security rule properties was nil after re-apply")
			Expect(nsg.Properties.SecurityRules[0].Properties.Description).To(HaveValue(Equal(azureDeploymentStackTestSecurityRuleDescription)), "NSG should be reconciled to the template's base description after re-apply with bypass=true")
		})

	// BypassStackOutOfSyncError=true, modify out of band, delete. Delete should succeed (drift tolerated), and
	// with unmanage=Delete the managed NSG is removed.
	It("deletes (BypassStackOutOfSyncError=true) after a managed NSG is modified out of band",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-bypass-2b", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG and adopting it into a deployment stack with identical attributes")
			desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
			desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), true)
			azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)

			By("modifying the NSG out of band")
			got, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get NSG before out-of-band modify")
			Expect(got.Properties).NotTo(BeNil(), "NSG has no properties before out-of-band modify")
			Expect(got.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule before out-of-band modify")
			Expect(got.Properties.SecurityRules[0]).NotTo(BeNil(), "security rule was nil before out-of-band modify")
			Expect(got.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "security rule properties was nil before out-of-band modify")
			got.Properties.SecurityRules[0].Properties.Description = to.Ptr(azureDeploymentStackTestSecurityRuleDescriptionVariant)
			poller, err := nsgClient.BeginCreateOrUpdate(ctx, rgName, nsgName, got.SecurityGroup, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin out-of-band NSG modify")
			_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
			Expect(err).NotTo(HaveOccurred(), "out-of-band NSG modify should succeed (DenySettings is None)")

			By("deleting the stack with BypassStackOutOfSyncError=true and unmanage=delete")
			err = deleteAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				buildAzureDeploymentStackTestDeleteOptions(armdeploymentstacks.UnmanageActionResourceModeDelete, true))
			Expect(err).NotTo(HaveOccurred(), "delete with BypassStackOutOfSyncError=true should tolerate the drift and succeed")

			_, err = nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(isAzureCoreResponseErrorHTTP404(err)).To(BeTrue(), "NSG should be deleted by unmanage=delete")
		})

	// Adopt with BypassStackOutOfSyncError=true, re-apply to flip BypassStackOutOfSyncError=false (no drift yet, succeeds), then
	// modify out of band, then re-apply with BypassStackOutOfSyncError=false. The final re-apply should succeed (drift tolerated).
	It("re-applies after flipping to BypassStackOutOfSyncError=false then modifying the NSG out of band (Deny Settings None, drift tolerated on re-apply)",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-bypass-3a", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG and adopting it into a deployment stack with identical attributes")
			desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
			desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), true)
			adoptedNSG := azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)

			By("flipping the stack to BypassStackOutOfSyncError=false (no drift yet)")
			updatedStack, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "flipping BypassStackOutOfSyncError to false should succeed when there is no drift")
			Expect(updatedStack.Properties).NotTo(BeNil(), "updated deployment stack has no properties")
			Expect(updatedStack.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after update")
			Expect(updatedStack.Properties.Error).To(BeNil(), "updated deployment stack should have no error")
			Expect(findAzureDeploymentStackManagedResource(updatedStack, *adoptedNSG.ID)).NotTo(BeNil(), "NSG should still be listed as managed after re-apply with bypass=true")
			Expect(findAzureDeploymentStackManagedResource(updatedStack, *adoptedNSG.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should still be in managed status after update with bypass=false")

			By("modifying the NSG out of band")
			got, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get NSG before out-of-band modify")
			Expect(got.Properties).NotTo(BeNil(), "NSG has no properties before out-of-band modify")
			Expect(got.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule before out-of-band modify")
			Expect(got.Properties.SecurityRules[0]).NotTo(BeNil(), "security rule was nil before out-of-band modify")
			Expect(got.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "security rule properties was nil before out-of-band modify")
			got.Properties.SecurityRules[0].Properties.Description = to.Ptr(azureDeploymentStackTestSecurityRuleDescriptionVariant)
			poller, err := nsgClient.BeginCreateOrUpdate(ctx, rgName, nsgName, got.SecurityGroup, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin out-of-band NSG modify")
			_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
			Expect(err).NotTo(HaveOccurred(), "out-of-band NSG modify should succeed (DenySettings is None)")

			By("re-applying with BypassStackOutOfSyncError=false after the out-of-band modify")
			reapplied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "re-apply with BypassStackOutOfSyncError=false should tolerate the drift and succeed")
			Expect(reapplied.Properties).NotTo(BeNil(), "re-applied deployment stack has no properties")
			Expect(reapplied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after re-apply")
			Expect(reapplied.Properties.Error).To(BeNil(), "re-applied stack should have no error")
			Expect(findAzureDeploymentStackManagedResource(reapplied, *adoptedNSG.ID)).NotTo(BeNil(), "NSG should still be listed as managed after re-apply with bypass=false")
			Expect(findAzureDeploymentStackManagedResource(reapplied, *adoptedNSG.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should still be in managed status after re-apply with bypass=false")

			By("verifying the NSG was reconciled to the template")
			nsg, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to re-read NSG after re-apply")
			Expect(nsg.Properties.ProvisioningState).To(HaveValue(Equal(armnetwork.ProvisioningStateSucceeded)), "reconciled NSG should be in Succeeded provisioning state")
			Expect(nsg.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule after re-apply")
			Expect(nsg.Properties.SecurityRules[0]).NotTo(BeNil(), "security rule was nil after re-apply")
			Expect(nsg.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "security rule properties was nil after re-apply")
			Expect(nsg.Properties.SecurityRules[0].Properties.Description).To(HaveValue(Equal(azureDeploymentStackTestSecurityRuleDescription)), "NSG should be reconciled to the template's base description after re-apply with bypass=false")
		})

	// Adopt with BypassStackOutOfSyncError=true, re-apply to flip BypassStackOutOfSyncError=false (no drift yet, succeeds), then
	// modify out of band, then delete with BypassStackOutOfSyncError=false. The delete should succeed (drift tolerated).
	It("deletes after flipping to BypassStackOutOfSyncError=false then modifying the NSG out of band (Deny Settings None, drift tolerated on delete)",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-bypass-3b", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG and adopting it into a deployment stack with identical attributes")
			desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
			desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), true)
			adoptedNSG := azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)

			By("flipping the stack to BypassStackOutOfSyncError=false (no drift yet)")
			reapplied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "flipping BypassStackOutOfSyncError to false should succeed when there is no drift")
			Expect(reapplied.Properties).NotTo(BeNil(), "re-applied deployment stack has no properties")
			Expect(reapplied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after reapply")
			Expect(reapplied.Properties.Error).To(BeNil(), "re-applied stack should have no error")
			Expect(findAzureDeploymentStackManagedResource(reapplied, *adoptedNSG.ID)).NotTo(BeNil(), "NSG should still be listed as managed after reapply with bypass=false")
			Expect(findAzureDeploymentStackManagedResource(reapplied, *adoptedNSG.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should still be in managed status after reapply with bypass=false")

			By("modifying the NSG out of band")
			got, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get NSG before out-of-band modify")
			Expect(got.Properties).NotTo(BeNil(), "NSG has no properties before out-of-band modify")
			Expect(got.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule before out-of-band modify")
			Expect(got.Properties.SecurityRules[0]).NotTo(BeNil(), "security rule was nil before out-of-band modify")
			Expect(got.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "security rule properties was nil before out-of-band modify")
			got.Properties.SecurityRules[0].Properties.Description = to.Ptr(azureDeploymentStackTestSecurityRuleDescriptionVariant)
			poller, err := nsgClient.BeginCreateOrUpdate(ctx, rgName, nsgName, got.SecurityGroup, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin out-of-band NSG modify")
			_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
			Expect(err).NotTo(HaveOccurred(), "out-of-band NSG modify should succeed (DenySettings is None)")

			By("deleting with BypassStackOutOfSyncError=false after the out-of-band modify")
			err = deleteAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				buildAzureDeploymentStackTestDeleteOptions(armdeploymentstacks.UnmanageActionResourceModeDelete, false))
			Expect(err).NotTo(HaveOccurred(), "delete with BypassStackOutOfSyncError=false should still succeed when DenySettings is None (drift tolerated on delete)")

			By("verifying the NSG was deleted")
			_, err = nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(isAzureCoreResponseErrorHTTP404(err)).To(BeTrue(), "NSG should be deleted by unmanage=delete even after out-of-band modify with bypass=false")
		})

	// BypassStackOutOfSyncError=false, modify out of band, re-apply with a template that MATCHES the drifted
	// value. The re-apply should succeed (drift tolerated).
	It("re-applies (BypassStackOutOfSyncError=false) even when the template matches the out-of-band value (Deny Settings None, drift tolerated on re-apply)",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-bypass-4a", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG and adopting it into a deployment stack with identical attributes")
			desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
			desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false)
			adoptedNSG := azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)

			By("modifying the NSG out of band")
			got, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get NSG before out-of-band modify")
			Expect(got.Properties).NotTo(BeNil(), "NSG has no properties before out-of-band modify")
			Expect(got.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule before out-of-band modify")
			Expect(got.Properties.SecurityRules[0]).NotTo(BeNil(), "security rule was nil before out-of-band modify")
			Expect(got.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "security rule properties was nil before out-of-band modify")
			got.Properties.SecurityRules[0].Properties.Description = to.Ptr(azureDeploymentStackTestSecurityRuleDescriptionVariant)
			poller, err := nsgClient.BeginCreateOrUpdate(ctx, rgName, nsgName, got.SecurityGroup, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin out-of-band NSG modify")
			_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
			Expect(err).NotTo(HaveOccurred(), "out-of-band NSG modify should succeed (DenySettings is None)")

			By("re-applying with BypassStackOutOfSyncError=false and a template matching the drift (drifted description)")
			reapplied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescriptionVariant, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			Expect(err).NotTo(HaveOccurred(), "re-apply with BypassStackOutOfSyncError=false and a matching template should succeed")
			Expect(reapplied.Properties).NotTo(BeNil(), "re-applied deployment stack has no properties")
			Expect(reapplied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after re-apply")
			Expect(reapplied.Properties.Error).To(BeNil(), "re-applied stack should have no error")
			Expect(findAzureDeploymentStackManagedResource(reapplied, *adoptedNSG.ID)).NotTo(BeNil(), "NSG should still be listed as managed after re-apply with bypass=false")
			Expect(findAzureDeploymentStackManagedResource(reapplied, *adoptedNSG.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should still be in managed status after re-apply with bypass=false")

			By("verifying the NSG was reconciled to the template")
			nsg, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to re-read NSG after re-apply")
			Expect(nsg.Properties.ProvisioningState).To(HaveValue(Equal(armnetwork.ProvisioningStateSucceeded)), "reconciled NSG should be in Succeeded provisioning state")
			Expect(nsg.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule after re-apply")
			Expect(nsg.Properties.SecurityRules[0]).NotTo(BeNil(), "security rule was nil after re-apply")
			Expect(nsg.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "security rule properties was nil after re-apply")
			Expect(nsg.Properties.SecurityRules[0].Properties.Description).To(HaveValue(Equal(azureDeploymentStackTestSecurityRuleDescriptionVariant)), "NSG should be reconciled to the template's drifted description after re-apply with bypass=false")
		})

	// BypassStackOutOfSyncError=true, modify out of band, re-apply with a template that MATCHES the drifted
	// value. Succeeds (drift tolerated); the final value should remain the matched value.
	It("re-applies (BypassStackOutOfSyncError=true) with a template matching the out-of-band value",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-bypass-4b", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("creating the NSG and adopting it into a deployment stack with identical attributes")
			desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
			desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), true)
			adoptedNSG := azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)

			By("modifying the NSG out of band")
			got, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get NSG before out-of-band modify")
			Expect(got.Properties).NotTo(BeNil(), "NSG has no properties before out-of-band modify")
			Expect(got.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule before out-of-band modify")
			Expect(got.Properties.SecurityRules[0]).NotTo(BeNil(), "security rule was nil before out-of-band modify")
			Expect(got.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "security rule properties was nil before out-of-band modify")
			got.Properties.SecurityRules[0].Properties.Description = to.Ptr(azureDeploymentStackTestSecurityRuleDescriptionVariant)
			poller, err := nsgClient.BeginCreateOrUpdate(ctx, rgName, nsgName, got.SecurityGroup, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin out-of-band NSG modify")
			_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
			Expect(err).NotTo(HaveOccurred(), "out-of-band NSG modify should succeed (DenySettings is None)")

			By("re-applying with BypassStackOutOfSyncError=true and a template matching the drift (drifted description)")
			reapplied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescriptionVariant, azureDeploymentStackTestDeleteResourcesOnUnmanage(), true), nil)
			Expect(err).NotTo(HaveOccurred(), "re-apply with BypassStackOutOfSyncError=true and a matching template should succeed")
			Expect(reapplied.Properties).NotTo(BeNil(), "re-applied deployment stack has no properties")
			Expect(reapplied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after re-apply")
			Expect(reapplied.Properties.Error).To(BeNil(), "re-applied stack should have no error")
			Expect(findAzureDeploymentStackManagedResource(reapplied, *adoptedNSG.ID)).NotTo(BeNil(), "NSG should still be listed as managed after re-apply with bypass=true")
			Expect(findAzureDeploymentStackManagedResource(reapplied, *adoptedNSG.ID).Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should still be in managed status after re-apply with bypass=true")

			By("verifying the NSG was reconciled to the template")
			nsg, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to re-read NSG after re-apply")
			Expect(nsg.Properties.ProvisioningState).To(HaveValue(Equal(armnetwork.ProvisioningStateSucceeded)), "reconciled NSG should be in Succeeded provisioning state")
			Expect(nsg.Properties.SecurityRules).To(HaveLen(1), "NSG should have one security rule after re-apply")
			Expect(nsg.Properties.SecurityRules[0]).NotTo(BeNil(), "security rule was nil after re-apply")
			Expect(nsg.Properties.SecurityRules[0].Properties).NotTo(BeNil(), "security rule properties was nil after re-apply")
			Expect(nsg.Properties.SecurityRules[0].Properties.Description).To(HaveValue(Equal(azureDeploymentStackTestSecurityRuleDescriptionVariant)), "NSG should be reconciled to the template's drifted description after re-apply with bypass=true")
		})

	// baseline-false / baseline-true: with no follow-up stack operation, an out-of-band modify
	// always succeeds and is observed regardless of the BypassStackOutOfSyncError setting (DenySettings is None).
	for _, bc := range []struct {
		name                      string
		bypassStackOutOfSyncError bool
		prefix                    string
	}{
		{name: "BypassStackOutOfSyncError=false", bypassStackOutOfSyncError: false, prefix: "ds-bypass-base-false"},
		{name: "BypassStackOutOfSyncError=true", bypassStackOutOfSyncError: true, prefix: "ds-bypass-base-true"},
	} {
		It("allows and observes an out-of-band NSG modification independent of "+bc.name,
			labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Positive, labels.MIContainers(0),
			func(ctx context.Context) {
				tc := framework.NewTestContext()
				location := tc.Location()
				rg, err := tc.NewResourceGroup(ctx, bc.prefix, location)
				Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
				rgName := *rg.Name
				nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
				stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
				suffix := rand.String(12)
				nsgName := "stack-nsg-" + suffix
				stackName := "stack-" + suffix

				By("creating the NSG and adopting it into a deployment stack with identical attributes")
				desiredNSG := azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription)
				desiredStack := azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), bc.bypassStackOutOfSyncError)
				beforeNSG := azureDeploymentStackTestAdoptNSG(ctx, nsgClient, stacksClient, rgName, nsgName, stackName, desiredNSG, desiredStack)

				By("modifying the NSG out of band")
				got, err := nsgClient.Get(ctx, rgName, nsgName, nil)
				Expect(err).NotTo(HaveOccurred(), "failed to get NSG before out-of-band modify")
				got.Properties.SecurityRules[0].Properties.Description = to.Ptr(azureDeploymentStackTestSecurityRuleDescriptionVariant)
				poller, err := nsgClient.BeginCreateOrUpdate(ctx, rgName, nsgName, got.SecurityGroup, nil)
				Expect(err).NotTo(HaveOccurred(), "failed to begin out-of-band NSG modify")
				_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
				Expect(err).NotTo(HaveOccurred(), "out-of-band NSG modify should succeed (DenySettings is None)")

				By("verifying the out-of-band change is observed and the resource was not recreated")
				readResp, err := nsgClient.Get(ctx, rgName, nsgName, nil)
				Expect(err).NotTo(HaveOccurred(), "failed to re-read NSG after out-of-band modify")
				Expect(readResp.Properties.SecurityRules).To(HaveLen(1), "out-of-band rule should be observed regardless of the stack BypassStackOutOfSyncError setting")
				Expect(*readResp.Properties.SecurityRules[0].Properties.Description).To(Equal(azureDeploymentStackTestSecurityRuleDescriptionVariant), "out-of-band rule description should be observed")
				Expect(readResp.Properties.ResourceGUID).To(HaveValue(Equal(*beforeNSG.Properties.ResourceGUID)),
					"out-of-band modify should update in place, not recreate the resource")
			})
	}
})

// azureDeploymentStackWithNSGTest builds a DeploymentStack managing one NSG
// (securityRules description per templateDescription), with the caller-supplied ActionOnUnmanage and
// BypassStackOutOfSyncError, and DenySettings None. Use the azureDeploymentStackTest*OnUnmanage
// helpers to supply actionOnUnmanage.
func azureDeploymentStackWithNSGTest(nsgName, location string, templateDescription string, actionOnUnmanage *armdeploymentstacks.ActionOnUnmanage, bypassStackOutOfSyncError bool) armdeploymentstacks.DeploymentStack {
	return armdeploymentstacks.DeploymentStack{
		Properties: &armdeploymentstacks.DeploymentStackProperties{
			Template:                  azureDeploymentStackTestNSGTemplate(nsgName, location, templateDescription),
			BypassStackOutOfSyncError: to.Ptr(bypassStackOutOfSyncError),
			ActionOnUnmanage:          actionOnUnmanage,
			DenySettings:              &armdeploymentstacks.DenySettings{Mode: to.Ptr(armdeploymentstacks.DenySettingsModeNone)},
		},
	}
}

// azureDeploymentStackTestDeleteResourcesOnUnmanage returns an ActionOnUnmanage that DELETES
// managed resources (and detaches resource groups / management groups, which do not apply at
// resource-group scope) when they leave the stack.
func azureDeploymentStackTestDeleteResourcesOnUnmanage() *armdeploymentstacks.ActionOnUnmanage {
	return &armdeploymentstacks.ActionOnUnmanage{
		Resources:        to.Ptr(armdeploymentstacks.UnmanageActionResourceModeDelete),
		ResourceGroups:   to.Ptr(armdeploymentstacks.UnmanageActionResourceGroupModeDetach),
		ManagementGroups: to.Ptr(armdeploymentstacks.UnmanageActionManagementGroupModeDetach),
	}
}

// azureDeploymentStackTestDetachResourcesOnUnmanage returns an ActionOnUnmanage that DETACHES
// (leaves in place) managed resources when they leave the stack.
func azureDeploymentStackTestDetachResourcesOnUnmanage() *armdeploymentstacks.ActionOnUnmanage {
	return &armdeploymentstacks.ActionOnUnmanage{
		Resources:        to.Ptr(armdeploymentstacks.UnmanageActionResourceModeDetach),
		ResourceGroups:   to.Ptr(armdeploymentstacks.UnmanageActionResourceGroupModeDetach),
		ManagementGroups: to.Ptr(armdeploymentstacks.UnmanageActionManagementGroupModeDetach),
	}
}

// buildAzureDeploymentStackTestDeleteOptions builds the stack delete options with the given resources
// unmanage action and BypassStackOutOfSyncError.
func buildAzureDeploymentStackTestDeleteOptions(resourcesUnmanage armdeploymentstacks.UnmanageActionResourceMode, bypassStackOutOfSyncError bool) *armdeploymentstacks.ClientBeginDeleteAtResourceGroupOptions {
	return &armdeploymentstacks.ClientBeginDeleteAtResourceGroupOptions{
		UnmanageActionResources:        to.Ptr(resourcesUnmanage),
		UnmanageActionResourceGroups:   to.Ptr(armdeploymentstacks.UnmanageActionResourceGroupModeDetach),
		UnmanageActionManagementGroups: to.Ptr(armdeploymentstacks.UnmanageActionManagementGroupModeDetach),
		BypassStackOutOfSyncError:      to.Ptr(bypassStackOutOfSyncError),
	}
}

// azureDeploymentStackTestAdoptNSG creates the NSG from the desired object, then adopts it
// into the desired stack, asserting both succeed and the NSG is managed. The caller builds
// the desired NSG and stack (e.g., via azureDeploymentStackWithNSGTest helpers) and passes
// them in; rgName/nsgName/stackName are still required as URL path params. Returns the
// created NSG (ID + resourceGuid witness) so callers can assert no-recreate and managed state without re-fetching.
func azureDeploymentStackTestAdoptNSG(ctx context.Context, nsgClient *armnetwork.SecurityGroupsClient, stacksClient *armdeploymentstacks.Client, rgName, nsgName, stackName string, desiredNSG armnetwork.SecurityGroup, desiredStack armdeploymentstacks.DeploymentStack) *armnetwork.SecurityGroup {
	GinkgoHelper()
	createPoller, err := nsgClient.BeginCreateOrUpdate(ctx, rgName, nsgName, desiredNSG, nil)
	Expect(err).NotTo(HaveOccurred(), "failed to begin NSG creation")
	created, err := createPoller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
	Expect(err).NotTo(HaveOccurred(), "failed to create NSG")

	applied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName, desiredStack, nil)
	Expect(err).NotTo(HaveOccurred(), "failed to adopt NSG into the deployment stack")
	Expect(applied.Properties).NotTo(BeNil(), "applied deployment stack has no properties")
	Expect(applied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)), "deployment stack did not reach Succeeded provisioning state after adoption")
	managed := findAzureDeploymentStackManagedResource(applied, *created.ID)
	Expect(managed).NotTo(BeNil(), "NSG is not managed by the stack after adoption")
	Expect(managed.Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)), "NSG should be in managed status after adoption")
	return &created.SecurityGroup
}

func azureDeploymentStackTestGetNSGSecurityRuleDescription(ctx context.Context, nsgClient *armnetwork.SecurityGroupsClient, rgName, nsgName string) (string, error) {
	resp, err := nsgClient.Get(ctx, rgName, nsgName, nil)
	if err != nil {
		return "", err
	}
	if resp.Properties == nil || len(resp.Properties.SecurityRules) == 0 || resp.Properties.SecurityRules[0].Properties == nil || resp.Properties.SecurityRules[0].Properties.Description == nil {
		return "", nil
	}
	return *resp.Properties.SecurityRules[0].Properties.Description, nil
}

// azureDeploymentStackTestErrString renders an error for structured logging without panicking on nil.
func azureDeploymentStackTestErrString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
