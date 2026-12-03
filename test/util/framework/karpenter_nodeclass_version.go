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

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"

	"github.com/blang/semver/v4"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	clusterversion "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/version"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controlplaneversion"
)

// errNightlyOnlyOffsetZero marks a nightly channel. Nightly serves only its
// latest release, so it can never provide an upgrade pair.
var errNightlyOnlyOffsetZero = errors.New("the nightly channel only supports offset zero")

// resolveKarpenterChannelVersion resolves one release from the channel at the
// given z-stream offset. Offset 0 is the channel tip; offset 1 is the release
// before it. Nightly builds are not served by the update-service graph API,
// so nightly resolves only offset zero.
func resolveKarpenterChannelVersion(ctx context.Context, transport controlplaneversion.RoundTrip, updateService *url.URL, channelGroup, minor string, offset uint) (semver.Version, error) {
	var version string
	if channelGroup == "nightly" {
		if offset != 0 {
			return semver.Version{}, errNightlyOnlyOffsetZero
		}
		resolved, err := GetLatestNightlyInstallVersion(ctx, channelGroup, minor)
		if err != nil {
			return semver.Version{}, err
		}
		version = resolved
	} else {
		release, err := SelectControlPlaneVersion(ctx, transport, updateService, channelGroup+"-"+minor, offset)
		if err != nil {
			return semver.Version{}, err
		}
		version = release.Version
	}
	v, err := semver.Parse(version)
	if err != nil || fmt.Sprintf("%d.%d", v.Major, v.Minor) != minor {
		return semver.Version{}, fmt.Errorf("expected a full %s.x version, got %q", minor, version)
	}
	return v, nil
}

// ResolveKarpenterUpgradePair selects two releases without changing the
// process-wide version defaults. target is the channel tip at the z-stream
// offset. initial is the release one z-stream behind it. The stable offset
// is 1, so stable serves a pair only with at least three releases in the
// minor. With exactly two, target is the older release and no pair exists.
// This matches the node pool z-stream upgrade specs.
//
// The three outcomes stay distinct. A pair returns (initial, target, nil).
// A valid channel that cannot serve a pair returns ("", target, err) where
// err is one of the reasons IsKarpenterUpgradePairAbsent accepts; the
// scenario can still run at target without the upgrade leg. Any other error
// returns ("", "", err): the lookup failed, and the caller must fail rather
// than let a passing subnet run mask a broken graph request.
func ResolveKarpenterUpgradePair(ctx context.Context, transport controlplaneversion.RoundTrip, updateService *url.URL, channelGroup, minor string) (initial, target string, unavailable error) {
	offset := clusterversion.GetZStreamOffset(channelGroup)
	targetVersion, err := resolveKarpenterChannelVersion(ctx, transport, updateService, channelGroup, minor, offset)
	if err != nil {
		return "", "", fmt.Errorf("resolve target on %s-%s at offset %d: %w", channelGroup, minor, offset, err)
	}
	initialVersion, err := resolveKarpenterChannelVersion(ctx, transport, updateService, channelGroup, minor, offset+1)
	switch {
	case errors.Is(err, errNightlyOnlyOffsetZero),
		errors.Is(err, controlplaneversion.ErrNoReleasesInChannel),
		errors.Is(err, controlplaneversion.ErrInsufficientReleasesForOffset):
		// The channel cannot serve a pair. The scenario can still run at the
		// target version without the upgrade leg.
		return "", targetVersion.String(), err
	case err != nil:
		return "", "", fmt.Errorf("resolve initial on %s-%s at offset %d: %w", channelGroup, minor, offset+1, err)
	case !initialVersion.LT(targetVersion):
		// A broken ordering is a failed lookup, not a degradable channel.
		return "", "", fmt.Errorf("initial %s does not precede target %s", initialVersion, targetVersion)
	}
	return initialVersion.String(), targetVersion.String(), nil
}

// IsKarpenterUpgradePairAbsent reports whether err is one of the reasons a
// valid channel still cannot serve an upgrade pair. Only these reasons allow
// the custom-subnet scenario to run without the upgrade leg; every other
// error must fail the scenario.
func IsKarpenterUpgradePairAbsent(err error) bool {
	return errors.Is(err, errNightlyOnlyOffsetZero) ||
		errors.Is(err, controlplaneversion.ErrNoReleasesInChannel) ||
		errors.Is(err, controlplaneversion.ErrInsufficientReleasesForOffset)
}

// UpdateOpenShiftAzureNodeClassVersion changes only spec.version. The caller
// must wait for node replacement and check the version of the new nodes.
func UpdateOpenShiftAzureNodeClassVersion(ctx context.Context, adminRESTConfig *rest.Config, name, version string) error {
	if len(name) == 0 {
		return fmt.Errorf("the NodeClass name must not be empty")
	}
	// Strict semver.Parse already requires a full X.Y.Z. The upper bound is
	// independent: a valid prerelease can exceed the NodeClass field's
	// accepted length.
	if _, err := semver.Parse(version); err != nil || len(version) > 64 {
		return fmt.Errorf("NodeClass version %q must be a full semantic version of at most 64 characters", version)
	}
	client, err := dynamic.NewForConfig(adminRESTConfig)
	if err != nil {
		return fmt.Errorf("failed to create dynamic client: %w", err)
	}
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"version": version}})
	if err != nil {
		return fmt.Errorf("failed to encode NodeClass version patch: %w", err)
	}
	if _, err := client.Resource(openShiftAzureNodeClassGVR).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("failed to set OpenShiftAzureNodeClass %q spec.version to %q: %w", name, version, err)
	}
	return nil
}
