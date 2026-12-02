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

package alertepisodes

import (
	"cmp"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	configv1 "github.com/openshift/api/config/v1"
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

func TestPostUpgradeFindings(t *testing.T) {
	start := time.Date(2026, 11, 6, 22, 20, 38, 0, time.UTC)
	end := time.Date(2026, 11, 6, 22, 39, 21, 0, time.UTC)
	fired := time.Date(2026, 11, 6, 22, 33, 48, 732294900, time.UTC)
	afterCompletion := end.Add(2 * time.Hour)

	installation := hyperv1.ControlPlaneUpdateHistory{Version: "4.21.39", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start.Add(-72 * time.Hour)), CompletionTime: metav1.NewTime(start.Add(-48 * time.Hour))}
	upgrade := hyperv1.ControlPlaneUpdateHistory{Version: "4.21.40", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start), CompletionTime: metav1.NewTime(end)}
	partialUpgrade := upgrade
	partialUpgrade.State = configv1.PartialUpdate
	upgradeOfOneDay := upgrade
	upgradeOfOneDay.StartedTime = metav1.NewTime(end.Add(-24 * time.Hour))
	upgradeOverOneDay := upgrade
	upgradeOverOneDay.StartedTime = metav1.NewTime(end.Add(-24*time.Hour - time.Second))

	// The alert became pending five minutes before it fired and resolved 23.5 seconds after completion.
	notReady := episode{FiringAlert: coreapi.FiringAlert{AlertName: "KubePodNotReady", FiredAt: metav1.NewTime(fired)}, resolvedAt: end.Add(23516613900 * time.Nanosecond), activation: fired.Add(-5 * time.Minute), upgradeEligible: true}
	notReadyResolvedAtCompletion := notReady
	notReadyResolvedAtCompletion.resolvedAt = end
	notReadyWithUnknownActivation := notReady
	notReadyWithUnknownActivation.activation = time.Time{}
	notReadyPendingBeforeStart := notReady
	notReadyPendingBeforeStart.activation = start.Add(-time.Nanosecond)
	notReadyPendingAtStart := notReady
	notReadyPendingAtStart.activation = start
	notReadyOfGuest := notReady
	notReadyOfGuest.upgradeEligible = false
	notReadyBeforeUpgrade := episode{FiringAlert: coreapi.FiringAlert{AlertName: "KubePodNotReady", FiredAt: metav1.NewTime(start.Add(-10 * 24 * time.Hour))}, upgradeEligible: true}
	notReadyResolvedOneDayBeforeUpgrade := notReadyBeforeUpgrade
	notReadyResolvedOneDayBeforeUpgrade.resolvedAt = start.Add(-24 * time.Hour)

	reported := map[PostUpgradeFinding]struct{}{{Version: "4.21.40", AlertName: "KubePodNotReady"}: {}}
	nothing := map[PostUpgradeFinding]struct{}{}
	for _, tc := range []struct {
		name     string
		now      time.Time
		history  []hyperv1.ControlPlaneUpdateHistory
		episodes []episode
		want     map[PostUpgradeFinding]struct{}
	}{
		{
			name: "alert resolved after completion", now: afterCompletion,
			history: []hyperv1.ControlPlaneUpdateHistory{upgrade, installation}, episodes: []episode{notReady},
			want: reported,
		},
		{
			name: "alert resolved exactly at completion", now: afterCompletion,
			history: []hyperv1.ControlPlaneUpdateHistory{upgrade, installation}, episodes: []episode{notReadyResolvedAtCompletion},
			want: nothing,
		},
		{
			name: "rule already firing before the upgrade", now: afterCompletion,
			history: []hyperv1.ControlPlaneUpdateHistory{upgrade, installation}, episodes: []episode{notReady, notReadyBeforeUpgrade},
			want: nothing,
		},
		{
			name: "rule resolved exactly one day before the upgrade", now: afterCompletion,
			history: []hyperv1.ControlPlaneUpdateHistory{upgrade, installation}, episodes: []episode{notReady, notReadyResolvedOneDayBeforeUpgrade},
			want: reported,
		},
		{
			name: "unknown activation", now: afterCompletion,
			history: []hyperv1.ControlPlaneUpdateHistory{upgrade, installation}, episodes: []episode{notReadyWithUnknownActivation},
			want: nothing,
		},
		{
			name: "alert pending just before the upgrade started", now: afterCompletion,
			history: []hyperv1.ControlPlaneUpdateHistory{upgrade, installation}, episodes: []episode{notReadyPendingBeforeStart},
			want: nothing,
		},
		{
			name: "alert pending exactly when the upgrade started", now: afterCompletion,
			history: []hyperv1.ControlPlaneUpdateHistory{upgrade, installation}, episodes: []episode{notReadyPendingAtStart},
			want: reported,
		},
		{
			name: "alert about the guest cluster", now: afterCompletion,
			history: []hyperv1.ControlPlaneUpdateHistory{upgrade, installation}, episodes: []episode{notReadyOfGuest},
			want: nothing,
		},
		{
			name: "installation is not an upgrade", now: afterCompletion,
			history: []hyperv1.ControlPlaneUpdateHistory{upgrade}, episodes: []episode{notReady},
			want: nothing,
		},
		{
			name: "partial upgrade", now: afterCompletion,
			history: []hyperv1.ControlPlaneUpdateHistory{partialUpgrade, installation}, episodes: []episode{notReady},
			want: nothing,
		},
		{
			name: "upgrade that took exactly one day", now: afterCompletion,
			history: []hyperv1.ControlPlaneUpdateHistory{upgradeOfOneDay, installation}, episodes: []episode{notReady},
			want: reported,
		},
		{
			name: "upgrade that took over one day", now: afterCompletion,
			history: []hyperv1.ControlPlaneUpdateHistory{upgradeOverOneDay, installation}, episodes: []episode{notReady},
			want: nothing,
		},
		{
			name: "reporting window closed one day after completion", now: end.Add(24 * time.Hour),
			history: []hyperv1.ControlPlaneUpdateHistory{upgrade, installation}, episodes: []episode{notReady},
			want: nothing,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, postUpgradeFindings(tc.now, tc.history, tc.episodes))
		})
	}
}

func TestCachedReaderPostUpgradeFindings(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	completedUpgrades := []hyperv1.ControlPlaneUpdateHistory{
		{State: configv1.CompletedUpdate, Version: "4.21.40", StartedTime: metav1.NewTime(now.Add(-48 * time.Hour)), CompletionTime: metav1.NewTime(now.Add(-47 * time.Hour))},
		{State: configv1.CompletedUpdate, Version: "4.21.40", StartedTime: metav1.NewTime(now.Add(-4 * time.Hour)), CompletionTime: metav1.NewTime(now.Add(-3 * time.Hour))},
		{State: configv1.CompletedUpdate, Version: "4.21.40", StartedTime: metav1.NewTime(now.Add(-2 * time.Hour)), CompletionTime: metav1.NewTime(now.Add(-1 * time.Hour))},
	}
	twoVersions := []hyperv1.ControlPlaneUpdateHistory{
		{State: configv1.CompletedUpdate, Version: "4.21.39", StartedTime: metav1.NewTime(now.Add(-48 * time.Hour)), CompletionTime: metav1.NewTime(now.Add(-47 * time.Hour))},
		{State: configv1.CompletedUpdate, Version: "4.21.40", StartedTime: metav1.NewTime(now.Add(-4 * time.Hour)), CompletionTime: metav1.NewTime(now.Add(-3 * time.Hour))},
		{State: configv1.CompletedUpdate, Version: "4.21.41", StartedTime: metav1.NewTime(now.Add(-2 * time.Hour)), CompletionTime: metav1.NewTime(now.Add(-1 * time.Hour))},
	}
	partialSecondUpgrade := []hyperv1.ControlPlaneUpdateHistory{
		{State: configv1.CompletedUpdate, Version: "4.21.39", StartedTime: metav1.NewTime(now.Add(-48 * time.Hour)), CompletionTime: metav1.NewTime(now.Add(-47 * time.Hour))},
		{State: configv1.CompletedUpdate, Version: "4.21.40", StartedTime: metav1.NewTime(now.Add(-4 * time.Hour)), CompletionTime: metav1.NewTime(now.Add(-3 * time.Hour))},
		{State: configv1.PartialUpdate, Version: "4.21.41", StartedTime: metav1.NewTime(now.Add(-2 * time.Hour))},
	}
	notReady := episode{FiringAlert: coreapi.FiringAlert{FiredAt: metav1.NewTime(now.Add(-time.Minute)), AlertName: "KubePodNotReady"}, activation: now.Add(-5 * time.Minute), upgradeEligible: true}
	notReadyBetweenUpgrades := episode{FiringAlert: coreapi.FiringAlert{FiredAt: metav1.NewTime(now.Add(-150 * time.Minute)), AlertName: "KubePodNotReady"}, activation: now.Add(-155 * time.Minute), upgradeEligible: true}
	notReadyBeforeUpgrades := episode{FiringAlert: coreapi.FiringAlert{FiredAt: metav1.NewTime(now.Add(-10 * 24 * time.Hour)), AlertName: "KubePodNotReady"}, upgradeEligible: true}
	notReadyNamingThisHCP := notReady
	notReadyNamingThisHCP.owner = "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/customer"
	notReadyNamingAnotherHCP := notReady
	notReadyNamingAnotherHCP.owner = "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/other"
	notReadyBeforeUpgradesNamingAnotherHCP := notReadyBeforeUpgrades
	notReadyBeforeUpgradesNamingAnotherHCP.owner = "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/other"
	rolloutStuck := episode{FiringAlert: coreapi.FiringAlert{FiredAt: metav1.NewTime(now.Add(-time.Minute)), AlertName: "KubeDeploymentRolloutStuck"}, activation: now.Add(-5 * time.Minute), upgradeEligible: true, resolvedAt: now}
	for _, tc := range []struct {
		name         string
		location     string
		refreshedAt  time.Time
		history      *[]hyperv1.ControlPlaneUpdateHistory
		hosted       []episode
		controlPlane []episode
		named        []episode
		want         []PostUpgradeFinding
	}{
		{
			name: "one alert per source alert name", location: "eastus2", refreshedAt: now, history: &completedUpgrades,
			hosted: []episode{notReady, notReady}, controlPlane: []episode{notReady, rolloutStuck},
			want: []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubeDeploymentRolloutStuck"}, {Version: "4.21.40", AlertName: "KubePodNotReady"}},
		},
		{
			name: "baseline in one namespace covers the other", location: "eastus2", refreshedAt: now, history: &completedUpgrades,
			hosted: []episode{notReadyBeforeUpgrades}, controlPlane: []episode{notReady, rolloutStuck},
			want: []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubeDeploymentRolloutStuck"}},
		},
		{
			name: "alert naming the HCP without a namespace", location: "eastus2", refreshedAt: now, history: &completedUpgrades,
			named: []episode{notReadyNamingThisHCP},
			want:  []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubePodNotReady"}},
		},
		{
			name: "alert naming the HCP in its namespace", location: "eastus2", refreshedAt: now, history: &completedUpgrades,
			controlPlane: []episode{notReadyNamingThisHCP},
			want:         []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubePodNotReady"}},
		},
		{
			name: "alert naming another HCP in this namespace", location: "eastus2", refreshedAt: now, history: &completedUpgrades,
			controlPlane: []episode{notReadyNamingAnotherHCP},
			want:         []PostUpgradeFinding{},
		},
		{
			name: "baseline naming another HCP in this namespace does not count", location: "eastus2", refreshedAt: now, history: &completedUpgrades,
			controlPlane: []episode{notReadyBeforeUpgradesNamingAnotherHCP, notReady},
			want:         []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubePodNotReady"}},
		},
		{
			name: "alert after a second upgrade started belongs to the second", location: "eastus2", refreshedAt: now, history: &twoVersions,
			controlPlane: []episode{notReady},
			want:         []PostUpgradeFinding{{Version: "4.21.41", AlertName: "KubePodNotReady"}},
		},
		{
			name: "alert between two upgrades belongs to the first", location: "eastus2", refreshedAt: now, history: &twoVersions,
			controlPlane: []episode{notReadyBetweenUpgrades},
			want:         []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubePodNotReady"}},
		},
		{
			name: "alert after a partial second upgrade started is not reported", location: "eastus2", refreshedAt: now, history: &partialSecondUpgrade,
			controlPlane: []episode{notReady},
			want:         []PostUpgradeFinding{},
		},
		{
			name: "location is compared case-insensitively", location: "EastUS2", refreshedAt: now, history: &completedUpgrades,
			hosted: []episode{notReady, notReady}, controlPlane: []episode{notReady, rolloutStuck},
			want: []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubeDeploymentRolloutStuck"}, {Version: "4.21.40", AlertName: "KubePodNotReady"}},
		},
		{
			name: "reporting window closed as of the snapshot", location: "eastus2", refreshedAt: now.Add(24 * time.Hour), history: &completedUpgrades,
			hosted: []episode{notReady, notReady}, controlPlane: []episode{notReady, rolloutStuck},
			want: []PostUpgradeFinding{},
		},
		{
			name: "HCP in another region", location: "westus3", refreshedAt: now, history: &completedUpgrades,
			hosted: []episode{notReady, notReady}, controlPlane: []episode{notReady, rolloutStuck},
			want: nil,
		},
		{
			name: "no version history", location: "eastus2", refreshedAt: now, history: nil,
			hosted: []episode{notReady, notReady}, controlPlane: []episode{notReady, rolloutStuck},
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spc := &coreapi.ServiceProviderCluster{}
			var err error
			spc.ResourceID, err = azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/customer/serviceProviderClusters/default")
			require.NoError(t, err)
			spc.Status.HostedClusterNamespace = "hosted"
			spc.Status.ControlPlaneNamespace = "control-plane"
			spc.Status.ControlPlaneVersionHistory = tc.history
			cachedReader := &CachedReader{region: "eastus2"}
			cachedReader.episodes.Store(&snapshot{refreshedAt: tc.refreshedAt, byNamespace: map[string][]episode{"hosted": tc.hosted, "control-plane": tc.controlPlane}, byOwner: map[string][]episode{"/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/customer": tc.named}})

			got := cachedReader.PostUpgradeFindings(tc.location, spc)
			slices.SortFunc(got, func(a, b PostUpgradeFinding) int { return cmp.Compare(a.AlertName, b.AlertName) })
			require.Equal(t, tc.want, got)
		})
	}
}
