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

package validationutils

import (
	"context"
	"fmt"
	"strings"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/backend/pkg/azure/cachedreader"
	azureclient "github.com/Azure/ARO-HCP/backend/pkg/azure/client"
)

// AzureNodePoolMarketplaceImageValidation validates that a user-provided marketplace image
// (indirectly provided via the experimental tag) exists in Azure and its architecture matches the VM size architecture.
// The VM size architecture is derived from the Resource SKU's computeResourceSKUCapabilityNameCPUArchitectureType capability.
type AzureNodePoolMarketplaceImageValidation struct {
	resourceSKUsCachedReader cachedreader.VirtualMachineResourceSKUsCachedReader
	azureFPAClientBuilder    azureclient.FirstPartyApplicationClientBuilder
}

func NewAzureNodePoolMarketplaceImageValidation(
	resourceSKUsCachedReader cachedreader.VirtualMachineResourceSKUsCachedReader,
	azureFPAClientBuilder azureclient.FirstPartyApplicationClientBuilder,
) *AzureNodePoolMarketplaceImageValidation {
	return &AzureNodePoolMarketplaceImageValidation{
		resourceSKUsCachedReader: resourceSKUsCachedReader,
		azureFPAClientBuilder:    azureFPAClientBuilder,
	}
}

var _ NodePoolValidation = (*AzureNodePoolMarketplaceImageValidation)(nil)

func (v *AzureNodePoolMarketplaceImageValidation) Name() string {
	return "AzureNodePoolMarketplaceImageValidation"
}

func (v *AzureNodePoolMarketplaceImageValidation) Validate(ctx context.Context, _ *coreapi.Cluster, nodePoolSubscription *coreapi.Subscription, nodePool *coreapi.NodePool) ValidationResult {
	img := nodePool.ServiceProviderProperties.MarketplaceImage
	if img == nil {
		userAndInternalMsg := "Node pool does not have a user-provided marketplace image. Marketplace image validation does not apply."
		return SkippedValidation(
			"NotApplicable",
			userAndInternalMsg,
			userAndInternalMsg,
		)
	}

	// Preview marketplace offers are not queryable via the VM Images API.
	// https://learn.microsoft.com/en-us/partner-center/marketplace-offers/azure-vm-faq#how-do-i-test-a-hidden-preview-image-
	if strings.HasSuffix(strings.ToLower(img.Offer), "-preview") {
		userAndInternalMsg := fmt.Sprintf("Marketplace image offer is a preview offer. Validation skipped. Marketplace image: '%s:%s:%s:%s' with offer '%s'", img.Publisher, img.Offer, img.SKU, img.Version, img.Offer)
		return SkippedValidation(
			"NotApplicable",
			userAndInternalMsg,
			userAndInternalMsg,
		)
	}

	if nodePoolSubscription.Properties == nil || nodePoolSubscription.Properties.TenantId == nil || len(*nodePoolSubscription.Properties.TenantId) == 0 {
		return UnknownValidation(
			"InternalError",
			"Unable to verify marketplace image.",
			"subscription is missing tenant ID",
			ControllerReportingPolicyTypeError,
		)
	}
	tenantID := *nodePoolSubscription.Properties.TenantId
	subscriptionID := nodePool.ID.SubscriptionID
	location := nodePool.Location

	vmSize := nodePool.Properties.Platform.VMSize
	sku, err := v.resourceSKUsCachedReader.GetVirtualMachineSKU(ctx, tenantID, subscriptionID, location, vmSize)
	if err != nil {
		return UnknownValidation(
			"InternalError",
			"Unable to verify marketplace image.",
			fmt.Sprintf("failed to get resource SKU for VM size %q: %s", vmSize, err),
			ControllerReportingPolicyTypeError,
		)
	}

	// Determine VM size architecture from SKU capability.
	skuArch := resourceSKUCapability(sku, computeResourceSKUCapabilityNameCPUArchitectureType)
	if skuArch == nil || len(strings.TrimSpace(*skuArch)) == 0 {
		return UnknownValidation(
			"InternalError",
			"Unable to verify marketplace image.",
			fmt.Sprintf("resource SKU for VM size %q is missing %s capability", vmSize, computeResourceSKUCapabilityNameCPUArchitectureType),
			ControllerReportingPolicyTypeError,
		)
	}

	vmImagesClient, err := v.azureFPAClientBuilder.VirtualMachineImagesClient(tenantID, subscriptionID)
	if err != nil {
		return UnknownValidation(
			"InternalError",
			"Unable to verify marketplace image.",
			fmt.Sprintf("failed to create VM images client: %s", err),
			ControllerReportingPolicyTypeError,
		)
	}

	resp, err := vmImagesClient.Get(ctx, location, img.Publisher, img.Offer, img.SKU, img.Version, nil)
	if azureclient.IsAzureCoreResponseErrorHTTP404(err) {
		userMsg := fmt.Sprintf("marketplace image '%s:%s:%s:%s' not found or not accessible in location '%s'", img.Publisher, img.Offer, img.SKU, img.Version, location)
		return FailedValidation("MarketplaceImageNotFound", userMsg, userMsg)
	}
	if err != nil {
		return UnknownValidation(
			"InternalError",
			"Unable to verify marketplace image.",
			fmt.Sprintf("failed to get marketplace image '%s:%s:%s:%s' in location '%s': %s", img.Publisher, img.Offer, img.SKU, img.Version, location, err),
			ControllerReportingPolicyTypeError,
		)
	}

	if resp.Properties == nil || resp.Properties.Architecture == nil {
		return UnknownValidation(
			"InternalError",
			"Unable to verify marketplace image.",
			fmt.Sprintf("marketplace image '%s:%s:%s:%s' is missing architecture property in location '%s'", img.Publisher, img.Offer, img.SKU, img.Version, location),
			ControllerReportingPolicyTypeError,
		)
	}

	imageArch := *resp.Properties.Architecture
	if !strings.EqualFold(*skuArch, string(imageArch)) {
		msg := fmt.Sprintf("image architecture '%s' is not compatible with VM size '%s' (VM architecture '%s')", imageArch, vmSize, *skuArch)
		return FailedValidation("MarketplaceImageArchitectureMismatch", msg, msg)
	}

	internalMsg := fmt.Sprintf("Marketplace image '%s:%s:%s:%s' is valid and accessible in location '%s'.", img.Publisher, img.Offer, img.SKU, img.Version, location)
	return PassedValidation(coreapi.ControllerConditionReasonAsExpected, internalMsg, internalMsg)
}
