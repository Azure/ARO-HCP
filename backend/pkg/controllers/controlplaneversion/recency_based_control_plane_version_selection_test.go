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

package controlplaneversion

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/blang/semver/v4"

	configv1 "github.com/openshift/api/config/v1"
)

func makeNode(version string) node {
	return node{
		Version: version,
		Payload: fmt.Sprintf("quay.io/openshift-release-dev/ocp-release:%s-multi", version),
	}
}

func jsonBody(v interface{}) io.ReadCloser {
	b, _ := json.Marshal(v)
	return io.NopCloser(strings.NewReader(string(b)))
}

func TestSelectControlPlaneVersionInstall(t *testing.T) {
	tests := []struct {
		name            string
		graph           graph
		offset          uint
		expectedVersion string
		expectedError   string
	}{
		{
			name: "returns highest version with offset 0",
			graph: graph{
				Nodes: []node{
					makeNode("4.20.1"),
					makeNode("4.20.2"),
					makeNode("4.20.3"),
				},
			},
			expectedVersion: "4.20.3",
		},
		{
			name: "returns penultimate version with offset 1",
			graph: graph{
				Nodes: []node{
					makeNode("4.20.1"),
					makeNode("4.20.2"),
					makeNode("4.20.3"),
				},
			},
			offset:          1,
			expectedVersion: "4.20.2",
		},
		{
			name: "excessive offset",
			graph: graph{
				Nodes: []node{
					makeNode("4.20.1"),
				},
			},
			offset:        1,
			expectedError: "not enough releases in channel for requested offset: 1 releases found in https://api.openshift.com/api/upgrades_info/graph?arch=multi&channel=fast-4.20 for the requested 1 offset",
		},
		{
			name:          "empty graph",
			expectedError: "no releases found in channel: https://api.openshift.com/api/upgrades_info/graph?arch=multi&channel=fast-4.20",
		},
		{
			// The channel graph lists prior-minor nodes; the offset must not spill
			// into them once the channel minor is exhausted.
			name: "offset does not spill into an older minor",
			graph: graph{
				Nodes: []node{
					makeNode("4.20.1"),
					makeNode("4.19.10"),
					makeNode("4.19.9"),
				},
			},
			offset:        1,
			expectedError: "not enough releases in channel for requested offset: 1 releases found in https://api.openshift.com/api/upgrades_info/graph?arch=multi&channel=fast-4.20 for the requested 1 offset",
		},
		{
			// A graph with no node in the channel's own minor yields no releases,
			// rather than returning a version from an older minor.
			name: "no releases in the channel minor",
			graph: graph{
				Nodes: []node{
					makeNode("4.19.9"),
					makeNode("4.19.10"),
				},
			},
			expectedError: "no releases found in channel: https://api.openshift.com/api/upgrades_info/graph?arch=multi&channel=fast-4.20",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			roundTripper := func(request *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       jsonBody(tt.graph),
				}, nil
			}

			version, err := SelectControlPlaneVersion(context.Background(), roundTripper, nil, "fast-4.20", tt.offset)
			if len(tt.expectedError) == 0 && err != nil {
				t.Error(err)
			} else if len(tt.expectedError) > 0 && err == nil {
				t.Errorf("expected error %q, but got %v", tt.expectedError, err)
			} else if err != nil && err.Error() != tt.expectedError {
				t.Errorf("expected error %q, but got %q", tt.expectedError, err)
			}
			if len(tt.expectedVersion) == 0 && version != nil {
				t.Errorf("expected nil version, got %v", version)
			} else if len(tt.expectedVersion) > 0 && version == nil {
				t.Errorf("expected version %q, but got %v", tt.expectedVersion, version)
			} else if version != nil && version.Version != tt.expectedVersion {
				t.Errorf("expected version %q, but got %v", tt.expectedVersion, version)
			}
		})
	}
}

func mustParse(t *testing.T, s string) semver.Version {
	t.Helper()
	v, err := semver.ParseTolerant(s)
	if err != nil {
		t.Fatalf("failed to parse version %q: %v", s, err)
	}
	return v
}

// edgeGraph builds a graph from a list of version strings and version-pair edges, resolving each
// version to its node index so tests express edges by version rather than by index.
func edgeGraph(versions []string, edges [][2]string) graph {
	index := make(map[string]int, len(versions))
	g := graph{}
	for i, version := range versions {
		index[version] = i
		g.Nodes = append(g.Nodes, makeNode(version))
	}
	for _, edge := range edges {
		g.Edges = append(g.Edges, []int{index[edge[0]], index[edge[1]]})
	}
	return g
}

func versionStrings(releases []configv1.Release) []string {
	out := make([]string, 0, len(releases))
	for _, release := range releases {
		out = append(out, release.Version)
	}
	return out
}

// mixedMinorEUSGraph reproduces the eus-4.22 graph shape that broke a 4.20 -> 4.22 upgrade in CI
// (AROSLSRE, Prow 2131105082115100672): from the penultimate 4.20.48 the only route to 4.22 is
// 4.20.48 -> 4.20.49 -> 4.21.45 -> 4.22.25, while the penultimate target 4.22.24 is reachable only from
// the older 4.21.44, which the current version cannot reach. A single-hop selector finds no bridge.
func mixedMinorEUSGraph() graph {
	return edgeGraph(
		[]string{"4.20.48", "4.20.49", "4.21.44", "4.21.45", "4.22.24", "4.22.25"},
		[][2]string{
			{"4.20.48", "4.20.49"},
			{"4.20.49", "4.21.45"},
			{"4.21.45", "4.22.25"},
			{"4.21.44", "4.22.24"},
		},
	)
}

func TestReachableBridgeReleasesMixedMinor(t *testing.T) {
	g := mixedMinorEUSGraph()

	bridges := reachableBridgeReleases(g, mustParse(t, "4.20.48"), mustParse(t, "4.22.24"), mustParse(t, "4.21.0"))
	if got := versionStrings(bridges); len(got) != 1 || got[0] != "4.21.45" {
		t.Errorf("expected bridge [4.21.45] reachable transitively from 4.20.48, got %v", got)
	}

	// The penultimate target 4.22.24 is unreachable from the bridge the cluster lands on, so the final
	// hop must resolve to the reachable 4.22.25 rather than the channel-wide best.
	finals := reachableReleasesInMinor(g, mustParse(t, "4.21.45"), mustParse(t, "4.22.0"))
	if got := versionStrings(finals); len(got) != 1 || got[0] != "4.22.25" {
		t.Errorf("expected reachable final [4.22.25] from 4.21.45, got %v", got)
	}

	// Nothing in the 4.21 minor is reachable from a current version with no outgoing path.
	isolated := reachableBridgeReleases(g, mustParse(t, "4.22.25"), mustParse(t, "4.22.24"), mustParse(t, "4.21.0"))
	if len(isolated) != 0 {
		t.Errorf("expected no bridge reachable from 4.22.25, got %v", versionStrings(isolated))
	}
}

func TestNextHopTowardTargetMixedMinor(t *testing.T) {
	g := mixedMinorEUSGraph()
	parsed := parseNodeVersions(g)

	// The control plane walks one edge at a time: 4.20.48 -> 4.20.49 -> 4.21.45 -> 4.22.25. Each step
	// returns the immediate successor, never the far target, because the control plane can only upgrade
	// to a direct successor of its current version.
	for _, step := range []struct{ from, want string }{
		{from: "4.20.48", want: "4.20.49"},
		{from: "4.20.49", want: "4.21.45"},
		{from: "4.21.45", want: "4.22.25"},
	} {
		hop := nextHopTowardTarget(g, parsed, mustParse(t, step.from), mustParse(t, "4.22.25"))
		if hop == nil || hop.Version != step.want {
			t.Errorf("next hop from %s toward 4.22.25: want %s, got %v", step.from, step.want, hop)
		}
	}

	// A pinned destination that is unreachable from the current version yields no hop, so the upgrade
	// holds rather than substituting a different release.
	if hop := nextHopTowardTarget(g, parsed, mustParse(t, "4.20.48"), mustParse(t, "4.22.24")); hop != nil {
		t.Errorf("expected no hop toward unreachable 4.22.24 from 4.20.48, got %v", hop.Version)
	}
}

func TestSelectNextStepVersionMixedMinor(t *testing.T) {
	roundTripper := func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: jsonBody(mixedMinorEUSGraph())}, nil
	}

	// Non-pin: destination is the reachable 4.22.z at the eus offset (clamped to the only reachable
	// 4.22.25), and the returned step is the first edge toward it.
	step, err := SelectNextStepVersion(context.Background(), roundTripper, nil, "eus-4.22",
		mustParse(t, "4.20.48"), mustParse(t, "4.22.24"), false, 1)
	if err != nil {
		t.Fatalf("unexpected error selecting next step: %v", err)
	}
	if step.Version != "4.20.49" {
		t.Errorf("expected first step 4.20.49 toward reachable 4.22, got %q", step.Version)
	}

	// Pin: the destination must be exactly the pinned 4.22.24, which is unreachable from 4.20.48, so the
	// upgrade is held (error) rather than redirected to 4.22.25.
	_, err = SelectNextStepVersion(context.Background(), roundTripper, nil, "eus-4.22",
		mustParse(t, "4.20.48"), mustParse(t, "4.22.24"), true, 1)
	if err == nil {
		t.Errorf("expected error (hold) for unreachable pinned destination 4.22.24")
	}

	// Bridge existence check used by the e2e preflight still resolves transitively.
	bridge, err := SelectBridgeVersionForMinor(context.Background(), roundTripper, nil, "eus-4.22",
		mustParse(t, "4.20.48"), mustParse(t, "4.22.24"), mustParse(t, "4.21.0"), 0)
	if err != nil {
		t.Fatalf("unexpected error selecting bridge: %v", err)
	}
	if bridge.Version != "4.21.45" {
		t.Errorf("expected bridge 4.21.45, got %q", bridge.Version)
	}
}

// TestSelectNextStepVersionRejectsMinorSkippingEdge verifies that when the graph offers both the
// stepwise bridge path (4.20.9 -> 4.21.6 -> 4.22.8) and a direct minor-skipping edge (4.20.9 -> 4.22.8),
// the next step is the bridge rather than the direct jump: the control plane must step through 4.21.
func TestSelectNextStepVersionRejectsMinorSkippingEdge(t *testing.T) {
	bridged := edgeGraph(
		[]string{"4.20.9", "4.21.6", "4.22.8"},
		[][2]string{
			{"4.20.9", "4.21.6"},
			{"4.21.6", "4.22.8"},
			{"4.20.9", "4.22.8"},
		},
	)
	roundTripper := func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: jsonBody(bridged)}, nil
	}

	step, err := SelectNextStepVersion(context.Background(), roundTripper, nil, "eus-4.22",
		mustParse(t, "4.20.9"), mustParse(t, "4.22.8"), false, 0)
	if err != nil {
		t.Fatalf("unexpected error selecting next step: %v", err)
	}
	if step.Version != "4.21.6" {
		t.Errorf("expected first step 4.21.6 (bridge), got %q; the direct 4.20.9 -> 4.22.8 edge must not be used", step.Version)
	}
}

// TestSelectNextStepVersionHoldsWithoutBridgePath verifies that when the only route to the target minor
// is a minor-skipping edge (4.20.9 -> 4.22.8 with no 4.21 bridge), the upgrade is held rather than
// taking the skip.
func TestSelectNextStepVersionHoldsWithoutBridgePath(t *testing.T) {
	skipOnly := edgeGraph(
		[]string{"4.20.9", "4.22.8"},
		[][2]string{
			{"4.20.9", "4.22.8"},
		},
	)
	roundTripper := func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: jsonBody(skipOnly)}, nil
	}

	if _, err := SelectNextStepVersion(context.Background(), roundTripper, nil, "eus-4.22",
		mustParse(t, "4.20.9"), mustParse(t, "4.22.8"), false, 0); err == nil {
		t.Errorf("expected error (hold) when the only route to 4.22 skips minor 4.21")
	}
}

// TestSelectNextStepVersionHonorsConfiguredMinimum verifies that the unpinned destination is never below
// the configured minimum (the rollout target, already floored by the SRE minimum): with reachable 4.22.8,
// 4.22.6 and 4.22.4 and a minimum of 4.22.8, an offset must not drop below 4.22.8.
func TestSelectNextStepVersionHonorsConfiguredMinimum(t *testing.T) {
	g := edgeGraph(
		[]string{"4.21.45", "4.22.4", "4.22.6", "4.22.8"},
		[][2]string{
			{"4.21.45", "4.22.4"},
			{"4.21.45", "4.22.6"},
			{"4.21.45", "4.22.8"},
		},
	)
	roundTripper := func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: jsonBody(g)}, nil
	}

	// Offset 1 would select 4.22.6 from the full reachable set, which is below the minimum 4.22.8; the
	// minimum filter collapses the set to {4.22.8}, so the single hop targets 4.22.8.
	step, err := SelectNextStepVersion(context.Background(), roundTripper, nil, "eus-4.22",
		mustParse(t, "4.21.45"), mustParse(t, "4.22.8"), false, 1)
	if err != nil {
		t.Fatalf("unexpected error selecting next step: %v", err)
	}
	if step.Version != "4.22.8" {
		t.Errorf("expected destination 4.22.8 (configured minimum), got %q", step.Version)
	}

	// No reachable 4.22 release satisfies a minimum of 4.22.10, so the upgrade holds.
	if _, err := SelectNextStepVersion(context.Background(), roundTripper, nil, "eus-4.22",
		mustParse(t, "4.21.45"), mustParse(t, "4.22.10"), false, 0); err == nil {
		t.Errorf("expected error (hold) when no reachable destination satisfies the minimum 4.22.10")
	}
}
