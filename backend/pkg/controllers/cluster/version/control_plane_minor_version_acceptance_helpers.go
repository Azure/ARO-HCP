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
	"fmt"
	"slices"

	"github.com/blang/semver/v4"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hsv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/internal/utils"
)

// validateControlPlaneMinorUpgrade rejects minor downgrades and multi-major jumps.
func validateControlPlaneMinorUpgrade(actual, desired semver.Version) error {
	// Compare release lines. Patch and prerelease identifiers do not affect
	// minor acceptance, including when a nightly build sorts below a stable release.
	actualMinor := semver.Version{Major: actual.Major, Minor: actual.Minor}
	desiredMinor := semver.Version{Major: desired.Major, Minor: desired.Minor}
	if desiredMinor.LT(actualMinor) {
		return utils.TrackError(fmt.Errorf("control plane major.minor downgrade is not supported: %s -> %s", actual, desired))
	}
	if desired.Major-actual.Major > 1 {
		return utils.TrackError(fmt.Errorf("only single major version upgrades are supported: %s -> %s", actual, desired))
	}
	return nil
}

type controlPlaneMinorUpgradeDecision struct {
	eligible      bool
	conditionType string
	reason        string
	message       string
}

// evaluateControlPlaneMinorUpgradeDecision gates a new accepted minor using observed HostedCluster
// conditions. A missing condition is an error rather than a pass, because
// accepting without an observation would submit an upgrade to a control plane
// whose readiness is unknown; the caller's error path retries until the mirror
// catches up. Blocking conditions are returned with their original reason and
// message so the operator sees the control plane's own diagnostic.
// ReconciliationActive takes precedence over the minor gate: a control plane
// that is not reconciling cannot act on any new target, minor or not.
func evaluateControlPlaneMinorUpgradeDecision(conditions []metav1.Condition) (controlPlaneMinorUpgradeDecision, error) {
	reconciliation := meta.FindStatusCondition(conditions, string(hsv1beta1.ReconciliationActive))
	if reconciliation == nil {
		return controlPlaneMinorUpgradeDecision{}, utils.TrackError(fmt.Errorf("HostedCluster has no %s condition", hsv1beta1.ReconciliationActive))
	}
	if reconciliation.Status != metav1.ConditionTrue {
		return controlPlaneMinorUpgradeDecision{conditionType: reconciliation.Type, reason: reconciliation.Reason, message: reconciliation.Message}, nil
	}
	upgradeable := meta.FindStatusCondition(conditions, string(hsv1beta1.ClusterVersionUpgradeable))
	if upgradeable == nil {
		return controlPlaneMinorUpgradeDecision{}, utils.TrackError(fmt.Errorf("HostedCluster has no %s condition", hsv1beta1.ClusterVersionUpgradeable))
	}
	// AdminAckRequired can proceed because applying the accepted release
	// sets the force-upgrade annotation for that payload.
	// UpdateInProgress and ClusterVersionUpdating describe an update already
	// underway. They do not indicate that the target itself is ineligible.
	// Unknown means the cluster-version operator has not reported a decision.
	if upgradeable.Status == metav1.ConditionFalse && !slices.Contains(
		[]string{"AdminAckRequired", "UpdateInProgress", "ClusterVersionUpdating"}, upgradeable.Reason,
	) {
		return controlPlaneMinorUpgradeDecision{conditionType: upgradeable.Type, reason: upgradeable.Reason, message: upgradeable.Message}, nil
	}
	return controlPlaneMinorUpgradeDecision{eligible: true}, nil
}
