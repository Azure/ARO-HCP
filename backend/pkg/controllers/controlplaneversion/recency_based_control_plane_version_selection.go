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
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/blang/semver/v4"

	configv1 "github.com/openshift/api/config/v1"
)

// ARO-HCP specific user agent; put whatever you like in here to identify yourself.
var userAgent = "AROHCPFixme/0.1"

var (
	// ErrNoReleasesInChannel means the channel was reached but holds no releases for its minor.
	ErrNoReleasesInChannel = errors.New("no releases found in channel")
	// ErrInsufficientReleasesForOffset means the channel holds fewer releases than the requested offset.
	ErrInsufficientReleasesForOffset = errors.New("not enough releases in channel for requested offset")
)

// SelectControlPlaneVersion retrieves a release from a chosen
// OpenShift update service channel with a chosen offset.  For
// example, the most recent release in the fast-4.20 channel.  Or the
// penultimate release in the stable-4.22 channel.
func SelectControlPlaneVersion(ctx context.Context, roundTripper RoundTrip, updateService *url.URL, channel string, offset uint) (*configv1.Release, error) {
	// The channel's graph can include releases from earlier minors (e.g. a
	// stable-4.21 graph also lists 4.20.x nodes). Select the channel's own
	// major.minor so an offset never selects a release from an older minor.
	channelMinor, err := semver.ParseTolerant(channel[strings.LastIndex(channel, "-")+1:])
	if err != nil {
		return nil, fmt.Errorf("parse major.minor from channel %q: %w", channel, err)
	}
	return SelectControlPlaneVersionForMinor(ctx, roundTripper, updateService, channel, channelMinor, offset)
}

// SelectControlPlaneVersionForMinor retrieves a release whose major.minor matches targetMinor from the
// chosen channel's update graph, at the given offset from the tip of that minor. A channel's graph can
// include releases from other minors (for example the eus-4.22 graph lists the 4.20.z and 4.21.z bridge
// nodes), so this selects an intermediate minor while staying on the requested channel's upgrade path.
func SelectControlPlaneVersionForMinor(ctx context.Context, roundTripper RoundTrip, updateService *url.URL, channel string, targetMinor semver.Version, offset uint) (*configv1.Release, error) {
	releases, updateService, err := cincinnati(ctx, roundTripper, updateService, userAgent, channel)
	if err != nil {
		return nil, err
	}

	releases = filterReleasesToMinor(releases, targetMinor)

	if len(releases) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNoReleasesInChannel, updateService)
	}
	if int(offset) >= len(releases) {
		return nil, fmt.Errorf("%w: %d releases found in %s for the requested %d offset", ErrInsufficientReleasesForOffset, len(releases), updateService, offset)
	}
	return &releases[offset], nil
}

// SelectBridgeVersionForMinor selects a release in bridgeMinor from the channel's update graph that
// lies on a real upgrade path from currentVersion toward targetVersion's minor: it keeps only
// bridge-minor releases that are transitively reachable from currentVersion and that can transitively
// reach some release in targetVersion's minor, then returns the one at the given offset from the tip
// (offset 0 = most recent). Reachability is transitive rather than single-hop because the control
// plane walks the graph across intermediate z-streams (e.g. 4.20.48 -> 4.20.49 -> 4.21.45): a bridge
// need not share a direct edge with currentVersion, only a path. Unlike SelectControlPlaneVersionForMinor,
// which treats any bridge-minor node present in the graph as usable, this honors the graph's edges so
// the chosen bridge is actually traversable, rather than a same-minor release with no path onward.
func SelectBridgeVersionForMinor(ctx context.Context, roundTripper RoundTrip, updateService *url.URL, channel string, currentVersion, targetVersion, bridgeMinor semver.Version, offset uint) (*configv1.Release, error) {
	parsedGraph, updateService, err := cincinnatiRawGraph(ctx, roundTripper, updateService, userAgent, channel)
	if err != nil {
		return nil, err
	}

	releases := reachableBridgeReleases(parsedGraph, currentVersion, targetVersion, bridgeMinor)
	if len(releases) == 0 {
		return nil, fmt.Errorf("%w: no %d.%d release in %s is reachable from %s and reaches minor %d.%d", ErrNoReleasesInChannel, bridgeMinor.Major, bridgeMinor.Minor, updateService, currentVersion, targetVersion.Major, targetVersion.Minor)
	}
	if int(offset) >= len(releases) {
		return nil, fmt.Errorf("%w: %d reachable bridge releases found in %s for the requested %d offset", ErrInsufficientReleasesForOffset, len(releases), updateService, offset)
	}
	return &releases[offset], nil
}

// SelectNextStepVersion resolves the next control plane release to assign while advancing from
// currentVersion toward an EUS target, returning the immediate next release on a shortest upgrade path
// (one graph edge). The control plane can only upgrade to a direct successor of its current version, so
// a multi-minor EUS upgrade (e.g. 4.20.48 -> 4.20.49 -> 4.21.45 -> 4.22.25) is walked one edge per
// completed step. The final destination is resolved first:
//   - when targetIsPin is true, the destination is exactly targetVersion (an authoritative fleet pin);
//     if no path to it exists the upgrade is held (ErrNoReleasesInChannel), never substituted.
//   - otherwise the destination is the release in targetVersion's minor reachable from currentVersion,
//     chosen at offset from the tip (clamped to the newest reachable when fewer exist).
//
// It then returns the first hop toward that destination. When currentVersion already equals the
// destination the destination itself is returned.
func SelectNextStepVersion(ctx context.Context, roundTripper RoundTrip, updateService *url.URL, channel string, currentVersion, targetVersion semver.Version, targetIsPin bool, offset uint) (*configv1.Release, error) {
	parsedGraph, updateService, err := cincinnatiRawGraph(ctx, roundTripper, updateService, userAgent, channel)
	if err != nil {
		return nil, err
	}
	parsed := parseNodeVersions(parsedGraph)

	destination := targetVersion
	if !targetIsPin {
		targetMinor := semver.Version{Major: targetVersion.Major, Minor: targetVersion.Minor}
		// targetVersion is the rollout best, already floored by the SRE minimum in the best-version
		// controller, so it is the minimum acceptable destination. Keep only reachable releases at or
		// above it; an offset into the full set could otherwise pick an older release below the minimum,
		// and once desired reaches that minor the minor-upgrade controller stops correcting it.
		reachable := releasesAtLeast(reachableReleasesInMinor(parsedGraph, currentVersion, targetMinor), targetVersion)
		if len(reachable) == 0 {
			return nil, fmt.Errorf("%w: no %d.%d release in %s reachable from %s satisfies minimum %s", ErrNoReleasesInChannel, targetMinor.Major, targetMinor.Minor, updateService, currentVersion, targetVersion)
		}
		if int(offset) >= len(reachable) {
			offset = uint(len(reachable) - 1)
		}
		parsedDestination, parseErr := semver.ParseTolerant(reachable[offset].Version)
		if parseErr != nil {
			return nil, parseErr
		}
		destination = parsedDestination
	}

	hop := nextHopTowardTarget(parsedGraph, parsed, currentVersion, destination)
	if hop == nil {
		return nil, fmt.Errorf("%w: no upgrade path from %s to %s in %s", ErrNoReleasesInChannel, currentVersion, destination, updateService)
	}
	return hop, nil
}

// nextHopTowardTarget returns the release the control plane should advance to next to move from
// currentVersion toward targetVersion: the direct-edge successor of currentVersion that lies on a
// shortest path to targetVersion. Returns nil when targetVersion is unreachable from currentVersion or
// currentVersion is absent from the graph; returns targetVersion's release when they are equal.
func nextHopTowardTarget(parsedGraph graph, parsed []*semver.Version, currentVersion, targetVersion semver.Version) *configv1.Release {
	// currentVersion == targetVersion: already there, no hop needed.
	for i := range parsedGraph.Nodes {
		if parsed[i] != nil && parsed[i].EQ(currentVersion) && currentVersion.EQ(targetVersion) {
			return &configv1.Release{Version: parsedGraph.Nodes[i].Version, Image: parsedGraph.Nodes[i].Payload}
		}
	}
	adjacency := buildForwardAdjacency(parsedGraph, parsed)
	visited := make(map[int]bool)
	firstHop := make(map[int]int)
	var queue []int
	for i := range parsedGraph.Nodes {
		if parsed[i] != nil && parsed[i].EQ(currentVersion) && !visited[i] {
			visited[i] = true
			queue = append(queue, i)
		}
	}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, next := range adjacency[current] {
			if visited[next] {
				continue
			}
			visited[next] = true
			// The first hop to reach a start node's direct successor is that successor; deeper nodes
			// inherit the first hop of the predecessor that discovered them.
			if hop, ok := firstHop[current]; ok {
				firstHop[next] = hop
			} else {
				firstHop[next] = next
			}
			queue = append(queue, next)
		}
	}
	for i := range parsedGraph.Nodes {
		if parsed[i] != nil && parsed[i].EQ(targetVersion) {
			if hop, ok := firstHop[i]; ok {
				return &configv1.Release{Version: parsedGraph.Nodes[hop].Version, Image: parsedGraph.Nodes[hop].Payload}
			}
		}
	}
	return nil
}

// buildForwardAdjacency builds the forward adjacency list (node index -> successor indices) from the
// graph's edges, skipping malformed, out-of-range, or minor-skipping edges.
func buildForwardAdjacency(parsedGraph graph, parsed []*semver.Version) map[int][]int {
	adjacency := make(map[int][]int)
	for _, edge := range parsedGraph.Edges {
		if len(edge) != 2 {
			continue
		}
		from, to := edge[0], edge[1]
		if from < 0 || from >= len(parsed) || to < 0 || to >= len(parsed) {
			continue
		}
		if isMinorSkippingEdge(parsed[from], parsed[to]) {
			continue
		}
		adjacency[from] = append(adjacency[from], to)
	}
	return adjacency
}

// isMinorSkippingEdge reports whether an upgrade edge from->to advances more than one minor within the
// same major, skipping a control-plane minor (e.g. 4.20 -> 4.22 skipping 4.21). The control plane can
// only move one minor at a time, so such edges must never be traversed when computing reachability or
// the next step; honoring them would let a graph with both a stepwise path and a direct jump bypass the
// required bridge. Edges with an unparsed endpoint are left for the caller's existing handling.
func isMinorSkippingEdge(from, to *semver.Version) bool {
	if from == nil || to == nil {
		return false
	}
	return from.Major == to.Major && to.Minor > from.Minor+1
}

// parseNodeVersions parses every node's version, leaving a nil entry for versions that do not parse.
// The returned slice is index-aligned with parsedGraph.Nodes so edge indices can be resolved directly.
func parseNodeVersions(parsedGraph graph) []*semver.Version {
	parsed := make([]*semver.Version, len(parsedGraph.Nodes))
	for i := range parsedGraph.Nodes {
		if v, err := semver.ParseTolerant(parsedGraph.Nodes[i].Version); err == nil {
			parsed[i] = &v
		}
	}
	return parsed
}

// forwardReachable returns the node indices transitively reachable from any node whose version equals
// start, following edges in their natural direction. The start nodes themselves are included.
func forwardReachable(parsedGraph graph, parsed []*semver.Version, start semver.Version) map[int]bool {
	adjacency := buildForwardAdjacency(parsedGraph, parsed)
	visited := make(map[int]bool)
	var queue []int
	for i := range parsedGraph.Nodes {
		if parsed[i] != nil && parsed[i].EQ(start) && !visited[i] {
			visited[i] = true
			queue = append(queue, i)
		}
	}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, next := range adjacency[current] {
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}
	}
	return visited
}

// backwardReachableToMinor returns the node indices that can transitively reach some node whose
// major.minor equals minor, following edges in reverse.
func backwardReachableToMinor(parsedGraph graph, parsed []*semver.Version, minor semver.Version) map[int]bool {
	reverseAdjacency := make(map[int][]int)
	for _, edge := range parsedGraph.Edges {
		if len(edge) != 2 {
			continue
		}
		from, to := edge[0], edge[1]
		if from < 0 || from >= len(parsed) || to < 0 || to >= len(parsed) {
			continue
		}
		if isMinorSkippingEdge(parsed[from], parsed[to]) {
			continue
		}
		reverseAdjacency[to] = append(reverseAdjacency[to], from)
	}
	visited := make(map[int]bool)
	var queue []int
	for i := range parsedGraph.Nodes {
		if parsed[i] != nil && parsed[i].Major == minor.Major && parsed[i].Minor == minor.Minor && !visited[i] {
			visited[i] = true
			queue = append(queue, i)
		}
	}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, previous := range reverseAdjacency[current] {
			if !visited[previous] {
				visited[previous] = true
				queue = append(queue, previous)
			}
		}
	}
	return visited
}

// releasesForNodes collects the parsed bridge/target nodes whose indices satisfy keep, excluding
// currentVersion itself, sorted newest-first. Sorting reuses the versions parsed by the caller so
// selection never re-parses and cannot panic on a tolerant-only version string.
func releasesForNodes(parsedGraph graph, parsed []*semver.Version, minor, currentVersion semver.Version, keep func(i int) bool) []configv1.Release {
	type candidate struct {
		release configv1.Release
		version semver.Version
	}
	var candidates []candidate
	for i := range parsedGraph.Nodes {
		if parsed[i] == nil || parsed[i].Major != minor.Major || parsed[i].Minor != minor.Minor {
			continue
		}
		if parsed[i].EQ(currentVersion) || !keep(i) {
			continue
		}
		candidates = append(candidates, candidate{
			release: configv1.Release{Version: parsedGraph.Nodes[i].Version, Image: parsedGraph.Nodes[i].Payload},
			version: *parsed[i],
		})
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		return -a.version.Compare(b.version)
	})
	releases := make([]configv1.Release, 0, len(candidates))
	for _, candidate := range candidates {
		releases = append(releases, candidate.release)
	}
	return releases
}

// reachableBridgeReleases returns the bridgeMinor releases that are transitively reachable from
// currentVersion and that can transitively reach some release in targetVersion's minor, sorted
// newest-first. Edges reference node indices, so this works on the raw graph before any node sorting
// or filtering. Nodes whose version does not parse are ignored.
func reachableBridgeReleases(parsedGraph graph, currentVersion, targetVersion, bridgeMinor semver.Version) []configv1.Release {
	parsed := parseNodeVersions(parsedGraph)
	reachableFromCurrent := forwardReachable(parsedGraph, parsed, currentVersion)
	reachesTargetMinor := backwardReachableToMinor(parsedGraph, parsed, targetVersion)
	return releasesForNodes(parsedGraph, parsed, bridgeMinor, currentVersion, func(i int) bool {
		return reachableFromCurrent[i] && reachesTargetMinor[i]
	})
}

// reachableReleasesInMinor returns the releases whose major.minor equals targetMinor that are
// transitively reachable from currentVersion, sorted newest-first.
func reachableReleasesInMinor(parsedGraph graph, currentVersion, targetMinor semver.Version) []configv1.Release {
	parsed := parseNodeVersions(parsedGraph)
	reachableFromCurrent := forwardReachable(parsedGraph, parsed, currentVersion)
	return releasesForNodes(parsedGraph, parsed, targetMinor, currentVersion, func(i int) bool {
		return reachableFromCurrent[i]
	})
}

// releasesAtLeast returns only the releases whose version is greater than or equal to minimum,
// preserving input order. Releases whose version does not parse are skipped.
func releasesAtLeast(releases []configv1.Release, minimum semver.Version) []configv1.Release {
	matchingReleases := make([]configv1.Release, 0, len(releases))
	for _, release := range releases {
		releaseVersion, err := semver.ParseTolerant(release.Version)
		if err != nil {
			continue
		}
		if releaseVersion.GTE(minimum) {
			matchingReleases = append(matchingReleases, release)
		}
	}
	return matchingReleases
}

// filterReleasesToMinor returns only the releases whose major.minor matches targetMinor's major.minor.
// A channel's update graph can include releases from other minors (e.g. a stable-4.21 graph also lists
// 4.20.x nodes, and an eus-4.22 graph lists 4.20.z and 4.21.z bridge nodes); filtering keeps an offset
// from selecting a release from an unintended minor. Releases whose version does not parse are skipped.
func filterReleasesToMinor(releases []configv1.Release, targetMinor semver.Version) []configv1.Release {
	matchingReleases := make([]configv1.Release, 0, len(releases))
	for _, release := range releases {
		releaseVersion, err := semver.ParseTolerant(release.Version)
		if err != nil {
			continue
		}
		if releaseVersion.Major == targetMinor.Major && releaseVersion.Minor == targetMinor.Minor {
			matchingReleases = append(matchingReleases, release)
		}
	}
	return matchingReleases
}
