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

package conversion

import "github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"

func CopyReadOnlyTrackedResourceValues(dest, src *coreapi.TrackedResource) {
	dest.ID = src.ID
	dest.Name = src.Name
	dest.Type = src.Type
	dest.Location = src.Location
	dest.SystemData = src.SystemData.DeepCopy()
}

func CopyReadOnlyClusterValues(dest, src *coreapi.Cluster) {
	CopyReadOnlyTrackedResourceValues(&dest.TrackedResource, &src.TrackedResource)

	// CosmosMetadata is read-only on the API surface; carry over so the
	// case-preserving ResourceID and CosmosETag survive the replace round-trip.
	dest.CosmosMetadata = *src.CosmosMetadata.DeepCopy()

	switch {
	case hasClusterIdentityToSet(src.Identity) && dest.Identity == nil:
		dest.Identity = &coreapi.ManagedServiceIdentity{}
	case src.Identity == nil && dest.Identity != nil:
		dest.Identity = nil
	}
	if hasClusterIdentityToSet(src.Identity) {
		copyReadOnlyManagedServiceIdentityValues(dest.Identity, src.Identity)
	}

	// The AutoNode request intent must survive this copy when the request
	// carries one. The version converter records a typed
	// properties.autoNode.mode=Enabled request on
	// ExperimentalFeatures.AutoNode. A zero intent carries no signal: an
	// omitted field, an older API version, or an explicit Disabled the
	// converter already validated. In those cases the stored mode is
	// inherited.
	autoNodeIntent := dest.ServiceProviderProperties.ExperimentalFeatures.AutoNode
	dest.ServiceProviderProperties = *src.ServiceProviderProperties.DeepCopy()
	if autoNodeIntent != coreapi.DefaultAutoNodeMode {
		dest.ServiceProviderProperties.ExperimentalFeatures.AutoNode = autoNodeIntent
	}
	dest.Status = *src.Status.DeepCopy()
}

func copyReadOnlyManagedServiceIdentityValues(dest, src *coreapi.ManagedServiceIdentity) {
	dest.PrincipalID = src.PrincipalID
	dest.TenantID = src.TenantID

	// even though only the value is marked, the original code would force new map entries, but only if the value was non-nil.
	// it doesn't appear to match the comments, but I matched the behavior.
	for key, srcVal := range src.UserAssignedIdentities {
		if srcVal == nil {
			continue
		}
		if (srcVal.ClientID == nil || len(*srcVal.ClientID) == 0) &&
			(srcVal.PrincipalID == nil || len(*srcVal.PrincipalID) == 0) {
			continue
		}
		if dest.UserAssignedIdentities == nil {
			dest.UserAssignedIdentities = make(map[string]*coreapi.UserAssignedIdentity)
		}
		dest.UserAssignedIdentities[key] = srcVal.DeepCopy()
	}
}

func hasClusterIdentityToSet(src *coreapi.ManagedServiceIdentity) bool {
	if src == nil {
		return false
	}
	if len(src.PrincipalID) > 0 {
		return true
	}
	if len(src.TenantID) > 0 {
		return true
	}
	for _, v := range src.UserAssignedIdentities {
		if v != nil && (v.ClientID != nil || v.PrincipalID != nil) {
			return true
		}
	}

	return false
}
