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
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

// These tests exercise invalid Azure Deployment Stack operations expected to fail.
// They cover a stack targeting a non-existent resource group, a nested deployment
// targeting a missing resource group, and an RG-scoped stack directly defining a
// resource group (a subscription-scoped type at RG scope) for both new and
// pre-existing target resource groups — all are template or scope validation failures.
var _ = Describe("Deployment stack invalid operations", func() {
	// Applying a stack into a resource group that does not exist should fail. No cleanup is
	// needed: the resource group is never created and the apply fails before anything is made.
	It("fails to create a deployment stack in a non-existent resource group",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Negative, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			// Deliberately NOT created via tc.NewResourceGroup - this resource group does not exist.
			missingRGName := "ds-conflict-missing-rg-" + suffix
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix

			By("applying a deployment stack into a resource group that does not exist")
			_, err := createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, missingRGName, stackName,
				azureDeploymentStackWithNSGTest(nsgName, location, azureDeploymentStackTestSecurityRuleDescription, azureDeploymentStackTestDeleteResourcesOnUnmanage(), false), nil)
			GinkgoLogr.Info("apply into non-existent resource group result", "error", azureDeploymentStackTestErrString(err))
			Expect(err).To(HaveOccurred(), "applying a stack into a non-existent resource group should fail")
			Expect(err).To(MatchError(ContainSubstring("ResourceGroupNotFound")), "expected ResourceGroupNotFound when applying a stack into a non-existent resource group")
		})

	// A Nested deployment targeting a non-existing different resource group should fail.
	It("fails when an RG-scoped stack's nested deployment targets a non-existing different resource group",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Negative, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			stackRG, err := tc.NewResourceGroup(ctx, "ds-conflict-crossrg-missing", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create the stack resource group")
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			nsgName := "stack-nsg-" + suffix
			stackName := "stack-" + suffix
			missingRGName := "ds-conflict-missing-rg-" + suffix

			crossRGMissingTemplate := map[string]any{
				"$schema":        "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
				"contentVersion": "1.0.0.0",
				"resources": []any{
					map[string]any{
						"type":          "Microsoft.Resources/deployments",
						"apiVersion":    "2021-04-01",
						"name":          "cross-rg-missing-" + suffix,
						"resourceGroup": missingRGName,
						"properties": map[string]any{
							"mode":     "Incremental",
							"template": azureDeploymentStackTestNSGTemplate(nsgName, location, azureDeploymentStackTestSecurityRuleDescription),
						},
					},
				},
			}
			crossRGMissingStack := armdeploymentstacks.DeploymentStack{
				Properties: &armdeploymentstacks.DeploymentStackProperties{
					Template:                  crossRGMissingTemplate,
					BypassStackOutOfSyncError: to.Ptr(false),
					ActionOnUnmanage:          azureDeploymentStackTestDeleteResourcesOnUnmanage(),
					DenySettings:              &armdeploymentstacks.DenySettings{Mode: to.Ptr(armdeploymentstacks.DenySettingsModeNone)},
				},
			}

			By("applying an RG-scoped stack whose nested deployment targets a non-existing resource group")
			_, err = createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, *stackRG.Name, stackName, crossRGMissingStack, nil)
			GinkgoLogr.Info("cross-resource-group missing-RG stack apply result", "error", azureDeploymentStackTestErrString(err))
			Expect(err).To(HaveOccurred(), "nested deployment targeting a non-existing resource group should fail")
			Expect(err).To(MatchError(ContainSubstring("ResourceGroupNotFound")), "expected ResourceGroupNotFound when nested deployment targets a non-existing resource group")
		})

	// Direct resource group definition at RG scope is invalid (subscription-scoped type at RG scope),
	// when the RG is a new non existing different resource group.
	It("fails when an RG-scoped stack directly defines a new non existing different resource group",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Negative, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			rg, err := tc.NewResourceGroup(ctx, "ds-conflict-rg-direct", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			stackName := "stack-" + suffix
			newRGName := "new-different-rg-" + suffix

			directRGTemplate := map[string]any{
				"$schema":        "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
				"contentVersion": "1.0.0.0",
				"resources": []any{
					map[string]any{
						"type":       "Microsoft.Resources/resourceGroups",
						"apiVersion": "2021-04-01",
						"name":       newRGName,
						"location":   location,
					},
				},
			}
			directRGStack := armdeploymentstacks.DeploymentStack{
				Properties: &armdeploymentstacks.DeploymentStackProperties{
					Template:                  directRGTemplate,
					BypassStackOutOfSyncError: to.Ptr(false),
					ActionOnUnmanage:          azureDeploymentStackTestDeleteResourcesOnUnmanage(),
					DenySettings:              &armdeploymentstacks.DenySettings{Mode: to.Ptr(armdeploymentstacks.DenySettingsModeNone)},
				},
			}

			By("applying an RG-scoped stack that directly defines a resource group")
			_, err = createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, *rg.Name, stackName, directRGStack, nil)
			GinkgoLogr.Info("direct resource group stack apply result", "error", azureDeploymentStackTestErrString(err))
			Expect(err).To(HaveOccurred(), "RG-scoped stack directly defining a resource group should be rejected")
			Expect(err).To(MatchError(ContainSubstring("No HTTP resource was found that matches the request URI")), "expected UnknownFailure with mismatched resource URI when RG-scoped stack tries to define a subscription-scoped resourceGroups resource")
		})

	// Direct resource group definition at RG scope is invalid (subscription-scoped type at RG scope),
	// when the RG is a pre-existing different resource group.
	It("fails when an RG-scoped stack directly defines a pre-existing different resource group",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.Medium, labels.Negative, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()
			stackRG, err := tc.NewResourceGroup(ctx, "ds-conflict-rg-direct-exists", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create the stack resource group")
			otherRG, err := tc.NewResourceGroup(ctx, "ds-conflict-rg-other-exists", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create the other resource group")
			stacksClient := framework.Must(tc.GetARMDeploymentStacksClientFactory(ctx)).NewClient()
			suffix := rand.String(12)
			stackName := "stack-" + suffix

			directExistingRGTemplate := map[string]any{
				"$schema":        "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
				"contentVersion": "1.0.0.0",
				"resources": []any{
					map[string]any{
						"type":       "Microsoft.Resources/resourceGroups",
						"apiVersion": "2021-04-01",
						"name":       *otherRG.Name,
						"location":   location,
					},
				},
			}
			directExistingRGStack := armdeploymentstacks.DeploymentStack{
				Properties: &armdeploymentstacks.DeploymentStackProperties{
					Template:                  directExistingRGTemplate,
					BypassStackOutOfSyncError: to.Ptr(false),
					ActionOnUnmanage:          azureDeploymentStackTestDeleteResourcesOnUnmanage(),
					DenySettings:              &armdeploymentstacks.DenySettings{Mode: to.Ptr(armdeploymentstacks.DenySettingsModeNone)},
				},
			}

			By("applying an RG-scoped stack that directly defines a pre-existing different resource group")
			_, err = createOrUpdateAzureDeploymentStackAtResourceGroup(ctx, stacksClient, *stackRG.Name, stackName, directExistingRGStack, nil)
			GinkgoLogr.Info("direct pre-existing resource group stack apply result", "error", azureDeploymentStackTestErrString(err))
			Expect(err).To(HaveOccurred(), "RG-scoped stack directly defining a pre-existing resource group should be rejected")
			Expect(err).To(MatchError(ContainSubstring("No HTTP resource was found that matches the request URI")), "expected UnknownFailure with mismatched resource URI when RG-scoped stack tries to define a subscription-scoped resourceGroups resource")
		})

})
