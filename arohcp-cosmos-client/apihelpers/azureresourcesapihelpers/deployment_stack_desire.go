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

package azureresourcesapihelpers

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"k8s.io/utils/ptr"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
)

// DeploymentStackDesireSpecHash hashes the whole spec after canonicalizing JSON object
// keys and whitespace. Array order and JSON number representations are retained.
func DeploymentStackDesireSpecHash(spec azureresourcesapi.DeploymentStackDesireSpec) (string, error) {
	data, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("marshal deployment stack desire spec: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	// Decodes numbers as json.Number instead of float64, preserving exact digits
	// through the decode/re-marshal round trip. Using float64 would lose precision on
	// large integers and could reformat numbers, making the hash unstable.
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return "", fmt.Errorf("decode deployment stack desire spec: %w", err)
	}
	// In Go's json/v1 keys are stored in deterministic order. In json/v2 keys are marshaled in a non deterministic order by default.
	// If this code is migrated to use to json/v2, we must specify the https://pkg.go.dev/encoding/json/v2#Deterministic option to make it deterministic.
	canonical, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("canonicalize deployment stack desire spec: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(canonical)), nil
}

// EffectiveReconcileBehavior returns the reconcile behavior the AzureDeploymentStackDesires
// controller applies to spec: the stricter of the producer's spec.ReconcileBehavior and the
// Admin API's spec.AdminOverrides.ReconcileBehavior. An admin override can restrict the
// producer's behavior further but never loosen it.
//
// Unknown values, including an empty producer value, are treated as Suspended. They fail the
// controller's local validation, so the desire is not processed at all, which is what
// Suspended means.
func EffectiveReconcileBehavior(spec azureresourcesapi.DeploymentStackDesireSpec) azureresourcesapi.DeploymentStackDesireReconcileBehavior {
	effective := knownReconcileBehaviorOrSuspended(spec.ReconcileBehavior)
	if spec.AdminOverrides.ReconcileBehavior != nil {
		adminBehavior := knownReconcileBehaviorOrSuspended(*spec.AdminOverrides.ReconcileBehavior)
		if reconcileBehaviorStrictness(adminBehavior) > reconcileBehaviorStrictness(effective) {
			effective = adminBehavior
		}
	}
	return effective
}

// EffectiveBypassStackOutOfSyncError returns the BypassStackOutOfSyncError value the
// AzureDeploymentStackDesires controller submits to Azure for spec, on both Apply and Delete:
// the Admin API's spec.AdminOverrides.ByPassOutOfSyncError when set, and otherwise the
// producer's spec.Stack.Properties.BypassStackOutOfSyncError. Unlike the reconcile behavior,
// the admin value replaces the producer's in both directions. Nil means neither sets it, so
// Azure applies its default (false). The returned pointer is never shared with spec.
func EffectiveBypassStackOutOfSyncError(spec azureresourcesapi.DeploymentStackDesireSpec) *bool {
	if spec.AdminOverrides.ByPassOutOfSyncError != nil {
		return ptr.To(*spec.AdminOverrides.ByPassOutOfSyncError)
	}
	if spec.Stack != nil && spec.Stack.Properties != nil && spec.Stack.Properties.BypassStackOutOfSyncError != nil {
		return ptr.To(*spec.Stack.Properties.BypassStackOutOfSyncError)
	}
	return nil
}

// knownReconcileBehaviorOrSuspended returns behavior if it is a known reconcile behavior, and
// Suspended otherwise.
func knownReconcileBehaviorOrSuspended(behavior azureresourcesapi.DeploymentStackDesireReconcileBehavior) azureresourcesapi.DeploymentStackDesireReconcileBehavior {
	switch behavior {
	case azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted,
		azureresourcesapi.DeploymentStackDesireReconcileBehaviorApplyBlocked,
		azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly,
		azureresourcesapi.DeploymentStackDesireReconcileBehaviorSuspended:
		return behavior
	default:
		return azureresourcesapi.DeploymentStackDesireReconcileBehaviorSuspended
	}
}

// reconcileBehaviorStrictness orders known reconcile behaviors from the least to the most
// restrictive: Unrestricted < ApplyBlocked < ObserveOnly < Suspended.
func reconcileBehaviorStrictness(behavior azureresourcesapi.DeploymentStackDesireReconcileBehavior) int {
	switch behavior {
	case azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted:
		return 0
	case azureresourcesapi.DeploymentStackDesireReconcileBehaviorApplyBlocked:
		return 1
	case azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly:
		return 2
	default:
		return 3
	}
}
