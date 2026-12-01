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

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/blang/semver/v4"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	clusterversion "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/version"
	"github.com/Azure/ARO-HCP/internal/cpoutofband"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

type controlPlaneVersionRolloutPin struct {
	ExactVersion      string `json:"exactVersion"`
	UntilExactVersion string `json:"untilExactVersion"`
}

var _ = Describe("SRE", func() {
	DescribeTable("pins the control plane version rollout to an out-of-band version",
		labels.RequireNothing,
		labels.High,
		labels.Positive,
		labels.CoreInfraService,
		labels.DevelopmentOnly,
		labels.AroRpApiCompatible,
		labels.MIContainers(0),
		labels.StartPriority(labels.StartPriorityMax),
		func(ctx context.Context, minorReleaseLine string) {
			channelGroup := framework.DefaultOpenshiftChannelGroup()
			if strings.EqualFold(channelGroup, metadataapi.ChannelGroupNightly) {
				Skip("nightly has no control plane version rollout best exact version")
			}
			minor, err := semver.ParseTolerant(minorReleaseLine)
			Expect(err).NotTo(HaveOccurred(), "invalid control-plane minor %q", minorReleaseLine)

			By(fmt.Sprintf("selecting an out-of-band prerelease for %d.%d", minor.Major, minor.Minor))
			targetVersion, found := cpoutofband.LatestPrereleaseForMinor(minor.Major, minor.Minor)
			if !found {
				Skip(fmt.Sprintf("no out-of-band prerelease for %d.%d", minor.Major, minor.Minor))
			}
			target := targetVersion.String()
			// pinning until to patch+2 is an arbitrary choice so the pin does not stay active for long.
			By(fmt.Sprintf("making until by adding 2 to the %s patch", target))
			untilVersion := semver.Version{Major: targetVersion.Major, Minor: targetVersion.Minor, Patch: targetVersion.Patch + 2}
			until := untilVersion.String()
			channel := fmt.Sprintf("%s-%d.%d", channelGroup, minor.Major, minor.Minor)

			By(fmt.Sprintf("selecting the control plane version for %s", channel))
			selectedRelease, err := framework.SelectControlPlaneVersion(ctx, http.DefaultTransport.RoundTrip, nil, channel, clusterversion.GetZStreamOffset(channelGroup))
			if framework.IsVersionNotFoundError(err) || (err == nil && selectedRelease == nil) {
				Skip(fmt.Sprintf("no selected control plane version for %s", channel))
			}
			Expect(err).NotTo(HaveOccurred(), "failed to select control plane version for %s", channel)
			selectedVersion, err := semver.Parse(selectedRelease.Version)
			Expect(err).NotTo(HaveOccurred(), "failed to parse selected control plane version %q", selectedRelease.Version)
			if selectedVersion.GT(untilVersion) {
				Skip(fmt.Sprintf("no need to pin %s: selected control plane version %s is already greater than until %s", channel, selectedVersion, until))
			}

			tc := framework.NewTestContext()
			httpClient, adminAPIAddress, err := tc.NewAdminAPIHTTPClient(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to create admin API HTTP client")
			pinURL := fmt.Sprintf("%s/admin/v1/versionrollouts/%s/pinnedversion", adminAPIAddress, channel)
			request := controlPlaneVersionRolloutPin{ExactVersion: target, UntilExactVersion: until}
			body, err := json.Marshal(request)
			Expect(err).NotTo(HaveOccurred(), "failed to encode rollout pin request for %s", target)

			By(fmt.Sprintf("pinning rollout %s to out-of-band %s until %s", channel, target, until))
			pin, err := framework.DoAdminAPIRequest[controlPlaneVersionRolloutPin](ctx, httpClient, http.MethodPost, pinURL, http.StatusOK, bytes.NewReader(body))
			Expect(err).NotTo(HaveOccurred(), "failed to pin rollout %s to %s until %s", channel, target, until)
			Expect(pin).To(BeComparableTo(request), "admin API returned an unexpected pin for rollout %s", channel)
		},
		Entry("for 4.20", "4.20"),
		Entry("for 4.21", "4.21"),
		Entry("for 4.22", "4.22"),
		Entry("for 4.23", "4.23"),
		Entry("for 5.0", "5.0"),
		Entry("for 5.1", "5.1"),
		Entry("for 5.2", "5.2"),
		Entry("for 5.3", "5.3"),
		Entry("for 5.4", "5.4"),
		Entry("for 5.5", "5.5"),
		Entry("for 5.6", "5.6"),
		Entry("for 5.7", "5.7"),
		Entry("for 5.8", "5.8"),
		Entry("for 5.9", "5.9"),
		Entry("for 5.10", "5.10"),
		Entry("for 5.11", "5.11"),
		Entry("for 5.12", "5.12"),
	)
})
