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

// Package rollout implements the fleet control plane version rollout
// described in docs/controllers/fleet-control-plane-version-rollout-implementation-plan.md. It contains seven controllers:
//
//   - Best Version Selection (per rollout): computes Spec.BestExactVersion for a
//     y-stream channel from the upgrade graph and SRE minimum-version floor.
//   - Status Collector (per rollout): aggregates per-cluster progress into the
//     rollout Status count maps.
//   - Z-stream Progressive Desired Version Rollout (per rollout): advances eligible
//     clusters toward Spec.BestExactVersion using a canary then rolling strategy,
//     bounded by a failure budget.
//   - Forced Cluster Desired Version Assignment (per cluster): holds an
//     SRE-pinned cluster at its pinned exact version until the fleet best version
//     reaches the pin's release threshold. Also applies experimental exact
//     versions and Immediate z-stream updates independently of rollout gates.
//   - Rollout Seeding (per cluster): creates requested and pinned channel rollouts.
//   - Initial Normal Desired Version (per cluster): assigns initial versions and
//     backfills legacy desired-version timestamps.
//   - Minor Upgrade Normal Desired Version (per cluster): assigns the requested
//     minor's best version, while respecting forced overrides.
//
// Rollout counting and selection use pure functions. Controller persistence and
// forced assignment decisions are tested through the shared mock Cosmos database.
package rollout

import (
	"context"
	"math/rand"

	"github.com/blang/semver/v4"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

// BestVersionSelector returns the upgrade-graph-selected best exact version for a
// y-stream channel, already offset by the channel group's z-stream offset. It
// abstracts the OpenShift update service query so the Best Version Selection
// controller can be tested with a fake. Returning (nil, nil) means the graph has
// no suitable version yet.
type BestVersionSelector interface {
	BestExactVersionForChannel(ctx context.Context, yStreamChannel string) (*semver.Version, error)
}

// BridgeVersionSelector returns the next control plane release an EUS cluster must advance to while
// stepping toward its requested even minor. EUS channels publish only even minors (e.g. eus-4.22) but
// their graphs include the odd bridge minor (4.21), so a cluster walks 4.20 -> 4.21 -> 4.22 while
// staying on the eus channel group. Because the control plane can only upgrade to a direct successor of
// its current version, the selector returns the immediate next release (one graph edge), not the far
// target; the controller re-invokes it after each release completes. currentVersion is the control
// plane's current completed version, rolloutTarget is the version the cluster is advancing toward, and
// rolloutTargetIsPin marks rolloutTarget as an authoritative fleet pin that must be reached exactly
// (the upgrade is held rather than substituted when no path exists). Returning (nil, nil) means the
// channel group has no bridge stepping (any non-eus group), so callers fall back to the rollout best
// version.
type BridgeVersionSelector interface {
	NextStepVersionForChannel(ctx context.Context, yStreamChannel string, currentVersion, rolloutTarget semver.Version, rolloutTargetIsPin bool) (*semver.Version, error)
}

// ClusterSelector chooses which of the eligible clusters to advance in a canary
// or rolling step. Production uses RandomClusterSelector; tests inject a
// deterministic selector.
type ClusterSelector interface {
	Select(candidates []*coreapi.ServiceProviderCluster, n int) []*coreapi.ServiceProviderCluster
}

// RandomClusterSelector picks n candidates uniformly at random. "For now, this
// will be random. In the future, we can make criteria." (design doc).
type RandomClusterSelector struct{}

// Select returns up to n randomly chosen candidates.
func (RandomClusterSelector) Select(candidates []*coreapi.ServiceProviderCluster, n int) []*coreapi.ServiceProviderCluster {
	if n <= 0 || len(candidates) == 0 {
		return nil
	}
	if n >= len(candidates) {
		out := make([]*coreapi.ServiceProviderCluster, len(candidates))
		copy(out, candidates)
		return out
	}
	perm := rand.Perm(len(candidates))
	out := make([]*coreapi.ServiceProviderCluster, 0, n)
	for _, idx := range perm[:n] {
		out = append(out, candidates[idx])
	}
	return out
}
