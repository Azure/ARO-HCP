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
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v6"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/backend/pkg/azure/cachedreader"
	azureclient "github.com/Azure/ARO-HCP/backend/pkg/azure/client"
)

func newMarketplaceImageNodePool(t *testing.T, vmSize string, img *coreapi.MarketplaceImage) *coreapi.NodePool {
	t.Helper()
	np := newTestNodePool(t, "Managed", vmSize)
	np.ServiceProviderProperties.MarketplaceImage = img
	return np
}

func makeSKUWithArch(vmSize, arch string) *armcompute.ResourceSKU {
	return makeTestVMResourceSKU(vmSize, &armcompute.ResourceSKUCapabilities{
		Name:  ptr.To(computeResourceSKUCapabilityNameCPUArchitectureType),
		Value: ptr.To(arch),
	})
}

func makeVMImageResponse(arch armcompute.ArchitectureTypes) armcompute.VirtualMachineImagesClientGetResponse {
	return armcompute.VirtualMachineImagesClientGetResponse{
		VirtualMachineImage: armcompute.VirtualMachineImage{
			Properties: &armcompute.VirtualMachineImageProperties{
				Architecture: to.Ptr(arch),
			},
		},
	}
}

func TestAzureNodePoolMarketplaceImageValidation_Validate(t *testing.T) {
	ctx := context.Background()
	cluster := &coreapi.Cluster{}
	subscription := newTestSubscription()

	validImg := &coreapi.MarketplaceImage{
		Publisher: "azureopenshift",
		Offer:     "aro4",
		SKU:       "aro_5-0_x64_gen2",
		Version:   "10.2.20260423",
	}
	previewImg := &coreapi.MarketplaceImage{
		Publisher: "azureopenshift",
		Offer:     "aro4-preview",
		SKU:       "aro_5-0_x64_gen2",
		Version:   "10.2.20260423",
	}
	armImg := &coreapi.MarketplaceImage{
		Publisher: "azureopenshift",
		Offer:     "aro4",
		SKU:       "aro_5-0_arm_gen2",
		Version:   "10.2.20260423",
	}

	tests := []struct {
		name                string
		subscription        *coreapi.Subscription
		nodePool            *coreapi.NodePool
		setupMockSKUReader  func(r *cachedreader.MockVirtualMachineResourceSKUsCachedReader)
		setupMockFPABuilder func(b *azureclient.MockFirstPartyApplicationClientBuilder)
		wantOutcome         OutcomeType
		wantInternalMessage string
		wantUserMessage     string
	}{
		{
			name:        "no marketplace image is skipped",
			nodePool:    newMarketplaceImageNodePool(t, testVMSize, nil),
			wantOutcome: OutcomeTypeSkipped,
		},
		{
			name:        "preview offer is skipped",
			nodePool:    newMarketplaceImageNodePool(t, testVMSize, previewImg),
			wantOutcome: OutcomeTypeSkipped,
		},
		{
			name:        "preview offer case-insensitive is skipped",
			nodePool:    newMarketplaceImageNodePool(t, testVMSize, &coreapi.MarketplaceImage{Publisher: "azureopenshift", Offer: "ARO4-PREVIEW", SKU: "aro_5-0_x64_gen2", Version: "10.2.20260423"}),
			wantOutcome: OutcomeTypeSkipped,
		},
		{
			name:     "valid x64 image on x64 VM passes",
			nodePool: newMarketplaceImageNodePool(t, testVMSize, validImg),
			setupMockSKUReader: func(r *cachedreader.MockVirtualMachineResourceSKUsCachedReader) {
				r.EXPECT().GetVirtualMachineSKU(gomock.Any(), testTenantID, testSubscriptionID, "eastus", testVMSize).Return(makeSKUWithArch(testVMSize, "x64"), nil)
			},
			setupMockFPABuilder: func(b *azureclient.MockFirstPartyApplicationClientBuilder) {
				imgClient := azureclient.NewMockVirtualMachineImagesClient(gomock.NewController(t))
				// We need a stable mock; create client inside expectation
				b.EXPECT().VirtualMachineImagesClient(testTenantID, testSubscriptionID).Return(imgClient, nil)
				imgClient.EXPECT().Get(gomock.Any(), "eastus", "azureopenshift", "aro4", "aro_5-0_x64_gen2", "10.2.20260423", gomock.Any()).Return(makeVMImageResponse(armcompute.ArchitectureTypesX64), nil)
			},
			wantOutcome: OutcomeTypePassed,
		},
		{
			name:     "valid arm64 image on arm64 VM passes",
			nodePool: newMarketplaceImageNodePool(t, "Standard_D2plds_v6", armImg),
			setupMockSKUReader: func(r *cachedreader.MockVirtualMachineResourceSKUsCachedReader) {
				r.EXPECT().GetVirtualMachineSKU(gomock.Any(), testTenantID, testSubscriptionID, "eastus", "Standard_D2plds_v6").Return(makeSKUWithArch("Standard_D2plds_v6", "Arm64"), nil)
			},
			setupMockFPABuilder: func(b *azureclient.MockFirstPartyApplicationClientBuilder) {
				ctrl := gomock.NewController(t)
				imgClient := azureclient.NewMockVirtualMachineImagesClient(ctrl)
				b.EXPECT().VirtualMachineImagesClient(testTenantID, testSubscriptionID).Return(imgClient, nil)
				imgClient.EXPECT().Get(gomock.Any(), "eastus", "azureopenshift", "aro4", "aro_5-0_arm_gen2", "10.2.20260423", gomock.Any()).Return(makeVMImageResponse(armcompute.ArchitectureTypesArm64), nil)
			},
			wantOutcome: OutcomeTypePassed,
		},
		{
			name:     "arm64 image on x64 VM fails",
			nodePool: newMarketplaceImageNodePool(t, testVMSize, armImg),
			setupMockSKUReader: func(r *cachedreader.MockVirtualMachineResourceSKUsCachedReader) {
				r.EXPECT().GetVirtualMachineSKU(gomock.Any(), testTenantID, testSubscriptionID, "eastus", testVMSize).Return(makeSKUWithArch(testVMSize, "x64"), nil)
			},
			setupMockFPABuilder: func(b *azureclient.MockFirstPartyApplicationClientBuilder) {
				ctrl := gomock.NewController(t)
				imgClient := azureclient.NewMockVirtualMachineImagesClient(ctrl)
				b.EXPECT().VirtualMachineImagesClient(testTenantID, testSubscriptionID).Return(imgClient, nil)
				imgClient.EXPECT().Get(gomock.Any(), "eastus", "azureopenshift", "aro4", "aro_5-0_arm_gen2", "10.2.20260423", gomock.Any()).Return(makeVMImageResponse(armcompute.ArchitectureTypesArm64), nil)
			},
			wantOutcome:         OutcomeTypeFailed,
			wantInternalMessage: "not compatible",
		},
		{
			name:     "x64 image on arm64 VM fails",
			nodePool: newMarketplaceImageNodePool(t, "Standard_D2plds_v6", validImg),
			setupMockSKUReader: func(r *cachedreader.MockVirtualMachineResourceSKUsCachedReader) {
				r.EXPECT().GetVirtualMachineSKU(gomock.Any(), testTenantID, testSubscriptionID, "eastus", "Standard_D2plds_v6").Return(makeSKUWithArch("Standard_D2plds_v6", "Arm64"), nil)
			},
			setupMockFPABuilder: func(b *azureclient.MockFirstPartyApplicationClientBuilder) {
				ctrl := gomock.NewController(t)
				imgClient := azureclient.NewMockVirtualMachineImagesClient(ctrl)
				b.EXPECT().VirtualMachineImagesClient(testTenantID, testSubscriptionID).Return(imgClient, nil)
				imgClient.EXPECT().Get(gomock.Any(), "eastus", "azureopenshift", "aro4", "aro_5-0_x64_gen2", "10.2.20260423", gomock.Any()).Return(makeVMImageResponse(armcompute.ArchitectureTypesX64), nil)
			},
			wantOutcome:         OutcomeTypeFailed,
			wantInternalMessage: "not compatible",
		},
		{
			name:     "image not found fails",
			nodePool: newMarketplaceImageNodePool(t, testVMSize, validImg),
			setupMockSKUReader: func(r *cachedreader.MockVirtualMachineResourceSKUsCachedReader) {
				r.EXPECT().GetVirtualMachineSKU(gomock.Any(), testTenantID, testSubscriptionID, "eastus", testVMSize).Return(makeSKUWithArch(testVMSize, "x64"), nil)
			},
			setupMockFPABuilder: func(b *azureclient.MockFirstPartyApplicationClientBuilder) {
				ctrl := gomock.NewController(t)
				imgClient := azureclient.NewMockVirtualMachineImagesClient(ctrl)
				b.EXPECT().VirtualMachineImagesClient(testTenantID, testSubscriptionID).Return(imgClient, nil)
				imgClient.EXPECT().Get(gomock.Any(), "eastus", "azureopenshift", "aro4", "aro_5-0_x64_gen2", "10.2.20260423", gomock.Any()).Return(armcompute.VirtualMachineImagesClientGetResponse{}, &azcore.ResponseError{StatusCode: http.StatusNotFound})
			},
			wantOutcome:         OutcomeTypeFailed,
			wantInternalMessage: "not found or not accessible",
		},
		{
			name:     "transient error on marketplace image lookup is unknown",
			nodePool: newMarketplaceImageNodePool(t, testVMSize, validImg),
			setupMockSKUReader: func(r *cachedreader.MockVirtualMachineResourceSKUsCachedReader) {
				r.EXPECT().GetVirtualMachineSKU(gomock.Any(), testTenantID, testSubscriptionID, "eastus", testVMSize).Return(makeSKUWithArch(testVMSize, "x64"), nil)
			},
			setupMockFPABuilder: func(b *azureclient.MockFirstPartyApplicationClientBuilder) {
				ctrl := gomock.NewController(t)
				imgClient := azureclient.NewMockVirtualMachineImagesClient(ctrl)
				b.EXPECT().VirtualMachineImagesClient(testTenantID, testSubscriptionID).Return(imgClient, nil)
				imgClient.EXPECT().Get(gomock.Any(), "eastus", "azureopenshift", "aro4", "aro_5-0_x64_gen2", "10.2.20260423", gomock.Any()).Return(armcompute.VirtualMachineImagesClientGetResponse{}, errors.New("throttle"))
			},
			wantOutcome:         OutcomeTypeUnknown,
			wantInternalMessage: "failed to get marketplace image",
		},
		{
			name:     "image with nil architecture is unknown",
			nodePool: newMarketplaceImageNodePool(t, testVMSize, validImg),
			setupMockSKUReader: func(r *cachedreader.MockVirtualMachineResourceSKUsCachedReader) {
				r.EXPECT().GetVirtualMachineSKU(gomock.Any(), testTenantID, testSubscriptionID, "eastus", testVMSize).Return(makeSKUWithArch(testVMSize, "x64"), nil)
			},
			setupMockFPABuilder: func(b *azureclient.MockFirstPartyApplicationClientBuilder) {
				ctrl := gomock.NewController(t)
				imgClient := azureclient.NewMockVirtualMachineImagesClient(ctrl)
				b.EXPECT().VirtualMachineImagesClient(testTenantID, testSubscriptionID).Return(imgClient, nil)
				imgClient.EXPECT().Get(gomock.Any(), "eastus", "azureopenshift", "aro4", "aro_5-0_x64_gen2", "10.2.20260423", gomock.Any()).Return(armcompute.VirtualMachineImagesClientGetResponse{
					VirtualMachineImage: armcompute.VirtualMachineImage{
						Properties: &armcompute.VirtualMachineImageProperties{
							Architecture: nil,
						},
					},
				}, nil)
			},
			wantOutcome:         OutcomeTypeUnknown,
			wantInternalMessage: "is missing architecture property",
		},
		{
			name:     "SKU with missing CPUArchitectureType is unknown",
			nodePool: newMarketplaceImageNodePool(t, testVMSize, validImg),
			setupMockSKUReader: func(r *cachedreader.MockVirtualMachineResourceSKUsCachedReader) {
				r.EXPECT().GetVirtualMachineSKU(gomock.Any(), testTenantID, testSubscriptionID, "eastus", testVMSize).Return(makeTestVMResourceSKU(testVMSize), nil)
			},
			wantOutcome:         OutcomeTypeUnknown,
			wantInternalMessage: "is missing CpuArchitectureType capability",
		},
		{
			name:     "SKU lookup failure is unknown",
			nodePool: newMarketplaceImageNodePool(t, testVMSize, validImg),
			setupMockSKUReader: func(r *cachedreader.MockVirtualMachineResourceSKUsCachedReader) {
				r.EXPECT().GetVirtualMachineSKU(gomock.Any(), testTenantID, testSubscriptionID, "eastus", testVMSize).Return(nil, errors.New("sku not found"))
			},
			wantOutcome:         OutcomeTypeUnknown,
			wantInternalMessage: "failed to get resource SKU",
		},
		{
			name:     "VM images client creation failure is unknown",
			nodePool: newMarketplaceImageNodePool(t, testVMSize, validImg),
			setupMockSKUReader: func(r *cachedreader.MockVirtualMachineResourceSKUsCachedReader) {
				r.EXPECT().GetVirtualMachineSKU(gomock.Any(), testTenantID, testSubscriptionID, "eastus", testVMSize).Return(makeSKUWithArch(testVMSize, "x64"), nil)
			},
			setupMockFPABuilder: func(b *azureclient.MockFirstPartyApplicationClientBuilder) {
				b.EXPECT().VirtualMachineImagesClient(testTenantID, testSubscriptionID).Return(nil, errors.New("failed to get creds"))
			},
			wantOutcome:         OutcomeTypeUnknown,
			wantInternalMessage: "failed to create VM images client",
		},
		{
			name: "missing tenant ID is unknown",
			subscription: &coreapi.Subscription{
				Properties: &coreapi.SubscriptionProperties{},
			},
			nodePool:            newMarketplaceImageNodePool(t, testVMSize, validImg),
			wantOutcome:         OutcomeTypeUnknown,
			wantInternalMessage: "subscription is missing tenant ID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			skuReader := cachedreader.NewMockVirtualMachineResourceSKUsCachedReader(ctrl)
			fpaBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
			if tt.setupMockSKUReader != nil {
				tt.setupMockSKUReader(skuReader)
			}
			if tt.setupMockFPABuilder != nil {
				tt.setupMockFPABuilder(fpaBuilder)
			}

			sub := tt.subscription
			if sub == nil {
				sub = subscription
			}
			validation := NewAzureNodePoolMarketplaceImageValidation(skuReader, fpaBuilder)
			result := validation.Validate(ctx, cluster, sub, tt.nodePool)
			require.NoError(t, result.Validate())
			assert.Equal(t, tt.wantOutcome, result.Outcome.Type)
			if tt.wantInternalMessage != "" {
				assert.Contains(t, result.InternalMessage(), tt.wantInternalMessage)
			}
			if tt.wantUserMessage != "" {
				assert.Contains(t, result.InternalMessage(), tt.wantUserMessage)
			}
		})
	}
}
