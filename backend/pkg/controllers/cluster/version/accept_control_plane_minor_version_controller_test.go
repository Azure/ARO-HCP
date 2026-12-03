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
	"encoding/json"
	"fmt"
	"testing"

	"github.com/blang/semver/v4"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	hsv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/fleetlistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
)

func TestAcceptControlPlaneMinorVersion(t *testing.T) {
	for _, tc := range []struct {
		name, accepted, desired, requested, want, wantError                                         string
		active                                                                                      []string
		observed, paused, blocked, recover, experimentalPin, conflict, nightly, missingRollout, eus bool
		fleetPin, best, clusterPin, clusterPinUntil                                                 string
		missingVersionID                                                                            bool
	}{
		{name: "missing requested version ID returns an error and preserves acceptance", accepted: "4.21", desired: "4.22.1", missingVersionID: true, want: "4.21", wantError: "requested control plane version ID is missing"},
		{name: "seed without HostedCluster or active history", desired: "4.22.1", want: "4.22"},
		{name: "existing cluster seeds desired minor despite mixed observed history", desired: "4.22.1", active: []string{"4.22.1", "4.21.8"}, want: "4.22"},
		{name: "same minor needs no observation", accepted: "4.22", desired: "4.22.1", want: "4.22"},
		{name: "eligible forward minor", accepted: "4.21", desired: "4.22.1", observed: true, want: "4.22"},
		{name: "blocked minor recovers", accepted: "4.21", desired: "4.22.1", observed: true, blocked: true, recover: true, want: "4.21"},
		{name: "cluster pin accepts without HostedCluster", accepted: "4.21", desired: "4.22.1", clusterPin: "4.22.1", want: "4.22"},
		{name: "stored cluster pin with expiry takes precedence over experimental request", accepted: "4.21", desired: "4.22.1", clusterPin: "4.22.2", clusterPinUntil: "4.22.3", experimentalPin: true, missingRollout: true, want: "4.22"},
		{name: "stale cluster pin falls through to blocking HostedCluster conditions", accepted: "4.21", desired: "4.21.8", requested: "4.22", clusterPin: "4.21.8", observed: true, blocked: true, want: "4.21"},
		{name: "stale cluster pin falls through to an active fleet pin for the requested minor", accepted: "4.21", desired: "4.21.8", requested: "4.22", clusterPin: "4.21.8", fleetPin: "4.22.1", best: "4.22.2", want: "4.22"},
		{name: "unpinned minor still waits for reconciliation", accepted: "4.21", desired: "4.22.1", observed: true, paused: true, want: "4.21"},
		{name: "matching active fleet pin accepts without HostedCluster", accepted: "4.21", desired: "4.22.1", fleetPin: "4.22.1", best: "4.22.2", want: "4.22"},
		{name: "expired fleet pin cannot bypass", accepted: "4.21", desired: "4.22.1", observed: true, blocked: true, fleetPin: "4.22.1", best: "4.22.3", want: "4.21"},
		{name: "active fleet pin authorizes the requested minor when the patch differs", accepted: "4.21", desired: "4.22.2", observed: true, blocked: true, fleetPin: "4.22.1", best: "4.22.2", want: "4.22"},
		{name: "requested minor selects fleet rollout before desired version catches up", accepted: "4.21", desired: "4.21.8", requested: "4.22", fleetPin: "4.22.1", best: "4.22.2", want: "4.22"},
		{name: "customer exact request does not inherit fleet override", accepted: "4.21", desired: "4.22.1", observed: true, blocked: true, experimentalPin: true, fleetPin: "4.22.1", best: "4.22.2", want: "4.21"},
		{name: "minor rollback returns an error even when pinned", accepted: "4.22", desired: "4.21.8", clusterPin: "4.21.8", want: "4.22", wantError: "major.minor downgrade is not supported"},
		{name: "required fleet rollout missing", accepted: "4.21", desired: "4.22.1", missingRollout: true, want: "4.21", wantError: "failed to get ControlPlaneVersionRollout"},
		{name: "nightly exact version evaluates conditions without fleet rollout", accepted: "4.21", desired: "4.22.0-0.nightly-2026-10-20", observed: true, nightly: true, experimentalPin: true, want: "4.22"},
		{name: "desired version changes before acceptance write", accepted: "4.21", desired: "4.22.1", observed: true, conflict: true, want: "4.21"},
		// EUS walks the bridge one minor at a time; acceptance must track the desired step so the
		// release-image controller (gated on acceptedMinor == desiredMinor) resolves each bridge image.
		{name: "eus accepts the intermediate bridge minor when the control plane is ready", eus: true, accepted: "4.20", desired: "4.21.45", requested: "4.22", observed: true, want: "4.21"},
		{name: "eus holds the intermediate bridge minor until the control plane is ready", eus: true, accepted: "4.20", desired: "4.21.45", requested: "4.22", observed: true, blocked: true, want: "4.20"},
		{name: "eus intermediate bridge step does not require a bridge rollout channel", eus: true, accepted: "4.20", desired: "4.21.45", requested: "4.22", observed: true, missingRollout: true, want: "4.21"},
		{name: "eus same-minor z step keeps the current accepted minor", eus: true, accepted: "4.20", desired: "4.20.49", requested: "4.22", observed: true, want: "4.20"},
		{name: "eus accepts the requested minor at the final bridge step", eus: true, accepted: "4.21", desired: "4.22.25", requested: "4.22", observed: true, want: "4.22"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := corecosmosstoragetesting.NewMockResourcesDBClient()
			key := controllerutils.HCPClusterKey{SubscriptionID: testSubscriptionID, ResourceGroupName: testResourceGroupName, HCPClusterName: testClusterName}
			clusterID := metadataapi.Must(coreapihelpers.ToClusterResourceID(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName))
			cluster := &coreapi.Cluster{
				CosmosMetadata:     coreapi.CosmosMetadata{ResourceID: clusterID},
				TrackedResource:    coreapi.TrackedResource{Resource: coreapi.NewResource(clusterID)},
				CustomerProperties: coreapi.ClusterCustomerProperties{Version: coreapi.VersionProfile{ChannelGroup: "stable"}},
			}
			if tc.nightly {
				cluster.CustomerProperties.Version.ChannelGroup = metadataapi.ChannelGroupNightly
			}
			if tc.eus {
				cluster.CustomerProperties.Version.ChannelGroup = metadataapi.ChannelGroupEus
			}
			desired := semver.MustParse(tc.desired)
			cluster.CustomerProperties.Version.ID = tc.requested
			if len(cluster.CustomerProperties.Version.ID) == 0 && !tc.missingVersionID {
				cluster.CustomerProperties.Version.ID = fmt.Sprintf("%d.%d", desired.Major, desired.Minor)
			}
			spc := &coreapi.ServiceProviderCluster{
				CosmosMetadata: coreapi.CosmosMetadata{
					ResourceID:   metadataapi.Must(azcorearm.ParseResourceID(coreapihelpers.ToServiceProviderClusterResourceIDString(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName))),
					PartitionKey: key.SubscriptionID,
				},
			}
			spc.Spec.ControlPlaneVersion.DesiredVersion = &desired
			if tc.accepted != "" {
				spc.Spec.ControlPlaneVersion.AcceptedMinorVersion = ptr.To(tc.accepted)
			}
			for _, active := range tc.active {
				spc.Status.ControlPlaneVersion.ActiveVersions = append(spc.Status.ControlPlaneVersion.ActiveVersions, coreapi.ServiceProviderClusterActiveVersion{Version: ptr.To(semver.MustParse(active))})
			}
			if len(tc.clusterPin) > 0 {
				spc.Spec.PinnedVersion.ExactVersion = ptr.To(semver.MustParse(tc.clusterPin))
				if len(tc.clusterPinUntil) > 0 {
					spc.Spec.PinnedVersion.UntilExactVersion = ptr.To(semver.MustParse(tc.clusterPinUntil))
				}
			}
			if tc.experimentalPin {
				cluster.ServiceProviderProperties.ExperimentalFeatures.ControlPlaneExactVersion = &desired
			}
			rollouts := &fleetlistertesting.SliceControlPlaneVersionRolloutLister{}
			if !tc.missingRollout && !tc.nightly {
				fleetRollout := &fleetapi.ControlPlaneVersionRollout{
					CosmosMetadata: coreapi.CosmosMetadata{ResourceID: metadataapi.Must(fleetapihelpers.ToControlPlaneVersionRolloutResourceID(cluster.CustomerProperties.Version.ChannelGroup + "-4.22"))},
				}
				if tc.fleetPin != "" {
					fleetRollout.Spec.PinnedVersion.ExactVersion = ptr.To(semver.MustParse(tc.fleetPin))
					fleetRollout.Spec.PinnedVersion.UntilExactVersion = ptr.To(semver.MustParse("4.22.2"))
					fleetRollout.Spec.BestExactVersion = ptr.To(semver.MustParse(tc.best))
				}
				rollouts.ControlPlaneVersionRollouts = append(rollouts.ControlPlaneVersionRollouts, fleetRollout)
			}
			reads := &kubeapplierlistertesting.SliceReadDesireLister{}
			if tc.observed {
				reads.Desires = []*kubeapplierapi.ReadDesire{acceptanceReadDesire(t, tc.paused, tc.blocked)}
			}
			crud := db.ServiceProviderClusters(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
			stored, err := crud.Create(ctx, spc, nil)
			require.NoError(t, err)
			spcLister := &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: []*coreapi.ServiceProviderCluster{stored}}
			syncer := &acceptControlPlaneMinorVersionSyncer{
				resourcesDBClient:            db,
				clusterLister:                &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}},
				serviceProviderClusterLister: spcLister,
				readDesireLister:             reads,
				rolloutLister:                rollouts,
			}
			if tc.conflict {
				newer := stored.DeepCopy()
				newer.Spec.ControlPlaneVersion.DesiredVersion = ptr.To(semver.MustParse("4.23.1"))
				_, err = crud.Replace(ctx, newer, nil)
				require.NoError(t, err)
			}
			err = syncer.SyncOnce(ctx, key)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
			current, err := crud.Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, err)
			require.Equal(t, tc.want, ptr.Deref(current.Spec.ControlPlaneVersion.AcceptedMinorVersion, ""))
			require.Nil(t, current.Spec.DesiredHostedCluster)
			if tc.conflict {
				require.Equal(t, "4.23.1", current.Spec.ControlPlaneVersion.DesiredVersion.String())
			}
			if tc.recover {
				spcLister.ServiceProviderClusters = []*coreapi.ServiceProviderCluster{current}
				reads.Desires = []*kubeapplierapi.ReadDesire{acceptanceReadDesire(t, false, false)}
				require.NoError(t, syncer.SyncOnce(ctx, key))
				current, err = crud.Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.NoError(t, err)
				require.Equal(t, "4.22", ptr.Deref(current.Spec.ControlPlaneVersion.AcceptedMinorVersion, ""))
			}
		})
	}
}

func acceptanceReadDesire(t *testing.T, paused, blocked bool) *kubeapplierapi.ReadDesire {
	t.Helper()
	reconciliation := metav1.Condition{Type: string(hsv1beta1.ReconciliationActive), Status: metav1.ConditionTrue}
	if paused {
		reconciliation.Status = metav1.ConditionFalse
		reconciliation.Reason = "Paused"
	}
	upgradeable := metav1.Condition{Type: string(hsv1beta1.ClusterVersionUpgradeable), Status: metav1.ConditionTrue}
	if blocked {
		upgradeable.Status = metav1.ConditionFalse
		upgradeable.Reason = "OperatorBlocked"
	}
	hc := &hsv1beta1.HostedCluster{Status: hsv1beta1.HostedClusterStatus{Conditions: []metav1.Condition{reconciliation, upgradeable}}}
	raw, err := json.Marshal(hc)
	require.NoError(t, err)
	return &kubeapplierapi.ReadDesire{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: hostedClusterReadDesireResourceID(t)},
		Status: kubeapplierapi.ReadDesireStatus{
			Conditions:  []metav1.Condition{{Type: kubeapplierapi.ConditionTypeSuccessful, Status: metav1.ConditionTrue}},
			KubeContent: &kruntime.RawExtension{Raw: raw},
		},
	}
}
