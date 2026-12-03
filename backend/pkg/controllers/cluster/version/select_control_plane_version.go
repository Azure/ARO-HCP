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

package version

import (
	"context"
	"fmt"

	"github.com/blang/semver/v4"

	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controlplaneversion"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// stableChannelGroup is the OpenShift channel group of generally-available stable releases.
const stableChannelGroup = "stable"

// EUSChannelGroup is the OpenShift channel group of generally-available extended-update-support releases.
const EUSChannelGroup = "eus"

// defaultControlPlaneVersionOffset is the offset from the tip of a channel used when selecting a
// desired control plane version. Offset 0 selects the most recent (tip) release in the channel.
const defaultControlPlaneVersionOffset uint = 0

// GetZStreamOffset returns the offset from the tip of a channel to use when selecting a z-stream
// control plane version (offset 0 = the most recent release). The stable and eus channel groups use
// the penultimate release (offset 1) to avoid selecting a brand-new z-stream immediately; all
// other channel groups use the tip.
func GetZStreamOffset(channel string) uint {
	if channel == stableChannelGroup || channel == EUSChannelGroup {
		return 1
	}
	return defaultControlPlaneVersionOffset
}

// SelectControlPlaneVersion resolves the desired control plane version for a minor by querying the
// OpenShift update service (Cincinnati graph API) for that minor's channel and selecting the release
// at the given offset from the tip (offset 0 = most recent release). It bridges
// controlplaneversion.SelectControlPlaneVersion, which returns a configv1.Release, into the
// *semver.Version used by callers. It is exported for reuse by the fleet control-plane version
// rollout's best-version selector.
//
// This must not be called for the nightly channel group: the graph API does not serve nightly
// builds.
func SelectControlPlaneVersion(ctx context.Context, roundTripper controlplaneversion.RoundTrip, channelGroup string, minorVersion semver.Version, offset uint) (*semver.Version, error) {
	channel := fmt.Sprintf("%s-%d.%d", channelGroup, minorVersion.Major, minorVersion.Minor)
	release, err := controlplaneversion.SelectControlPlaneVersion(ctx, roundTripper, nil, channel, offset)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	selected, err := semver.ParseTolerant(release.Version)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to parse selected control plane version %q for channel %s: %w", release.Version, channel, err))
	}
	return &selected, nil
}

// SelectControlPlaneVersionBridge resolves an intermediate "bridge" control plane version for an EUS
// upgrade from currentVersion toward rolloutTarget. EUS channels are published only for even minors
// (e.g. eus-4.22) but their graphs include the odd bridge minor (4.21) so a cluster can walk
// 4.20 -> 4.21 -> 4.22 while staying on the eus channel group. It queries the even eus channel of
// rolloutTarget's minor and selects a bridge-minor (rolloutTarget.Minor-1) release that is reachable
// from currentVersion and reaches rolloutTarget along the graph's edges, at the given offset from the
// tip. Honoring edges keeps selection from picking a same-minor release that has no upgrade path to
// the target.
func SelectControlPlaneVersionBridge(ctx context.Context, roundTripper controlplaneversion.RoundTrip, channelGroup string, currentVersion, rolloutTarget semver.Version, offset uint) (*semver.Version, error) {
	bridgeMinor := rolloutTarget
	bridgeMinor.Minor = rolloutTarget.Minor - 1
	channel := fmt.Sprintf("%s-%d.%d", channelGroup, rolloutTarget.Major, rolloutTarget.Minor)
	release, err := controlplaneversion.SelectBridgeVersionForMinor(ctx, roundTripper, nil, channel, currentVersion, rolloutTarget, bridgeMinor, offset)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	selected, err := semver.ParseTolerant(release.Version)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to parse selected bridge control plane version %q from channel %s (minor %d.%d): %w", release.Version, channel, bridgeMinor.Major, bridgeMinor.Minor, err))
	}
	return &selected, nil
}

// SelectControlPlaneVersionNextStep resolves the next control plane release for an EUS upgrade: the
// immediate next release (one graph edge) on a shortest path from currentVersion toward the EUS target.
// The control plane can only upgrade to a direct successor of its current version, so a multi-minor EUS
// upgrade is walked one edge per completed step. When targetIsPin is true the destination is exactly
// rolloutTarget (an authoritative fleet pin), held if unreachable; otherwise it is the release in
// rolloutTarget's minor reachable from currentVersion, chosen at offset from the tip.
func SelectControlPlaneVersionNextStep(ctx context.Context, roundTripper controlplaneversion.RoundTrip, channelGroup string, currentVersion, rolloutTarget semver.Version, targetIsPin bool, offset uint) (*semver.Version, error) {
	channel := fmt.Sprintf("%s-%d.%d", channelGroup, rolloutTarget.Major, rolloutTarget.Minor)
	release, err := controlplaneversion.SelectNextStepVersion(ctx, roundTripper, nil, channel, currentVersion, rolloutTarget, targetIsPin, offset)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	selected, err := semver.ParseTolerant(release.Version)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to parse selected next-step control plane version %q from channel %s: %w", release.Version, channel, err))
	}
	return &selected, nil
}
