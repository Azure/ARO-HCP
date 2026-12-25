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

package coreapitesting

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"math/rand"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"

	"k8s.io/apimachinery/pkg/runtime"

	"sigs.k8s.io/randfill"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/metadataapihelpers"
)

// FuzzArmResourceID constructs a lexically valid *azcorearm.ResourceID for the
// given ARM resource type (e.g. "Microsoft.Network/virtualNetworks/subnets").
// genName is called once per path segment that needs a random name (resource
// group plus one per resource-type level). All path components are lowercased
// so the result survives case-normalizing round-trips.
func FuzzArmResourceID(resourceType string, genName func() string) *azcorearm.ResourceID {
	idx := strings.IndexByte(resourceType, '/')
	if idx < 0 {
		panic("FuzzArmResourceID: resource type must contain a provider separator '/'")
	}
	provider := resourceType[:idx]
	typeSegments := strings.Split(resourceType[idx+1:], "/")

	sub := uuid.New().String()
	rg := sanitizeFuzzName(genName())

	var b strings.Builder
	b.WriteString("/subscriptions/")
	b.WriteString(sub)
	b.WriteString("/resourcegroups/")
	b.WriteString(rg)
	b.WriteString("/providers/")
	b.WriteString(strings.ToLower(provider))
	for _, seg := range typeSegments {
		b.WriteByte('/')
		b.WriteString(strings.ToLower(seg))
		b.WriteByte('/')
		b.WriteString(sanitizeFuzzName(genName()))
	}

	return metadataapi.Must(azcorearm.ParseResourceID(b.String()))
}

// FuzzInternalID constructs a lexically valid InternalID for a Cluster Service
// cluster resource with a random name component.
func FuzzInternalID(genName func() string) metadataapi.InternalID {
	return metadataapi.Must(metadataapi.NewInternalID("/api/clusters_mgmt/v1/clusters/" + sanitizeFuzzName(genName())))
}

func sanitizeFuzzName(s string) string {
	h := hex.EncodeToString([]byte(s))
	if h == "" {
		return "fuzz"
	}
	return h
}

// GenName returns a name-generator closure backed by the given randfill.Continue.
func GenName(c randfill.Continue) func() string {
	return func() string { return c.String(10) }
}

// FuzzerFor creates a randfill.Filler with NilChance=.5, NumElements=0,1
// suitable for round-trip conversion tests.
func FuzzerFor(funcs []interface{}, src rand.Source) *randfill.Filler {
	f := randfill.New().NilChance(.5).NumElements(0, 1)
	if src != nil {
		f.RandSource(src)
	}
	f.Funcs(funcs...)
	return f
}

// DeepCopyFuzzerFor creates a randfill.Filler with NilChance=.5, NumElements=1,3
// pre-loaded with CommonDeepCopyFuzzFuncs.
func DeepCopyFuzzerFor(src rand.Source) *randfill.Filler {
	f := randfill.New().NilChance(.5).NumElements(1, 3)
	if src != nil {
		f.RandSource(src)
	}
	f.Funcs(CommonDeepCopyFuzzFuncs()...)
	return f
}

// DoDeepCopyTest verifies that DeepCopyObject produces an independent copy.
// It encodes the original to JSON, then re-fuzzes the copy. If the copy and
// original share any references, re-fuzzing the copy would mutate the original,
// and the JSON encoding would differ.
func DoDeepCopyTest(t *testing.T, original runtime.Object, fuzzer *randfill.Filler) {
	t.Helper()

	prefuzz, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("failed to marshal original: %v", err)
	}

	copied := original.DeepCopyObject()

	copiedJSON, err := json.Marshal(copied)
	if err != nil {
		t.Fatalf("failed to marshal copy: %v", err)
	}
	if !bytes.Equal(prefuzz, copiedJSON) {
		t.Errorf("DeepCopy did not preserve data:\n%s", cmp.Diff(string(prefuzz), string(copiedJSON)))
	}

	fuzzer.Fill(copied)

	postfuzz, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("failed to marshal original after fuzzing copy: %v", err)
	}
	if !bytes.Equal(prefuzz, postfuzz) {
		t.Errorf("fuzzing copy modified original:\nbefore: %s\nafter:  %s", string(prefuzz), string(postfuzz))
	}
}

// RoundTripFuzzFuncs returns the complete set of fuzz funcs for the round-trip
// conversion test of the given API version. It builds on CommonDeepCopyFuzzFuncs
// (which generates valid data for every field) and appends overrides that zero
// the fields which cannot survive a round-trip through the external type.
//
// The overrides come in two flavors. The first group is version-independent: it
// zeroes internal-only fields that no external API version exposes. The second
// group is version-gated: older API versions do not know about fields that were
// introduced in later versions, so those fields must be zeroed before the
// comparison. Rather than each version's test carrying its own hand-maintained
// list of overrides, all of the version-gated fields live here, each guarded by
// a comparison against the API version that introduced it. Adding a field to
// the latest API version therefore only requires one new guard in this function.
//
// NOTE: randfill dispatches on type and uses the last-registered func for a
// type, so there must be at most one func per type below. When a type gains a
// field in a new version, extend that type's existing func with another guard
// instead of registering a second func for the same type.
func RoundTripFuzzFuncs(apiVersion metadataapi.APIVersion) []interface{} {
	return append(CommonDeepCopyFuzzFuncs(),
		// Version-independent overrides.

		// Override: round-trip always generates a value (no 5% nil chance).
		func(j *azcorearm.ResourceID, c randfill.Continue) {
			*j = *FuzzArmResourceID("Microsoft.RedHatOpenShift/hcpOpenShiftClusters", GenName(c))
		},
		func(j *coreapi.CosmosMetadata, c randfill.Continue) {
			c.FillNoCustom(j)
			// ResourceID is synchronized with coreapi.Resource.ID after Fill.
			j.ResourceID = nil
			j.ExistingCosmosUID = ""
			j.CosmosETag = ""
			j.InstanceVersion = 0
			j.PartitionKey = ""
			j.ParentResourceID = nil
		},
		func(j *coreapi.ImageDigestMirror, c randfill.Continue) {
			c.FillNoCustom(j)
			j.MirrorSourcePolicy = metadataapi.MirrorSourcePolicyAllowContactingSource
		},
		func(j *coreapi.ClusterStatus, c randfill.Continue) {
			*j = coreapi.ClusterStatus{}
		},
		func(j *coreapi.NodePoolStatus, c randfill.Continue) {
			*j = coreapi.NodePoolStatus{}
		},
		func(j *coreapi.ExternalAuthStatus, c randfill.Continue) {
			*j = coreapi.ExternalAuthStatus{}
		},
		// Override: zero internal-only fields instead of populating them.
		func(j *coreapi.ClusterServiceProviderProperties, c randfill.Continue) {
			c.FillNoCustom(j)
			j.ActiveOperationID = ""
			j.RevokeCredentialsOperationID = ""
			j.PendingClusterServiceID = nil
			j.ClusterServiceID = nil
			j.ExperimentalFeatures = coreapi.ExperimentalFeatures{}
			j.ManagedIdentitiesDataPlaneIdentityURL = ""
			j.ClusterUID = ""
			j.BillingDocumentCosmosID = ""
			j.DeleteOperationCompletionTimeout = nil
			j.DeleteOperationCompletionDeadline = nil
		},
		func(j *coreapi.NodePoolServiceProviderProperties, c randfill.Continue) {
			c.FillNoCustom(j)
			j.ActiveOperationID = ""
			j.ClusterServiceID = nil
			j.DeleteOperationCompletionTimeout = nil
			j.DeleteOperationCompletionDeadline = nil
			j.MarketplaceImage = nil
		},
		func(j *coreapi.ExternalAuthServiceProviderProperties, c randfill.Continue) {
			c.FillNoCustom(j)
			j.ActiveOperationID = ""
			j.ClusterServiceID = nil
			// Internal-only deletion/operation fields are not present on the ARM
			// ExternalAuth wire type, so they cannot survive ConvertToInternal(nil).
			j.DeletionTimestamp = nil
			j.ClusterServiceDeletionTimestamp = nil
			j.ClusterServiceExternalAuthDeleteAccepted = nil
			j.CreateOperationCompletionDeadline = nil
			j.UpdateOperationCompletionDeadline = nil
			j.DeleteOperationCompletionDeadline = nil
		},

		// Version-gated overrides.

		func(j *coreapi.ClusterCustomerProperties, c randfill.Continue) {
			c.FillNoCustom(j)
			if apiVersion.LT(metadataapi.APIVersionV20251223Preview) {
				// ImageDigestMirrors was added in v20251223preview.
				j.ImageDigestMirrors = nil
			}
			if apiVersion.LT(metadataapi.APIVersionV20260630Preview) {
				// Ingress and CryptoRestrictions were added in v20260630preview.
				j.Ingress = coreapi.CustomerIngressProfile{}
				j.CryptoRestrictions = metadataapi.CryptoRestrictionsNone
			}
		},
		func(j *coreapi.CustomerPlatformProfile, c randfill.Continue) {
			fillCustomerPlatformProfile(j, c)
			if apiVersion.LT(metadataapi.APIVersionV20251223Preview) {
				// VnetIntegrationSubnetID was added in v20251223preview.
				j.VnetIntegrationSubnetID = nil
			}
			if apiVersion.LT(metadataapi.APIVersionV20261001) {
				// ContainerRegistry was added in v20261001.
				j.ContainerRegistry = coreapi.ContainerRegistryProfile{}
			}
		},
		func(j *coreapi.OSDiskProfile, c randfill.Continue) {
			fillOSDiskProfile(j, c)
			if apiVersion.LT(metadataapi.APIVersionV20251223Preview) {
				// DiskType was added in v20251223preview.
				j.DiskType = ""
			}
		},
		func(j *coreapi.KmsEncryptionProfile, c randfill.Continue) {
			c.FillNoCustom(j)
			if apiVersion.LT(metadataapi.APIVersionV20251223Preview) {
				// Visibility was added in v20251223preview.
				j.Visibility = ""
			}
			if apiVersion.LT(metadataapi.APIVersionV20261001) {
				// KeyVaultType was added in v20261001.
				j.KeyVaultType = ""
			}
		},
		func(j *coreapi.CustomerManagedEncryptionProfile, c randfill.Continue) {
			c.FillNoCustom(j)
			if apiVersion.LT(metadataapi.APIVersionV20251223Preview) {
				// Without Visibility there is nothing left to distinguish an
				// otherwise empty KMS profile from no KMS profile at all, so
				// the external type round-trips it back as nil.
				if j.Kms != nil && *j.Kms == (coreapi.KmsEncryptionProfile{}) {
					j.Kms = nil
				}
				return
			}
			if j.Kms != nil && j.Kms.ActiveKey.Name == "" && j.Kms.ActiveKey.Version == "" {
				j.Kms = nil
			}
			if j.Kms != nil && j.Kms.Visibility == "" {
				j.Kms.Visibility = metadataapi.KeyVaultVisibilityPublic
			}
		},
	)
}

// CommonDeepCopyFuzzFuncs returns fuzz funcs for deep-copy tests.
func CommonDeepCopyFuzzFuncs() []interface{} {
	return []interface{}{
		func(j *azcorearm.ResourceID, c randfill.Continue) {
			if c.Intn(100) < 5 {
				return
			}
			*j = *FuzzArmResourceID("Microsoft.RedHatOpenShift/hcpOpenShiftClusters", GenName(c))
		},
		func(j *metadataapi.InternalID, c randfill.Continue) {
			*j = FuzzInternalID(GenName(c))
		},
		func(j *coreapi.Resource, c randfill.Continue) {
			c.FillNoCustom(j)
			j.ID = FuzzArmResourceID("Microsoft.RedHatOpenShift/hcpOpenShiftClusters", GenName(c))
			j.Name = j.ID.Name
			j.Type = j.ID.ResourceType.String()
		},
		fillCustomerPlatformProfile,
		func(j *coreapi.UserAssignedIdentitiesProfile, c randfill.Continue) {
			c.FillNoCustom(j)
			for k := range j.ControlPlaneOperators {
				j.ControlPlaneOperators[k] = FuzzArmResourceID("Microsoft.ManagedIdentity/userAssignedIdentities", GenName(c))
			}
			for k := range j.DataPlaneOperators {
				j.DataPlaneOperators[k] = FuzzArmResourceID("Microsoft.ManagedIdentity/userAssignedIdentities", GenName(c))
			}
			if j.ServiceManagedIdentity != nil {
				j.ServiceManagedIdentity = FuzzArmResourceID("Microsoft.ManagedIdentity/userAssignedIdentities", GenName(c))
			}
		},
		func(j *coreapi.NodePoolPlatformProfile, c randfill.Continue) {
			c.FillNoCustom(j)
			if j.SubnetID != nil {
				j.SubnetID = FuzzArmResourceID("Microsoft.Network/virtualNetworks/subnets", GenName(c))
			}
		},
		fillOSDiskProfile,
		func(j *coreapi.ClusterServiceProviderProperties, c randfill.Continue) {
			c.FillNoCustom(j)
			if j == nil {
				return
			}
			j.ClusterServiceID = metadataapihelpers.Ptr(FuzzInternalID(GenName(c)))
			j.PendingClusterServiceID = metadataapihelpers.Ptr(FuzzInternalID(GenName(c)))
		},
		func(j *coreapi.NodePoolServiceProviderProperties, c randfill.Continue) {
			c.FillNoCustom(j)
			if j == nil {
				return
			}
			j.ClusterServiceID = metadataapihelpers.Ptr(FuzzInternalID(GenName(c)))
		},
		func(j *coreapi.ExternalAuthServiceProviderProperties, c randfill.Continue) {
			c.FillNoCustom(j)
			if j == nil {
				return
			}
			j.ClusterServiceID = metadataapihelpers.Ptr(FuzzInternalID(GenName(c)))
		},
		func(j *coreapi.Operation, c randfill.Continue) {
			c.FillNoCustom(j)
			if j == nil {
				return
			}
			j.InternalID = FuzzInternalID(GenName(c))
			if j.ExternalID != nil {
				j.ExternalID = FuzzArmResourceID("Microsoft.RedHatOpenShift/hcpOpenShiftClusters", GenName(c))
			}
			if j.OperationID != nil {
				j.OperationID = FuzzArmResourceID("Microsoft.RedHatOpenShift/hcpOpenShiftClusters", GenName(c))
			}
		},
		func(j *coreapi.ManagedServiceIdentity, c randfill.Continue) {
			c.FillNoCustom(j)
		},
	}
}

// fillCustomerPlatformProfile is the base fill behavior for
// coreapi.CustomerPlatformProfile, shared by the deep-copy fuzz funcs and the
// version-gated round-trip fuzz funcs.
func fillCustomerPlatformProfile(j *coreapi.CustomerPlatformProfile, c randfill.Continue) {
	c.FillNoCustom(j)
	if j.SubnetID != nil {
		j.SubnetID = FuzzArmResourceID("Microsoft.Network/virtualNetworks/subnets", GenName(c))
	}
	if j.VnetIntegrationSubnetID != nil {
		j.VnetIntegrationSubnetID = FuzzArmResourceID("Microsoft.Network/virtualNetworks/subnets", GenName(c))
	}
	if j.NetworkSecurityGroupID != nil {
		j.NetworkSecurityGroupID = FuzzArmResourceID("Microsoft.Network/networkSecurityGroups", GenName(c))
	}
}

// fillOSDiskProfile is the base fill behavior for coreapi.OSDiskProfile, shared
// by the deep-copy fuzz funcs and the version-gated round-trip fuzz funcs.
func fillOSDiskProfile(j *coreapi.OSDiskProfile, c randfill.Continue) {
	c.FillNoCustom(j)
	if j.EncryptionSetID != nil {
		j.EncryptionSetID = FuzzArmResourceID("Microsoft.Compute/diskEncryptionSets", GenName(c))
	}
}
