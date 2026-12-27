// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package version

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/blang/semver/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetZStreamOffset verifies that the stable and eus channel groups select the penultimate
// release (offset 1) while every other channel group uses the tip (offset 0).
func TestGetZStreamOffset(t *testing.T) {
	tests := []struct {
		channel string
		want    uint
	}{
		{channel: "stable", want: 1},
		{channel: "eus", want: 1},
		{channel: "candidate", want: 0},
		{channel: "fast", want: 0},
		{channel: "nightly", want: 0},
		{channel: "", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.channel, func(t *testing.T) {
			assert.Equalf(t, tt.want, GetZStreamOffset(tt.channel), "unexpected z-stream offset for channel %q", tt.channel)
		})
	}
}

// graphResponseRoundTripper returns a RoundTrip that always responds with the given Cincinnati
// graph JSON body and HTTP 200. It records whether it was invoked so a test can assert that the
// graph path was (or was not) taken.
func graphResponseRoundTripper(body string, called *bool) func(*http.Request) (*http.Response, error) {
	return func(*http.Request) (*http.Response, error) {
		if called != nil {
			*called = true
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	}
}

// TestSelectControlPlaneVersion_ReturnsChannelTipAtOffset verifies that selectControlPlaneVersion
// queries the OpenShift update service (graph API) for the minor's channel and returns the release at
// the requested offset from the tip, independent of any active versions.
func TestSelectControlPlaneVersion_ReturnsChannelTipAtOffset(t *testing.T) {
	// Nodes intentionally out of order to prove selection sorts descending.
	graphJSON := `{"nodes":[` +
		`{"version":"4.20.1","payload":"quay.io/openshift-release-dev/ocp-release:4.20.1-multi"},` +
		`{"version":"4.20.5","payload":"quay.io/openshift-release-dev/ocp-release:4.20.5-multi"},` +
		`{"version":"4.20.3","payload":"quay.io/openshift-release-dev/ocp-release:4.20.3-multi"}` +
		`]}`

	tests := []struct {
		name   string
		offset uint
		want   string
	}{
		{name: "tip", offset: 0, want: "4.20.5"},
		{name: "penultimate", offset: 1, want: "4.20.3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var graphCalled bool
			result, err := SelectControlPlaneVersion(context.Background(), graphResponseRoundTripper(graphJSON, &graphCalled), "candidate", semver.MustParse("4.20.0"), tt.offset)
			require.NoError(t, err, "expected selectControlPlaneVersion to succeed")
			require.NotNil(t, result, "expected a resolved version")
			assert.Equal(t, tt.want, result.String(), "unexpected version for offset %d", tt.offset)
			assert.True(t, graphCalled, "expected the graph API round tripper to be invoked")
		})
	}
}

// bridgeGraphJSON is an eus-4.22 graph mixing 4.20.z, 4.21.z bridge nodes, and 4.22.z targets, out of
// order. Node indices: 0=4.22.8, 1=4.21.4, 2=4.20.9, 3=4.21.6, 4=4.22.4. Edges wire a real EUS walk
// 4.20.9 -> {4.21.4, 4.21.6} -> {4.22.8, 4.22.4}, so both 4.21 nodes are reachable from 4.20.9 and
// reach either 4.22 target.
const bridgeGraphJSON = `{"nodes":[` +
	`{"version":"4.22.8","payload":"quay.io/openshift-release-dev/ocp-release:4.22.8-multi"},` +
	`{"version":"4.21.4","payload":"quay.io/openshift-release-dev/ocp-release:4.21.4-multi"},` +
	`{"version":"4.20.9","payload":"quay.io/openshift-release-dev/ocp-release:4.20.9-multi"},` +
	`{"version":"4.21.6","payload":"quay.io/openshift-release-dev/ocp-release:4.21.6-multi"},` +
	`{"version":"4.22.4","payload":"quay.io/openshift-release-dev/ocp-release:4.22.4-multi"}` +
	`],"edges":[[2,1],[2,3],[1,0],[3,0],[1,4],[3,4]]}`

// TestSelectControlPlaneVersionBridge_SelectsReachableBridgeMinor verifies that the bridge selector
// queries the even eus channel (eus-4.22) and returns a 4.21 bridge reachable from the current 4.20.9
// that also reaches the 4.22.8 target, at the requested offset, even when the graph mixes minors.
func TestSelectControlPlaneVersionBridge_SelectsReachableBridgeMinor(t *testing.T) {
	tests := []struct {
		name   string
		offset uint
		want   string
	}{
		{name: "bridge tip", offset: 0, want: "4.21.6"},
		{name: "bridge penultimate", offset: 1, want: "4.21.4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var graphCalled bool
			result, err := SelectControlPlaneVersionBridge(context.Background(), graphResponseRoundTripper(bridgeGraphJSON, &graphCalled), EUSChannelGroup, semver.MustParse("4.20.9"), semver.MustParse("4.22.8"), tt.offset)
			require.NoError(t, err, "expected bridge selection to succeed")
			require.NotNil(t, result, "expected a resolved bridge version")
			assert.Equal(t, tt.want, result.String(), "unexpected bridge version for offset %d", tt.offset)
			assert.True(t, graphCalled, "expected the graph API round tripper to be invoked")
		})
	}
}

// TestSelectControlPlaneVersionBridge_MissingBridgeMinorErrors verifies that the selector reports an
// error when the even eus channel graph contains no release for the bridge minor, without falling
// back to a 4.20 or 4.22 release.
func TestSelectControlPlaneVersionBridge_MissingBridgeMinorErrors(t *testing.T) {
	// eus-4.22 graph with only 4.20.z and 4.22.z nodes and a direct edge; no 4.21 bridge is available.
	graphJSON := `{"nodes":[` +
		`{"version":"4.20.9","payload":"quay.io/openshift-release-dev/ocp-release:4.20.9-multi"},` +
		`{"version":"4.22.8","payload":"quay.io/openshift-release-dev/ocp-release:4.22.8-multi"}` +
		`],"edges":[[0,1]]}`

	result, err := SelectControlPlaneVersionBridge(context.Background(), graphResponseRoundTripper(graphJSON, nil), EUSChannelGroup, semver.MustParse("4.20.9"), semver.MustParse("4.22.8"), 0)
	require.Error(t, err, "expected an error when the graph has no bridge-minor release")
	require.Nil(t, result, "expected no bridge version when none is reachable")
}

// TestSelectControlPlaneVersionBridge_SkipsUnreachableBridgeMinor verifies that a 4.21 node present in
// the graph but with no edge path from the current release to the target is not selected: presence in
// the same graph is not treated as reachability.
func TestSelectControlPlaneVersionBridge_SkipsUnreachableBridgeMinor(t *testing.T) {
	// 4.21.6 is reachable from 4.20.9 and reaches 4.22.8. 4.21.9 is an island: no edge in or out.
	graphJSON := `{"nodes":[` +
		`{"version":"4.22.8","payload":"quay.io/openshift-release-dev/ocp-release:4.22.8-multi"},` +
		`{"version":"4.21.9","payload":"quay.io/openshift-release-dev/ocp-release:4.21.9-multi"},` +
		`{"version":"4.20.9","payload":"quay.io/openshift-release-dev/ocp-release:4.20.9-multi"},` +
		`{"version":"4.21.6","payload":"quay.io/openshift-release-dev/ocp-release:4.21.6-multi"}` +
		`],"edges":[[2,3],[3,0]]}`

	// Offset 0 would pick the newest 4.21 (4.21.9) if selection ignored edges; reachability must
	// pick 4.21.6 instead.
	result, err := SelectControlPlaneVersionBridge(context.Background(), graphResponseRoundTripper(graphJSON, nil), EUSChannelGroup, semver.MustParse("4.20.9"), semver.MustParse("4.22.8"), 0)
	require.NoError(t, err, "expected bridge selection to succeed with a reachable 4.21")
	require.NotNil(t, result, "expected a resolved bridge version")
	assert.Equal(t, "4.21.6", result.String(), "expected the reachable 4.21, not the newer unreachable island")
}
