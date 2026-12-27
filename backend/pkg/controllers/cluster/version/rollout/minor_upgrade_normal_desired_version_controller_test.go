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
	"testing"
	"time"

	"github.com/blang/semver/v4"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
)

func TestMinorUpgradeNormalDesiredVersionNeedsWork(t *testing.T) {
	for _, tc := range []struct {
		requested, desired string
		want               bool
	}{
		{"4.22", "4.21.6", true},
		{"4.22.1", "4.21.6", true},
		{"4.21.9", "4.21.6", false},
		{"4.21", "4.21.6", false},
		{"5.21", "4.21.6", true},
		{"4.20", "4.21.6", true},
		{"invalid", "4.21.6", false},
		{"4.22", "", false},
	} {
		t.Run(tc.requested+"/"+tc.desired, func(t *testing.T) {
			serviceProviderCluster := newTestServiceProviderCluster("c1", nil, nil, nil)
			if tc.desired != "" {
				serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion = v(tc.desired)
			}
			syncer := &minorUpgradeNormalClusterDesiredVersionSyncer{}
			require.Equal(t, tc.want, syncer.NeedsWork(newTestCluster("c1", "stable", tc.requested), serviceProviderCluster))
		})
	}
}

// fakeBridgeVersionSelector is a test BridgeVersionSelector returning a fixed next-step result and
// recording whether the caller marked the rollout target as an authoritative pin.
type fakeBridgeVersionSelector struct {
	version  *semver.Version
	err      error
	calls    int
	gotIsPin bool
}

func (f *fakeBridgeVersionSelector) NextStepVersionForChannel(_ context.Context, _ string, _, _ semver.Version, isPin bool) (*semver.Version, error) {
	f.calls++
	f.gotIsPin = isPin
	return f.version, f.err
}

func TestMinorUpgradeNormalDesiredVersionEUSStepwise(t *testing.T) {
	for _, tc := range []struct {
		name          string
		channelGroup  string
		requested     string
		desired       string
		active        []coreapi.ServiceProviderClusterActiveVersion
		nextVersion   *semver.Version
		nextErr       bool
		rolloutPin    string
		sameMinorBest string
		sameMinorPin  string
		want          string
		errorContains string
		wantCalls     int
		wantIsPin     bool
		wantNoRewrite bool
	}{
		{name: "eus first step returns next edge", channelGroup: "eus", requested: "4.22", desired: "4.20.48", active: []coreapi.ServiceProviderClusterActiveVersion{completed("4.20.48")}, nextVersion: v("4.20.49"), want: "4.20.49", wantCalls: 1},
		{name: "eus advances one edge after step completes", channelGroup: "eus", requested: "4.22", desired: "4.20.49", active: []coreapi.ServiceProviderClusterActiveVersion{completed("4.20.49"), completed("4.20.48")}, nextVersion: v("4.21.45"), want: "4.21.45", wantCalls: 1},
		{name: "eus final step into requested minor", channelGroup: "eus", requested: "4.22", desired: "4.21.45", active: []coreapi.ServiceProviderClusterActiveVersion{completed("4.21.45"), completed("4.20.49")}, nextVersion: v("4.22.25"), want: "4.22.25", wantCalls: 1},
		{name: "eus step in progress reuses assignment without reselecting", channelGroup: "eus", requested: "4.22", desired: "4.21.45", active: []coreapi.ServiceProviderClusterActiveVersion{partial("4.21.45"), completed("4.20.49")}, nextVersion: v("4.21.6"), want: "4.21.45", wantCalls: 0, wantNoRewrite: true},
		{name: "eus authoritative rollout pin is marked to the selector", channelGroup: "eus", requested: "4.22", desired: "4.20.48", active: []coreapi.ServiceProviderClusterActiveVersion{completed("4.20.48")}, rolloutPin: "4.22.24", nextVersion: v("4.20.49"), want: "4.20.49", wantCalls: 1, wantIsPin: true},
		{name: "eus no active version yet holds desired", channelGroup: "eus", requested: "4.22", desired: "4.20.48", active: nil, nextVersion: v("4.20.49"), want: "4.20.48", wantCalls: 0, wantNoRewrite: true},
		{name: "eus next-step selection error propagates", channelGroup: "eus", requested: "4.22", desired: "4.20.48", active: []coreapi.ServiceProviderClusterActiveVersion{completed("4.20.48")}, nextErr: true, want: "4.20.48", errorContains: "failed to select next eus step", wantCalls: 1},
		{name: "eus nil next-step holds desired without skipping", channelGroup: "eus", requested: "4.22", desired: "4.20.48", active: []coreapi.ServiceProviderClusterActiveVersion{completed("4.20.48")}, nextVersion: nil, want: "4.20.48", wantCalls: 1, wantNoRewrite: true},
		{name: "non-eus two-minor skip ignores stepping", channelGroup: "stable", requested: "4.22", desired: "4.20.48", active: []coreapi.ServiceProviderClusterActiveVersion{completed("4.20.48")}, nextVersion: v("4.21.6"), want: "4.22.8", wantCalls: 0},
		// Regression: an exact-version pin was removed from an EUS cluster running an out-of-band build
		// (a prerelease assembly release absent from Cincinnati). Requesting 4.22 must first transition the
		// control plane to a recognized same-minor release (eus-4.20 best 4.20.49) before walking the
		// graph, so the graph selector is not queried with an unrecognized start node.
		{name: "eus out-of-band build transitions to recognized same-minor release", channelGroup: "eus", requested: "4.22", desired: "4.20.48-assembly.art2026120101", active: []coreapi.ServiceProviderClusterActiveVersion{completed("4.20.48-assembly.art2026120101")}, sameMinorBest: "4.20.49", nextVersion: v("4.21.45"), want: "4.20.49", wantCalls: 0},
		// Regression (comment 2): the source same-minor channel still has an active out-of-band pin equal to
		// the build the cluster is trying to leave. effectiveExactVersion would hand that same build back and
		// stall; the transition must skip the out-of-band pin and use the recognized graph best (4.20.49).
		{name: "eus out-of-band build ignores out-of-band same-minor pin and uses recognized best", channelGroup: "eus", requested: "4.22", desired: "4.20.48-assembly.art2026120101", active: []coreapi.ServiceProviderClusterActiveVersion{completed("4.20.48-assembly.art2026120101")}, sameMinorBest: "4.20.49", sameMinorPin: "4.20.48-assembly.art2026120101", nextVersion: v("4.21.45"), want: "4.20.49", wantCalls: 0},
		// Regression (comment 3): an out-of-band channel pin (absent from Cincinnati) cannot be a graph
		// destination. The bridge is planned toward the recognized graph best (4.22.8), so the selector is
		// called with isPin=false; the exact out-of-band pin is handed off once the control plane reaches the
		// requested minor.
		{name: "eus out-of-band rollout pin plans bridge toward recognized best", channelGroup: "eus", requested: "4.22", desired: "4.20.48", active: []coreapi.ServiceProviderClusterActiveVersion{completed("4.20.48")}, rolloutPin: "4.22.24-assembly.art2026120101", nextVersion: v("4.20.49"), want: "4.20.49", wantCalls: 1, wantIsPin: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
			oldTransition := metav1.Time{Time: now.Add(-time.Hour)}
			serviceProviderCluster := newTestServiceProviderCluster("c1", v(tc.desired), tc.active, nil)
			serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersionLastTransitionTime = &oldTransition
			cluster := newTestCluster("c1", tc.channelGroup, tc.requested)
			db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
			require.NoError(t, err)
			yStreamChannel := tc.channelGroup + "-4.22"
			rollout := newTestRollout(yStreamChannel, v("4.22.8"), fleetapi.ControlPlaneVersionRolloutStatus{})
			if tc.rolloutPin != "" {
				rollout.Spec.PinnedVersion.ExactVersion = v(tc.rolloutPin)
			}
			rollouts := []*fleetapi.ControlPlaneVersionRollout{rollout}
			if tc.sameMinorBest != "" {
				sameMinorRollout := newTestRollout(tc.channelGroup+"-4.20", v(tc.sameMinorBest), fleetapi.ControlPlaneVersionRolloutStatus{})
				if tc.sameMinorPin != "" {
					sameMinorRollout.Spec.PinnedVersion.ExactVersion = v(tc.sameMinorPin)
				}
				rollouts = append(rollouts, sameMinorRollout)
			}
			_, rolloutLister := newTestRolloutStore(t, rollouts...)
			fake := &fakeBridgeVersionSelector{version: tc.nextVersion}
			if tc.nextErr {
				fake.err = context.DeadlineExceeded
			}
			syncer := &minorUpgradeNormalClusterDesiredVersionSyncer{
				clock: clocktesting.NewFakeClock(now), resourcesDBClient: db, rolloutLister: rolloutLister,
				enqueueAfter:                  &initialVersionRetryQueue{},
				bridgeSelector:                fake,
				clusterLister:                 &corelistertesting.DBClusterLister{ResourcesDBClient: db},
				nodePoolLister:                &corelistertesting.DBNodePoolLister{ResourcesDBClient: db},
				serviceProviderNodePoolLister: &corelistertesting.DBServiceProviderNodePoolLister{ResourcesDBClient: db},
				serviceProviderClusterLister:  &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: db},
			}
			key := controllerutils.HCPClusterKey{SubscriptionID: testSubscriptionID, ResourceGroupName: testResourceGroupName, HCPClusterName: "c1"}
			if tc.errorContains != "" {
				require.ErrorContains(t, syncer.SyncOnce(ctx, key), tc.errorContains)
			} else {
				require.NoError(t, syncer.SyncOnce(ctx, key))
			}
			require.Equal(t, tc.wantCalls, fake.calls)
			if tc.wantCalls > 0 {
				require.Equal(t, tc.wantIsPin, fake.gotIsPin)
			}
			current, err := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, "c1").Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, err)
			require.NotNil(t, current.Spec.ControlPlaneVersion.DesiredVersion)
			require.Equal(t, tc.want, current.Spec.ControlPlaneVersion.DesiredVersion.String())
			if tc.errorContains == "" {
				require.NotNil(t, current.Spec.ControlPlaneVersion.DesiredVersionLastTransitionTime)
				if tc.wantNoRewrite {
					require.True(t, oldTransition.Time.Equal(current.Spec.ControlPlaneVersion.DesiredVersionLastTransitionTime.Time), "expected desired version to be held without a rewrite")
				} else {
					require.True(t, now.Equal(current.Spec.ControlPlaneVersion.DesiredVersionLastTransitionTime.Time), "expected the desired version change to stamp the transition time")
				}
			}
		})
	}
}

func TestMinorUpgradeNormalDesiredVersion(t *testing.T) {
	for _, tc := range []struct {
		name, requested, desired, want                        string
		missingRollout, missingBest, concurrent, retry        bool
		pinned, experimental                                  bool
		nodePoolVersion, activeNodePoolVersion, errorContains string
		deletingNodePool, missingNodePoolState                bool
	}{
		{name: "select requested minor best despite rollout failure", requested: "4.22", desired: "4.21.6", want: "4.22.8"},
		{name: "node pool at N-2 permits upgrade", requested: "4.22", desired: "4.21.6", want: "4.22.8", nodePoolVersion: "4.20.9", activeNodePoolVersion: "4.20.9"},
		{name: "requested node pool version blocks upgrade", requested: "4.22", desired: "4.21.6", want: "4.21.6", nodePoolVersion: "4.19.9", activeNodePoolVersion: "4.20.9", errorContains: "more than two minor versions ahead"},
		{name: "observed node pool version blocks upgrade", requested: "4.22", desired: "4.21.6", want: "4.21.6", nodePoolVersion: "4.20.9", activeNodePoolVersion: "4.19.9", errorContains: "more than two minor versions ahead"},
		{name: "deleting node pool still blocks upgrade", requested: "4.22", desired: "4.21.6", want: "4.21.6", nodePoolVersion: "4.19.9", activeNodePoolVersion: "4.19.9", deletingNodePool: true, errorContains: "more than two minor versions ahead"},
		{name: "missing node pool state blocks upgrade", requested: "4.22", desired: "4.21.6", want: "4.21.6", nodePoolVersion: "4.20.9", missingNodePoolState: true, errorContains: "failed to get service provider state"},
		{name: "requested patch selects channel best", requested: "4.22.1", desired: "4.21.6", want: "4.22.8"},
		{name: "same minor unchanged", requested: "4.21.9", desired: "4.21.6", want: "4.21.6"},
		{name: "missing desired belongs to initial controller", requested: "4.22"},
		{name: "invalid requested unchanged", requested: "invalid", desired: "4.21.6", want: "4.21.6"},
		{name: "wait for rollout", requested: "4.22", desired: "4.21.6", want: "4.21.6", missingRollout: true, retry: true},
		{name: "wait for best", requested: "4.22", desired: "4.21.6", want: "4.21.6", missingBest: true, retry: true},
		{name: "preserve concurrent assignment", requested: "4.22", desired: "4.21.6", want: "4.22.9", concurrent: true},
		{name: "pinned minor belongs to forced controller", requested: "4.22", desired: "4.21.6", want: "4.21.6", pinned: true},
		{name: "experimental minor belongs to forced controller", requested: "4.22", desired: "4.21.6", want: "4.21.6", experimental: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
			serviceProviderCluster := newTestServiceProviderCluster("c1", nil, nil, nil)
			if tc.desired != "" {
				serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion = v(tc.desired)
			}
			if tc.pinned {
				serviceProviderCluster.Spec.PinnedVersion.ExactVersion = v("4.21.6")
			}
			cluster := newTestCluster("c1", "fast", tc.requested)
			if tc.experimental {
				cluster.ServiceProviderProperties.ExperimentalFeatures.ControlPlaneExactVersion = v("4.21.6")
			}
			resources := []any{cluster, serviceProviderCluster}
			if tc.nodePoolVersion != "" {
				id, err := coreapihelpers.ToNodePoolResourceID(testSubscriptionID, testResourceGroupName, "c1", "workers")
				require.NoError(t, err)
				nodePool := coreapi.NewDefaultNodePool(id, "eastus")
				nodePool.CosmosMetadata = coreapi.CosmosMetadata{ResourceID: id, PartitionKey: testSubscriptionID}
				nodePool.Properties.Version.ID = tc.nodePoolVersion
				if tc.deletingNodePool {
					deletionTime := metav1.NewTime(now)
					nodePool.ServiceProviderProperties.DeletionTimestamp = &deletionTime
				}
				resources = append(resources, nodePool)
				if !tc.missingNodePoolState {
					providerID, err := azcorearm.ParseResourceID(coreapihelpers.ToServiceProviderNodePoolResourceIDString(testSubscriptionID, testResourceGroupName, "c1", "workers"))
					require.NoError(t, err)
					provider := &coreapi.ServiceProviderNodePool{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: providerID, PartitionKey: testSubscriptionID}}
					provider.Status.NodePoolVersion.ActiveVersions = []coreapi.ServiceProviderNodePoolActiveVersion{{Version: v(tc.activeNodePoolVersion)}}
					resources = append(resources, provider)
				}
			}
			db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, resources)
			require.NoError(t, err)
			rollout := newTestRollout("fast-4.22", v("4.22.8"), fleetapi.ControlPlaneVersionRolloutStatus{
				FailedClusterCountByDesiredExactVersion: map[string]int64{"4.22.8": 100},
				Conditions:                              []metav1.Condition{{Type: ConditionDegraded, Status: metav1.ConditionTrue, Reason: "Failure", Message: "existing condition"}},
			})
			if tc.missingBest {
				rollout.Spec.BestExactVersion = nil
			}
			rollouts := []*fleetapi.ControlPlaneVersionRollout{rollout, newTestRollout("stable-4.22", v("4.22.5"), fleetapi.ControlPlaneVersionRolloutStatus{})}
			if tc.missingRollout {
				rollouts = rollouts[1:]
			}
			fleet, rolloutLister := newTestRolloutStore(t, rollouts...)
			beforeRollout, _ := fleet.ControlPlaneVersionRollouts().Get(ctx, "fast-4.22")
			retryQueue := &initialVersionRetryQueue{}
			syncer := &minorUpgradeNormalClusterDesiredVersionSyncer{
				clock: clocktesting.NewFakeClock(now), resourcesDBClient: db, rolloutLister: rolloutLister, enqueueAfter: retryQueue,
				clusterLister:                 &corelistertesting.DBClusterLister{ResourcesDBClient: db},
				nodePoolLister:                &corelistertesting.DBNodePoolLister{ResourcesDBClient: db},
				serviceProviderNodePoolLister: &corelistertesting.DBServiceProviderNodePoolLister{ResourcesDBClient: db},
				serviceProviderClusterLister:  &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: db},
			}
			crud := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, "c1")
			before, err := crud.Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, err)
			if tc.concurrent {
				syncer.serviceProviderClusterLister = &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: []*coreapi.ServiceProviderCluster{before}}
				updated := before.DeepCopy()
				setDesiredVersion(updated, v("4.22.9"), metav1.Time{Time: now})
				before, err = crud.Replace(ctx, updated, nil)
				require.NoError(t, err)
			}
			key := controllerutils.HCPClusterKey{SubscriptionID: testSubscriptionID, ResourceGroupName: testResourceGroupName, HCPClusterName: "c1"}
			if tc.errorContains != "" {
				require.ErrorContains(t, syncer.SyncOnce(ctx, key), tc.errorContains)
			} else if tc.requested == "invalid" {
				require.ErrorContains(t, syncer.SyncOnce(ctx, key), "cannot determine requested channel")
			} else {
				require.NoError(t, syncer.SyncOnce(ctx, key))
			}
			if tc.retry {
				require.Equal(t, []any{key}, retryQueue.keys)
				require.Equal(t, []time.Duration{10 * time.Second}, retryQueue.delays)
			} else {
				require.Empty(t, retryQueue.keys)
			}
			current, err := crud.Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, err)
			if tc.want == "" {
				require.Nil(t, current.Spec.ControlPlaneVersion.DesiredVersion)
			} else {
				require.NotNil(t, current.Spec.ControlPlaneVersion.DesiredVersion)
				require.Equal(t, tc.want, current.Spec.ControlPlaneVersion.DesiredVersion.String())
			}
			if tc.want == tc.desired || tc.concurrent {
				require.Equal(t, before, current)
			} else {
				require.NotNil(t, current.Spec.ControlPlaneVersion.DesiredVersionLastTransitionTime)
				require.True(t, now.Equal(current.Spec.ControlPlaneVersion.DesiredVersionLastTransitionTime.Time))
			}
			if tc.errorContains != "" {
				require.ErrorContains(t, syncer.SyncOnce(ctx, key), tc.errorContains)
			} else if tc.requested == "invalid" {
				require.ErrorContains(t, syncer.SyncOnce(ctx, key), "cannot determine requested channel")
			} else {
				require.NoError(t, syncer.SyncOnce(ctx, key))
			}
			afterSecondSync, err := crud.Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, err)
			require.Equal(t, current, afterSecondSync)
			if !tc.missingRollout {
				afterRollout, err := fleet.ControlPlaneVersionRollouts().Get(ctx, "fast-4.22")
				require.NoError(t, err)
				require.Equal(t, beforeRollout, afterRollout, "minor upgrade must not write rollout conditions")
			}
		})
	}
}
