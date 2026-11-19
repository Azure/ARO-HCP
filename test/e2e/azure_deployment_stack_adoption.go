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
	"time"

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

// nsgAPIVersion is the ARM api-version used in deployment-stack templates for the Network
// Security Group, kept equal to the api-version the vendored armnetwork/v6 typed client sends
// so a resource created via the typed client and the same resource declared in a template
// describe it with the same contract. It is an independent literal (the SDK does not export
// its api-version); stack management matches on resource ID, not api-version, so a future
// armnetwork bump does not require chasing this value.
const nsgAPIVersion = "2024-05-01"

// nsgOpTimeout bounds a direct NSG create/update/get/delete plus its polling.
const nsgOpTimeout = 10 * time.Minute

// This test proves the Azure Deployment Stacks "adoption" behavior that any direct-to-stack
// migration relies on: a resource created directly (the analog of a resource created outside
// any stack) is taken over by a deployment stack whose template declares the same resource
// with identical attributes, without recreating or altering it. resourceGuid is the primary
// no-recreate witness: it is system-assigned and changes only on recreate.
var _ = Describe("Deployment stack adoption", func() {
	It("adopts a pre-existing NSG into a deployment stack without altering it",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.High, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-adoption-test", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			rgName := *rg.Name
			nsgClient := framework.Must(tc.GetARMNetworkClientFactory(ctx)).NewSecurityGroupsClient()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix
			GinkgoLogr.Info("deployment stack adoption test",
				"resourceGroup", rgName, "nsg", nsgName, "stack", stackName)

			// Phase 1: create the NSG directly (with one rule), the analog of a resource created
			// outside any stack — with-rule is the stronger identical-attributes check.
			By("creating the NSG directly")
			createCtx, cancelCreate := context.WithTimeout(ctx, nsgOpTimeout)
			defer cancelCreate()
			createPoller, err := nsgClient.BeginCreateOrUpdate(createCtx, rgName, nsgName, azureDeploymentStackTestDesiredNSGSDK(location, azureDeploymentStackTestSecurityRuleDescription), nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin NSG creation")
			created, err := createPoller.PollUntilDone(createCtx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
			Expect(err).NotTo(HaveOccurred(), "failed to create NSG")
			Expect(created.ID).NotTo(BeNil(), "created NSG has no resource ID")
			Expect(created.Properties).NotTo(BeNil(), "created NSG has no properties")
			Expect(created.Properties.ResourceGUID).NotTo(BeNil(), "created NSG has no resourceGuid (no-recreate witness)")
			nsgID := *created.ID
			beforeResourceGUID := *created.Properties.ResourceGUID

			// Phase 2: adopt the NSG into a deployment stack whose template declares the same NSG
			// with identical attributes. ActionOnUnmanage/DenySettings mirror the production
			// azuredeploymentstackdesires controller; bypass=false.
			By("adopting the NSG into a deployment stack with identical attributes")
			azureDeploymentStack := armdeploymentstacks.DeploymentStack{
				Properties: &armdeploymentstacks.DeploymentStackProperties{
					Template:                  azureDeploymentStackTestNSGTemplate(nsgName, location, azureDeploymentStackTestSecurityRuleDescription),
					BypassStackOutOfSyncError: to.Ptr(false),
					ActionOnUnmanage: &armdeploymentstacks.ActionOnUnmanage{
						Resources:        to.Ptr(armdeploymentstacks.UnmanageActionResourceModeDelete),
						ResourceGroups:   to.Ptr(armdeploymentstacks.UnmanageActionResourceGroupModeDetach),
						ManagementGroups: to.Ptr(armdeploymentstacks.UnmanageActionManagementGroupModeDetach),
					},
					DenySettings: &armdeploymentstacks.DenySettings{Mode: to.Ptr(armdeploymentstacks.DenySettingsModeNone)},
				},
			}
			applied, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName, azureDeploymentStack, nil)
			Expect(err).NotTo(HaveOccurred(), "deployment stack apply failed (adoption of the pre-existing NSG was rejected)")
			Expect(applied.Properties).NotTo(BeNil(), "applied deployment stack has no properties")
			Expect(applied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)),
				"deployment stack did not reach Succeeded provisioning state")

			// Phase 3a: the stack must now manage the NSG.
			By("verifying the stack manages the NSG")
			got, err := getAzureDeploymentStackAtResourceGroup(ctx, stacksClient, rgName, stackName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get deployment stack")
			Expect(got.Properties).NotTo(BeNil(), "deployment stack has no properties")
			Expect(got.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)),
				"deployment stack is not Succeeded on read-back")
			managed := findAzureDeploymentStackManagedResource(got, nsgID)
			Expect(managed).NotTo(BeNil(), "NSG is not listed among the stack's managed resources")
			Expect(managed.Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)),
				"NSG is present in the stack but not in the managed state")

			// Phase 3b: the NSG must be unchanged and NOT recreated.
			By("verifying the NSG was not altered or recreated")
			readResp, err := nsgClient.Get(ctx, rgName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to re-read NSG after adoption")
			after := readResp.SecurityGroup
			Expect(after.Properties).NotTo(BeNil(), "NSG has no properties on read-back")

			// The specific fields below are chosen to distinguish genuine adoption (the stack
			// takes over and updates the resource in place) from a delete-and-recreate, and to
			// confirm no attribute drift:
			//   - resourceGuid: system-assigned and immutable for the life of the resource, so it
			//     is the primary no-recreate witness. If the stack had deleted and recreated the
			//     NSG, this value would change; an unchanged value proves in-place adoption.
			Expect(after.Properties.ResourceGUID).To(HaveValue(Equal(beforeResourceGUID)),
				"NSG resourceGuid changed, meaning the stack deleted and recreated the resource instead of adopting it")
			//   - securityRules: inlined property we set with one rule at create and
			//     declared identically in the template; unchanged proves adoption did not
			//     rewrite the resource's properties.
			Expect(after.Properties.SecurityRules).To(HaveLen(1), "NSG securityRules changed after adoption")
			Expect(after.Properties.SecurityRules[0].Name).To(HaveValue(Equal(azureDeploymentStackTestNSGSecurityRuleName)), "NSG security rule was not preserved after adoption")
			//   - tags: set at create and declared identically in the template; unchanged proves
			//     adoption did not alter tags.
			Expect(after.Tags).To(HaveKeyWithValue("stack-test", HaveValue(Equal("managed"))),
				"NSG tags changed after adoption")
			//   - provisioningState: confirms the adopted resource is in a healthy terminal state,
			//     not mid-update or failed, after the stack took it over.
			Expect(after.Properties.ProvisioningState).To(HaveValue(Equal(armnetwork.ProvisioningStateSucceeded)),
				"NSG is not in the Succeeded provisioning state after adoption")
		})
})

// azureDeploymentStackTestNSGSecurityRuleName is the deterministic name for the single safe test rule used
// as the diff signal for deployment-stack learning tests. Priority 4096 is the lowest
// user priority (default rules sit at 65000+), Deny + * never opens access.
const azureDeploymentStackTestNSGSecurityRuleName = "prio-4096-deny"
const azureDeploymentStackTestSecurityRuleDescription = "e2e test rule"
const azureDeploymentStackTestSecurityRuleDescriptionVariant = "e2e test rule - variant"

// azureDeploymentStackTestSecurityRuleTemplate returns the ARM template fragment for the
// safe test security rule (inlined via properties.securityRules[] on the NSG). It is an
// inline property, not a separate Microsoft.Network/networkSecurityGroups/securityRules
// resource, so the stack tracks one managed ID (the NSG).
func azureDeploymentStackTestSecurityRuleTemplate(description string) map[string]any {
	return map[string]any{
		"name": azureDeploymentStackTestNSGSecurityRuleName,
		"properties": map[string]any{
			"priority":                 4096,
			"direction":                "Inbound",
			"access":                   "Deny",
			"protocol":                 "*",
			"sourceAddressPrefix":      "*",
			"sourcePortRange":          "*",
			"destinationAddressPrefix": "*",
			"destinationPortRange":     "*",
			"description":              description,
		},
	}
}

// azureDeploymentStackTestDesiredNSG returns the desired NSG SDK object for direct creates/adoptions.
func azureDeploymentStackTestDesiredNSGSDK(location, ruleDescription string) armnetwork.SecurityGroup {
	return armnetwork.SecurityGroup{
		Location: to.Ptr(location),
		Tags:     map[string]*string{"stack-test": to.Ptr("managed")},
		Properties: &armnetwork.SecurityGroupPropertiesFormat{
			SecurityRules: []*armnetwork.SecurityRule{azureDeploymentStackTestSecurityRuleSDK(ruleDescription)},
		},
	}
}

// azureDeploymentStackTestSecurityRuleSDK returns the typed SDK form of the safe test rule
// for direct NSG creates/updates via the armnetwork client.
func azureDeploymentStackTestSecurityRuleSDK(description string) *armnetwork.SecurityRule {
	return &armnetwork.SecurityRule{
		Name: to.Ptr(azureDeploymentStackTestNSGSecurityRuleName),
		Properties: &armnetwork.SecurityRulePropertiesFormat{
			Priority:                 to.Ptr[int32](4096),
			Direction:                to.Ptr(armnetwork.SecurityRuleDirectionInbound),
			Access:                   to.Ptr(armnetwork.SecurityRuleAccessDeny),
			Protocol:                 to.Ptr(armnetwork.SecurityRuleProtocolAsterisk),
			SourceAddressPrefix:      to.Ptr("*"),
			SourcePortRange:          to.Ptr("*"),
			DestinationAddressPrefix: to.Ptr("*"),
			DestinationPortRange:     to.Ptr("*"),
			Description:              to.Ptr(description),
		},
	}
}

// azureDeploymentStackTestNSGTemplate returns an ARM template declaring a single NSG (always
// with one safe deny rule) and the standard test tag. The description selects the rule's
// description; drift is a description change, not rule addition/removal. Do NOT repurpose it for other
// tests or add more knobs to it: if a test needs a different NSG shape, build its own
// template inline, because every stack test shares this one and changing it would affect
// all of them.
func azureDeploymentStackTestNSGTemplate(nsgName, location string, ruleDescription string) map[string]any {
	return map[string]any{
		"$schema":        "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
		"contentVersion": "1.0.0.0",
		"resources": []any{
			map[string]any{
				"type":       "Microsoft.Network/networkSecurityGroups",
				"apiVersion": nsgAPIVersion,
				"name":       nsgName,
				"location":   location,
				"tags":       map[string]any{"stack-test": "managed"},
				"properties": map[string]any{"securityRules": []any{azureDeploymentStackTestSecurityRuleTemplate(ruleDescription)}},
			},
		},
	}
}
