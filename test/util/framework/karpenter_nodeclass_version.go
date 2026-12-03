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
	"io"
	"net/url"
	"strings"

	"github.com/blang/semver/v4"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	clusterversion "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/version"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controlplaneversion"
)

// KarpenterUpgradePair records why a resolved target has no usable predecessor.
type KarpenterUpgradePair struct {
	Target, Initial string
	Unavailable     error
}

// WriteOutcome writes one record after selection fails to find a pair or the upgrade succeeds.
func (p KarpenterUpgradePair) WriteOutcome(w io.Writer) error {
	if p.Unavailable != nil {
		_, err := fmt.Fprintf(w, "AUTONODE_UPGRADE_OUTCOME=unavailable: %s\n", strings.Join(strings.Fields(p.Unavailable.Error()), " "))
		return err
	}
	_, err := fmt.Fprintf(w, "AUTONODE_UPGRADE_OUTCOME=executed initial=%s target=%s\n", p.Initial, p.Target)
	return err
}

// ResolveKarpenterUpgradePair selects two releases without changing the process-wide version defaults.
func ResolveKarpenterUpgradePair(ctx context.Context, transport controlplaneversion.RoundTrip, updateService *url.URL, channelGroup, minor string) (KarpenterUpgradePair, error) {
	channel := channelGroup + "-" + minor
	lookup := func(offset uint) (semver.Version, error) {
		var version string
		if channelGroup == "nightly" {
			resolved, err := GetLatestNightlyInstallVersion(ctx, channelGroup, minor)
			if err != nil {
				return semver.Version{}, err
			}
			version = resolved
		} else {
			release, err := SelectControlPlaneVersion(ctx, transport, updateService, channel, offset)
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

	offset := clusterversion.GetZStreamOffset(channelGroup)
	target, err := lookup(offset)
	if err != nil {
		return KarpenterUpgradePair{}, fmt.Errorf("resolve target on %s at offset %d: %w", channel, offset, err)
	}
	pair := KarpenterUpgradePair{Target: target.String()}
	if channelGroup == "nightly" {
		pair.Unavailable = errors.New("the nightly channel only supports offset zero")
		return pair, nil
	}
	initial, err := lookup(offset + 1)
	switch {
	case errors.Is(err, controlplaneversion.ErrNoReleasesInChannel), errors.Is(err, controlplaneversion.ErrInsufficientReleasesForOffset):
		pair.Unavailable = err
	case err != nil:
		return KarpenterUpgradePair{}, fmt.Errorf("resolve initial on %s at offset %d: %w", channel, offset+1, err)
	case !initial.LT(target):
		pair.Unavailable = fmt.Errorf("initial %s does not precede target %s", initial, target)
	default:
		pair.Initial = initial.String()
	}
	return pair, nil
}

// UpdateOpenShiftAzureNodeClassVersion changes only spec.version. The caller
// must wait for node replacement and check the version of the new nodes.
func UpdateOpenShiftAzureNodeClassVersion(ctx context.Context, adminRESTConfig *rest.Config, name, version string) error {
	if name == "" {
		return fmt.Errorf("the NodeClass name must not be empty")
	}
	if _, err := semver.Parse(version); err != nil || len(version) < 5 || len(version) > 64 {
		return fmt.Errorf("NodeClass version %q must be a full semantic version with 5 to 64 characters", version)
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
