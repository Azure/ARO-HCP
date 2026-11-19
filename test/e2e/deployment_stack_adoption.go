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
	"strings"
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

// nsgAPIVersion is the ARM api-version used in the deployment-stack template for the
// Network Security Group. It is kept equal to the api-version the vendored armnetwork/v6
// typed client sends (see securitygroups_client.go) so the Phase 1 create and the Phase 2
// stack template describe the resource with the same contract.
//
// This is deliberately an independent literal, not derived from the SDK: the SDK does not
// export its api-version. Adoption matches on resource ID, not api-version, so a future
// armnetwork bump that moves the typed client to a newer api-version does NOT require
// chasing this literal; the only realistic failure is ARM eventually retiring this
// api-version, which surfaces as a clear "unsupported api-version" error on the template PUT.
const nsgAPIVersion = "2024-05-01"

// This test proves the Azure Deployment Stacks "adoption" behavior that the role/deny
// assignments migration relies on: a resource created directly (the analog of the old
// direct-call controller) is taken over by a deployment stack whose template declares the
// same resource with identical attributes, without recreating or altering it.
//
// A Network Security Group with zero rules is used as a cheap ($0), fast, parallel-safe,
// single-resource stand-in (no child resources, like a role/deny assignment). resourceGuid
// is the primary no-recreate witness: it is system-assigned and changes only on recreate.
var _ = Describe("Deployment stack adoption", func() {
	It("adopts a pre-existing NSG into a deployment stack without altering it",
		labels.RequireNothing, labels.AroRpApiCompatible, labels.High, labels.Positive, labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()
			location := tc.Location()

			resourceGroup, err := tc.NewResourceGroup(ctx, "ds-adoption-test", location)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group")
			resourceGroupName := *resourceGroup.Name

			// Generate the NSG and stack names once and reuse the SAME values in Phase 1 and
			// Phase 2. Identical name produces an identical resource ID, which is exactly why
			// the stack adopts the existing resource instead of creating a duplicate. The RG
			// (with its own random suffix) is the isolation boundary, so these RG-scoped names
			// are parallel-safe; the suffix here is for portal readability / correlation.
			suffix := rand.String(12)
			nsgName := "adoption-nsg-" + suffix
			stackName := "adoption-stack-" + suffix
			GinkgoLogr.Info("deployment stack adoption test",
				"resourceGroup", resourceGroupName, "nsg", nsgName, "stack", stackName)

			networkFactory, err := tc.GetARMNetworkClientFactory(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to get network client factory")
			nsgClient := networkFactory.NewSecurityGroupsClient()

			// Phase 1: create the NSG directly (old-controller analog). No security rules, so
			// the resource has no child resources and flushConnection is returned on GET.
			By("creating the NSG directly")
			createCtx, cancelCreate := context.WithTimeout(ctx, 10*time.Minute)
			defer cancelCreate()
			createPoller, err := nsgClient.BeginCreateOrUpdate(createCtx, resourceGroupName, nsgName, armnetwork.SecurityGroup{
				Location: to.Ptr(location),
				Tags: map[string]*string{
					"adoption-test": to.Ptr("phase-a"),
				},
				Properties: &armnetwork.SecurityGroupPropertiesFormat{
					FlushConnection: to.Ptr(false),
				},
			}, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin NSG creation")
			created, err := createPoller.PollUntilDone(createCtx, &runtime.PollUntilDoneOptions{Frequency: 10 * time.Second})
			Expect(err).NotTo(HaveOccurred(), "failed to create NSG")

			before := snapshotNSG(created.SecurityGroup)
			Expect(before.id).NotTo(BeEmpty(), "created NSG has no resource ID")
			Expect(before.resourceGUID).NotTo(BeEmpty(), "created NSG has no resourceGuid (no-recreate witness)")

			// Phase 2: apply a deployment stack whose template declares the SAME NSG with the
			// SAME attributes. ActionOnUnmanage and DenySettings mirror the production
			// azuredeploymentstackdesires controller / mock-FPA producer.
			By("adopting the NSG into a deployment stack")
			template := map[string]any{
				"$schema":        "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
				"contentVersion": "1.0.0.0",
				"resources": []any{
					map[string]any{
						"type":       "Microsoft.Network/networkSecurityGroups",
						"apiVersion": nsgAPIVersion,
						"name":       nsgName,
						"location":   location,
						"tags": map[string]any{
							"adoption-test": "phase-a",
						},
						"properties": map[string]any{
							"flushConnection": false,
						},
					},
				},
			}

			stacksFactory, err := tc.GetARMDeploymentStacksClientFactory(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to get deployment stacks client factory")
			stacksClient := stacksFactory.NewClient()

			stack := armdeploymentstacks.DeploymentStack{
				Properties: &armdeploymentstacks.DeploymentStackProperties{
					Template: template,
					ActionOnUnmanage: &armdeploymentstacks.ActionOnUnmanage{
						Resources:        to.Ptr(armdeploymentstacks.UnmanageActionResourceModeDelete),
						ResourceGroups:   to.Ptr(armdeploymentstacks.UnmanageActionResourceGroupModeDetach),
						ManagementGroups: to.Ptr(armdeploymentstacks.UnmanageActionManagementGroupModeDetach),
					},
					DenySettings: &armdeploymentstacks.DenySettings{
						Mode: to.Ptr(armdeploymentstacks.DenySettingsModeNone),
					},
				},
			}

			applyCtx, cancelApply := context.WithTimeout(ctx, 15*time.Minute)
			defer cancelApply()
			stackPoller, err := stacksClient.BeginCreateOrUpdateAtResourceGroup(applyCtx, resourceGroupName, stackName, stack, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin deployment stack apply")
			applied, err := stackPoller.PollUntilDone(applyCtx, &runtime.PollUntilDoneOptions{Frequency: 10 * time.Second})
			Expect(err).NotTo(HaveOccurred(), "deployment stack apply failed (adoption of the pre-existing NSG was rejected)")
			Expect(applied.Properties).NotTo(BeNil(), "applied deployment stack has no properties")
			Expect(applied.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)),
				"deployment stack did not reach Succeeded provisioning state")

			// Phase 3a: the stack must now manage the pre-existing NSG.
			By("verifying the stack manages the NSG")
			got, err := stacksClient.GetAtResourceGroup(ctx, resourceGroupName, stackName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get deployment stack")
			Expect(got.Properties).NotTo(BeNil(), "deployment stack has no properties")
			Expect(got.Properties.ProvisioningState).To(HaveValue(Equal(armdeploymentstacks.DeploymentStackProvisioningStateSucceeded)),
				"deployment stack is not in the Succeeded provisioning state when read back")

			var managed *armdeploymentstacks.ManagedResourceReference
			for _, r := range got.Properties.Resources {
				if r != nil && r.ID != nil && strings.EqualFold(*r.ID, before.id) {
					managed = r
					break
				}
			}
			Expect(managed).NotTo(BeNil(), "NSG is not listed among the stack's managed resources")
			Expect(managed.Status).To(HaveValue(Equal(armdeploymentstacks.ResourceStatusModeManaged)),
				"NSG is present in the stack but not in the managed state")

			// Phase 3b: the NSG must be unchanged and NOT recreated.
			By("verifying the NSG was not altered or recreated")
			readResp, err := nsgClient.Get(ctx, resourceGroupName, nsgName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to re-read NSG after adoption")
			after := snapshotNSG(readResp.SecurityGroup)

			Expect(after.resourceGUID).To(Equal(before.resourceGUID),
				"NSG resourceGuid changed, meaning the stack deleted and recreated the resource instead of adopting it")
			Expect(after.id).To(Equal(before.id), "NSG resource ID changed after adoption")
			Expect(after.comparable()).To(BeComparableTo(before.comparable()),
				"NSG attributes (flushConnection/tags/location) changed after adoption")
			Expect(after.provisioningState).To(Equal(string(armnetwork.ProvisioningStateSucceeded)),
				"NSG is not in the Succeeded provisioning state after adoption")
		})
})

// nsgSnapshot captures the NSG fields the adoption test asserts on.
type nsgSnapshot struct {
	id                string
	resourceGUID      string
	provisioningState string
	flushConnection   *bool
	tags              map[string]*string
	location          *string
}

// nsgComparable is the subset of nsgSnapshot compared for "no mutation": the attributes a
// matching template is expected to leave untouched. id/resourceGUID/provisioningState are
// asserted separately (recreate witness and readiness).
type nsgComparable struct {
	FlushConnection *bool
	Tags            map[string]*string
	Location        *string
}

func (s nsgSnapshot) comparable() nsgComparable {
	return nsgComparable{
		FlushConnection: s.flushConnection,
		Tags:            s.tags,
		Location:        s.location,
	}
}

func snapshotNSG(nsg armnetwork.SecurityGroup) nsgSnapshot {
	snap := nsgSnapshot{
		location: nsg.Location,
		tags:     nsg.Tags,
	}
	if nsg.ID != nil {
		snap.id = *nsg.ID
	}
	if nsg.Properties != nil {
		snap.flushConnection = nsg.Properties.FlushConnection
		if nsg.Properties.ResourceGUID != nil {
			snap.resourceGUID = *nsg.Properties.ResourceGUID
		}
		if nsg.Properties.ProvisioningState != nil {
			snap.provisioningState = string(*nsg.Properties.ProvisioningState)
		}
	}
	return snap
}
