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

package framework

// Step IDs are machine-readable identifiers for timing steps. Today's span names
// embed resource and cluster names, which makes them impossible to aggregate
// across runs; a step ID names the logical operation instead, so post-hoc
// analysis can answer questions like "how long does node pool deletion take"
// without parsing prose.
const (
	// Deployment steps.
	StepIDDeployARMTemplate       = "deploy-arm-template"
	StepIDDeployHCPCluster        = "deploy-hcp-cluster"
	StepIDDeployNodePool          = "deploy-node-pool"
	StepIDDeployCustomerResources = "deploy-customer-resources"

	// Credential steps.
	StepIDCollectAdminCredentials = "collect-admin-credentials"
	StepIDRevokeAdminCredentials  = "revoke-admin-credentials"

	// Identity steps.
	StepIDAssignIdentities  = "assign-identities"
	StepIDLeaseIdentity     = "lease-identity"
	StepIDReleaseIdentities = "release-identities"
	StepIDDeleteIdentities  = "delete-identities"

	// Deletion and cleanup steps.
	StepIDDeleteCreatedResources     = "delete-created-resources"
	StepIDDeleteHCPClusters          = "delete-hcp-clusters"
	StepIDWaitManagedResourceGroup   = "wait-managed-resource-group-deletion"
	StepIDDeleteResourceGroup        = "delete-resource-group"
	StepIDDeleteManagedResourceGroup = "delete-managed-resource-group"
	StepIDCleanupResourceGroup       = "cleanup-resource-group"
	StepIDCleanupResourceGroupNoRP   = "cleanup-resource-group-no-rp"
	StepIDCleanupAppRegistrations    = "cleanup-app-registrations"
	StepIDPurgeDeletedKeyVaults      = "purge-deleted-key-vaults"
	StepIDPurgeDeletedManagedHSMs    = "purge-deleted-managed-hsms"
	StepIDCollectDebugInfo           = "collect-debug-info"
	StepIDOCAdmInspect               = "oc-adm-inspect"

	// Data plane steps.
	StepIDCreateDiskEncryptionSet = "create-disk-encryption-set"

	// Deletion step reported by the per-version helpers.
	StepIDDeleteHCPCluster = "delete-hcp-cluster"
)
