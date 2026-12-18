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

import "time"

// When updating timeouts, see test/e2e/README.md#updating-e2e-timeouts.

// Provisioning timeouts
const (
	// ClusterCreationTimeout is temporarily raised from 20m as a stop-gap while
	// Cluster Service provisioning latency is being investigated (CS steps run
	// strictly serially today and recent telemetry shows several steps, e.g.
	// DNS and RBAC role assignment on the MRG, taking noticeably longer than
	// their historical p50/p90). Revisit and re-tune once the CS-side latency
	// work lands; see test/e2e/README.md#updating-e2e-timeouts.
	ClusterCreationTimeout      = 30 * time.Minute
	NodePoolCreationTimeout     = 20 * time.Minute
	ExternalAuthCreationTimeout = 15 * time.Minute
	GetAdminRESTConfigTimeout   = 10 * time.Minute
)

// Deletion timeouts
const (
	HCPClusterDeletionTimeout   = 25 * time.Minute
	NodePoolDeletionTimeout     = 25 * time.Minute
	ExternalAuthDeletionTimeout = 15 * time.Minute
)

// Resource Update timeouts
const (
	HCPClusterVersionUpgradeTimeout = 45 * time.Minute
	NodePoolVersionUpgradeTimeout   = 45 * time.Minute
	NodePoolScalingTimeout          = 20 * time.Minute
	UpdateHCPClusterTimeout         = 10 * time.Minute
)

// OIDCTokenAcquisitionTimeout allows a newly created Entra credential to propagate.
const OIDCTokenAcquisitionTimeout = 2 * time.Minute

// Identity assignment
const (
	IdentityContainerAssignmentRetryInterval = 60 * time.Second
)

// Operator verifier timeouts
const (
	IngressDNSVerifyTimeout         = 10 * time.Minute
	CloudNetworkConfigVerifyTimeout = 10 * time.Minute
	CSIVolumeVerifyTimeout          = 10 * time.Minute
	CCMLoadBalancerVerifyTimeout    = 10 * time.Minute
)

// AutoNode (Karpenter) timeouts, shared by the AutoNode specs through their
// provisioning helpers.
const (
	KarpenterCRDsInstalledTimeout  = 5 * time.Minute
	KarpenterNodeClassReadyTimeout = 5 * time.Minute
	// KarpenterNodeProvisioningTimeout covers VM creation, initialization,
	// and registration of a Karpenter-provisioned Azure node.
	KarpenterNodeProvisioningTimeout = 25 * time.Minute
	// KarpenterWorkloadRunningTimeout is the per-replica budget for the
	// workload pods to run on the provisioned nodes.
	KarpenterWorkloadRunningTimeout = 5 * time.Minute
	KarpenterDeprovisioningTimeout  = 10 * time.Minute
)

// API version deployment deadlines (timebombs)
var V20270201DeploymentDeadline = Must(time.Parse(time.RFC3339, "2027-03-01T00:00:00Z"))

// Backup timeouts
const (
	BackupWaitTimeout  = 11 * time.Minute
	BackupWaitInterval = 30 * time.Second
)

// HyperShift v2 execution timeouts
const (
	hyperShiftV2RunTimeout    = 20 * time.Minute
	hyperShiftV2ClientTimeout = 30 * time.Second
	hyperShiftV2ChildTimeout  = 15 * time.Minute
	hyperShiftV2WaitDelay     = 5 * time.Second
)
