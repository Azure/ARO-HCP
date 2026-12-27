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

package rollout

import (
	"fmt"

	"github.com/blang/semver/v4"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configv1 "github.com/openshift/api/config/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
)

// minorString returns the "major.minor" string for a version (e.g. "4.21").
func minorString(v semver.Version) string {
	return fmt.Sprintf("%d.%d", v.Major, v.Minor)
}

// yStreamChannel builds a y-stream channel name from a channel group and a minor
// version, e.g. ("stable", "4.21") -> "stable-4.21".
func yStreamChannel(channelGroup, minor string) string {
	return channelGroup + "-" + minor
}

// earliestActiveVersionEntry returns the earliest (oldest) active-version entry.
// The active-version list is ordered newest-first and truncated at the first
// completed update, so the last element is the completed base the control plane
// is currently running. A cluster has "achieved" version v when its earliest
// active version equals v (i.e. the list has collapsed to just the completed
// target). Returns nil when there is no completed active version.
func earliestActiveVersionEntry(activeVersions []coreapi.ServiceProviderClusterActiveVersion) *coreapi.ServiceProviderClusterActiveVersion {
	for i := len(activeVersions) - 1; i >= 0; i-- {
		if activeVersions[i].Version != nil && activeVersions[i].State == configv1.CompletedUpdate {
			return &activeVersions[i]
		}
	}
	return nil
}

// highestCompletedActiveVersion returns the greatest completed active version at full
// major.minor.patch precision, or nil when there are none. Edge-by-edge EUS stepping advances one
// graph edge per completed release (including same-minor z hops like 4.20.48 -> 4.20.49), so it needs
// the exact completed version rather than a minor-granular one.
func highestCompletedActiveVersion(activeVersions []coreapi.ServiceProviderClusterActiveVersion) *semver.Version {
	var highest *semver.Version
	for i := range activeVersions {
		entry := activeVersions[i]
		if entry.Version == nil || entry.State != configv1.CompletedUpdate {
			continue
		}
		if highest == nil || entry.Version.GT(*highest) {
			highest = entry.Version
		}
	}
	return highest
}

// hasPartialActiveVersion reports whether any Partial update is still present.
func hasPartialActiveVersion(activeVersions []coreapi.ServiceProviderClusterActiveVersion) bool {
	for i := range activeVersions {
		if activeVersions[i].State == configv1.PartialUpdate {
			return true
		}
	}
	return false
}

// earliestActiveVersion returns the earliest (oldest) version present in a
// cluster's completed active versions, or nil when there are none.
func earliestActiveVersion(activeVersions []coreapi.ServiceProviderClusterActiveVersion) *semver.Version {
	if entry := earliestActiveVersionEntry(activeVersions); entry != nil {
		return entry.Version
	}
	return nil
}

// maxVersion returns the greater of two versions. nil is treated as "no bound",
// so maxVersion(nil, x) == x and maxVersion(x, nil) == x.
func maxVersion(a, b *semver.Version) *semver.Version {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case a.GTE(*b):
		return a
	default:
		return b
	}
}

// setDesiredVersion sets the cluster's desired control-plane version and, when
// the version changes or its timestamp is missing, records the transition time.
// This transition time feeds the rollout's mismatch/failure accounting.
func setDesiredVersion(serviceProviderCluster *coreapi.ServiceProviderCluster, newDesired *semver.Version, now metav1.Time) {
	current := serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion
	if current != nil && newDesired != nil && current.EQ(*newDesired) && !serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersionLastTransitionTime.IsZero() {
		return
	}
	serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion = newDesired
	serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersionLastTransitionTime = &now
}

// hasForcedVersion identifies clusters owned by forced assignment, even before
// that controller has persisted the override as their desired version.
func hasForcedVersion(cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) bool {
	return serviceProviderCluster.Spec.PinnedVersion.ExactVersion != nil ||
		cluster.ServiceProviderProperties.ExperimentalFeatures.ControlPlaneExactVersion != nil
}

// eusMinorUpgradeInProgress reports whether an EUS cluster has not yet reached its customer-requested
// minor and is therefore owned by the minor-upgrade controller as it walks the bridge one minor at a
// time. While this holds, other desired-version writers (progressive rollout, forced Immediate z-stream
// assignment) must not overwrite an in-flight step with a release that may skip a required graph edge.
//
// Two in-progress states are covered, matching membership.go:
//   - Mid-bridge: the desired version is still below the requested minor (bridging up).
//   - Entry hop in flight: the desired version has reached the requested minor but the control plane has
//     completed only a lower minor, so the entry hop into the requested minor is not finished. Letting
//     Immediate jump to the channel best here would skip the selected entry edge (e.g. replace 4.22.1
//     with 4.22.3 when the graph requires 4.21.45 -> 4.22.1 -> 4.22.3), which the minor-upgrade
//     controller cannot repair once desired already sits at the requested minor.
func eusMinorUpgradeInProgress(cluster *coreapi.Cluster, highestCompleted, desired *semver.Version) bool {
	if cluster.CustomerProperties.Version.ChannelGroup != metadataapi.ChannelGroupEus {
		return false
	}
	requested, err := semver.ParseTolerant(cluster.CustomerProperties.Version.ID)
	if err != nil {
		return false
	}
	if desired != nil && requested.Major == desired.Major && requested.Minor > desired.Minor {
		return true
	}
	if highestCompleted != nil && requested.Major == highestCompleted.Major && requested.Minor > highestCompleted.Minor {
		return true
	}
	return false
}

// versionString renders a possibly-nil version for logging.
func versionString(v *semver.Version) string {
	if v == nil {
		return "<none>"
	}
	return v.String()
}

// percentOfCeil returns ceil(pct/100 * total), so a small non-zero percentage of
// a small fleet still rounds up to at least one cluster.
func percentOfCeil(pct int, total int64) int64 {
	if pct <= 0 || total <= 0 {
		return 0
	}
	return (int64(pct)*total + 99) / 100
}
