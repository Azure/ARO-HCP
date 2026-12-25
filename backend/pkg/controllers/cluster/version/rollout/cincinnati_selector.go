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
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/blang/semver/v4"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	clusterversion "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/version"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const cincinnatiRequestTimeout = 30 * time.Second

// cincinnatiBestVersionSelector implements BestVersionSelector on top of the
// OpenShift update service, reusing the per-cluster desired-version controller's
// SelectControlPlaneVersion (which applies GetZStreamOffset: stable holds one
// z-stream back, other channel groups take the latest).
type cincinnatiBestVersionSelector struct {
	roundTrip func(*http.Request) (*http.Response, error)
}

var _ BestVersionSelector = cincinnatiBestVersionSelector{}

// NewCincinnatiBestVersionSelector returns a BestVersionSelector backed by the
// OpenShift update service.
func NewCincinnatiBestVersionSelector() BestVersionSelector {
	return cincinnatiBestVersionSelector{roundTrip: http.DefaultTransport.RoundTrip}
}

// BestExactVersionForChannel returns the best exact version for the y-stream
// channel, offset by the channel group's z-stream offset. The graph request,
// including retries and reading the body, is bounded by cincinnatiRequestTimeout.
// Selection currently uses recency only.
// TODO: filter platform/control-plane risks from Cincinnati conditional updates.
func (s cincinnatiBestVersionSelector) BestExactVersionForChannel(ctx context.Context, yStreamChannel string) (*semver.Version, error) {
	logger := utils.LoggerFromContext(ctx)
	profile, err := fleetapihelpers.RolloutVersionFromName(yStreamChannel)
	if err != nil {
		return nil, fmt.Errorf("invalid y-stream channel %q: %w", yStreamChannel, err)
	}
	channelGroup, minor := profile.ChannelGroup, profile.ID
	// Nightly builds are assigned through the experimental exact-version
	// override; Cincinnati does not publish a graph for them.
	if channelGroup == "nightly" {
		return nil, nil
	}
	targetMinor, err := semver.ParseTolerant(minor)
	if err != nil {
		return nil, fmt.Errorf("invalid minor %q in channel %q: %w", minor, yStreamChannel, err)
	}
	logger.Info("Querying upgrade graph for best version", "ystreamChannel", yStreamChannel, "channelGroup", channelGroup, "targetMinor", targetMinor.String(), "zStreamOffset", clusterversion.GetZStreamOffset(channelGroup))
	ctx, cancel := context.WithTimeout(ctx, cincinnatiRequestTimeout)
	defer cancel()
	best, err := clusterversion.SelectControlPlaneVersion(ctx, s.roundTrip, channelGroup, targetMinor, clusterversion.GetZStreamOffset(channelGroup))
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to select best version for channel %q: %w", yStreamChannel, err))
	}
	return best, nil
}

// cincinnatiBridgeVersionSelector implements BridgeVersionSelector on top of the
// OpenShift update service, returning the next reachable release an eus cluster must
// step to along the requested even eus channel's graph (e.g. eus-4.22).
type cincinnatiBridgeVersionSelector struct {
	roundTrip func(*http.Request) (*http.Response, error)
}

var _ BridgeVersionSelector = cincinnatiBridgeVersionSelector{}

// NewCincinnatiBridgeVersionSelector returns a BridgeVersionSelector backed by the
// OpenShift update service.
func NewCincinnatiBridgeVersionSelector() BridgeVersionSelector {
	return cincinnatiBridgeVersionSelector{roundTrip: http.DefaultTransport.RoundTrip}
}

// NextStepVersionForChannel returns the next control plane release for an eus y-stream channel, or
// (nil, nil) for any non-eus channel group. It returns the immediate next release (one graph edge) on a
// shortest path from currentVersion toward rolloutTarget, so the control plane walks the eus graph one
// edge per completed step. When rolloutTargetIsPin is true the destination is exactly rolloutTarget and
// the upgrade is held if no path exists; otherwise the destination is the reachable release in
// rolloutTarget's minor at the channel group's z-stream offset. The graph request is bounded by
// cincinnatiRequestTimeout.
func (s cincinnatiBridgeVersionSelector) NextStepVersionForChannel(ctx context.Context, yStreamChannel string, currentVersion, rolloutTarget semver.Version, rolloutTargetIsPin bool) (*semver.Version, error) {
	logger := utils.LoggerFromContext(ctx)
	profile, err := fleetapihelpers.RolloutVersionFromName(yStreamChannel)
	if err != nil {
		return nil, fmt.Errorf("invalid y-stream channel %q: %w", yStreamChannel, err)
	}
	channelGroup, minor := profile.ChannelGroup, profile.ID
	if channelGroup != clusterversion.EUSChannelGroup {
		return nil, nil
	}
	channelMinor, err := semver.ParseTolerant(minor)
	if err != nil {
		return nil, fmt.Errorf("invalid minor %q in channel %q: %w", minor, yStreamChannel, err)
	}
	logger.Info("Querying upgrade graph for next eus step", "ystreamChannel", yStreamChannel, "channelGroup", channelGroup, "channelMinor", channelMinor.String(), "currentVersion", currentVersion.String(), "rolloutTarget", rolloutTarget.String(), "rolloutTargetIsPin", rolloutTargetIsPin, "zStreamOffset", clusterversion.GetZStreamOffset(channelGroup))
	ctx, cancel := context.WithTimeout(ctx, cincinnatiRequestTimeout)
	defer cancel()
	next, err := clusterversion.SelectControlPlaneVersionNextStep(ctx, s.roundTrip, channelGroup, currentVersion, rolloutTarget, rolloutTargetIsPin, clusterversion.GetZStreamOffset(channelGroup))
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to select next eus step for channel %q: %w", yStreamChannel, err))
	}
	return next, nil
}
