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

package coreapi

import (
	"github.com/blang/semver/v4"
)

// ExperimentalFeatures captures experimental feature state evaluated from
// AFEC and per-resource tags. This is stored in Cosmos as part of the
// cluster's desired state and read during internal spec to CS transformation.
type ExperimentalFeatures struct {
	// ControlPlaneAvailability controls the AvailabilityPolicy for control
	// plane components. When set to SingleReplica, CS configures the cluster
	// with AvailabilityPolicy set to SingleReplica.
	ControlPlaneAvailability ControlPlaneAvailability `json:"singleReplica,omitempty"`

	// ControlPlanePodSizing controls resource request sizing for hosted
	// control plane components. When set to Minimal, CS sets the
	// ClusterSizeOverride annotation for reduced resource requests.
	ControlPlanePodSizing ControlPlanePodSizing `json:"sizeOverride,omitempty"`

	// ControlPlaneOperatorImage overrides the control plane operator
	// image for a HostedCluster. When non-empty, the OCM converter sets
	// the control_plane_operator_image CS cluster property, which CS
	// translates into the HostedCluster annotation.
	ControlPlaneOperatorImage string `json:"controlPlaneOperatorImage,omitempty"`

	// ControlPlaneExactVersion pins the control plane to an exact OpenShift
	// release (e.g. 4.17.3) instead of letting the fleet version rollout resolve a
	// version from Cincinnati. When non-nil on an unpinned cluster, the Forced
	// Cluster Desired Version Assignment controller holds the cluster's desired
	// control plane version at this value, and the Normal Cluster Desired Version
	// Assignment controller excludes the cluster from rollout advancement. An SRE
	// PinnedVersion, if present, takes precedence over this value.
	ControlPlaneExactVersion *semver.Version `json:"controlPlaneExactVersion,omitempty"`

	// ZStreamUpdatePolicy controls automatic z-stream advancement. Immediate
	// follows the channel's best version without progressive rollout gates so
	// production e2e tests do not depend on the fleet's canary progress. SRE pins
	// and ControlPlaneExactVersion take precedence; unset uses normal rollout.
	// Written by: Frontend PUT/PATCH Cluster (admission)
	ZStreamUpdatePolicy ZStreamUpdatePolicy `json:"zStreamUpdatePolicy,omitempty"`

	// BackupScheduleOverride force-enables the cluster's Velero backup Schedules
	// against the backend's deployment-wide --backup-schedule-state. When set to
	// BackupScheduleStateEnabled, the backup schedule controller emits Schedules
	// with spec.paused=false even though the deployment is configured Disabled. The
	// per-cluster admin API pause (ServiceProviderCluster.Spec.BackupScheduleState)
	// still wins over this override. It is never set to Disabled: the absence of an
	// override is the empty value, and admission rejects any tag value other than
	// "Enabled".
	// Written by: Frontend PUT/PATCH Cluster (admission)
	BackupScheduleOverride BackupScheduleState `json:"backupScheduleOverride,omitempty"`

	// AutoNode stores the provisioning mode selected at cluster creation.
	// API 2027-02-01 accepts properties.autoNode.mode. Enabled stores Karpenter.
	// The default is empty. Updates retain the stored mode.
	// Written by: Frontend PUT/PATCH Cluster (admission)
	AutoNode AutoNodeMode `json:"autoNode,omitempty"`
}

// IsAutoNodeEnabled reports whether the features select the AutoNode mode.
// It is nil-safe, so callers can check a features pointer without a guard.
// It only reads the persisted request mode. It grants no identity and
// enables no controller. Every caller decides what the mode controls.
func (features *ExperimentalFeatures) IsAutoNodeEnabled() bool {
	return features != nil && features.AutoNode == AutoNodeKarpenter
}

// ZStreamUpdatePolicy controls how automatic z-stream updates are assigned.
type ZStreamUpdatePolicy string

const ImmediateZStreamUpdatePolicy ZStreamUpdatePolicy = "Immediate"

// ControlPlaneAvailability controls the AvailabilityPolicy for control plane components.
type ControlPlaneAvailability string

const (
	DefaultControlPlaneAvailability ControlPlaneAvailability = ""
	SingleReplicaControlPlane       ControlPlaneAvailability = "SingleReplica"
)

// ControlPlanePodSizing controls resource request sizing for hosted control plane components.
type ControlPlanePodSizing string

const (
	DefaultControlPlanePodSizing ControlPlanePodSizing = ""
	MinimalControlPlanePodSizing ControlPlanePodSizing = "Minimal"
)

// AutoNodeMode controls whether dynamic node provisioning is enabled for a cluster.
type AutoNodeMode string

const (
	DefaultAutoNodeMode AutoNodeMode = ""
	AutoNodeKarpenter   AutoNodeMode = "Karpenter"
)
