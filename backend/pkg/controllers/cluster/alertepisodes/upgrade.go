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
	"strings"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

const upgradeWindow = 24 * time.Hour

// PostUpgradeFinding identifies a workload alert rule that started firing during or after a
// completed control-plane upgrade and was not firing before it. It records that the two
// coincided, not that the upgrade caused the alert.
type PostUpgradeFinding struct {
	// Version is the exact version the control plane upgraded to.
	Version string
	// AlertName is the name of the alert rule.
	AlertName string
}

// PostUpgradeFindings returns the findings for the completed upgrades of one HCP whose reporting
// window is still open. Windows are evaluated as of the snapshot's refresh, so a failing refresh
// leaves the result unchanged. The episodes belong to the reader's region, so an HCP in another
// location has none. Call it only after HasSynced.
func (c *CachedReader) PostUpgradeFindings(location string, spc *coreapi.ServiceProviderCluster) []PostUpgradeFinding {
	if !strings.EqualFold(location, c.region) || spc.Status.ControlPlaneVersionHistory == nil {
		return nil
	}
	observed := c.episodes.Load()
	findings := postUpgradeFindings(observed.refreshedAt, *spc.Status.ControlPlaneVersionHistory, observed.episodesOf(spc))
	result := make([]PostUpgradeFinding, 0, len(findings))
	for finding := range findings {
		result = append(result, finding)
	}
	return result
}

func postUpgradeFindings(now time.Time, history []hyperv1.ControlPlaneUpdateHistory, episodes []episode) map[PostUpgradeFinding]struct{} {
	var firstCompletion time.Time
	for _, attempt := range history {
		if !completedAttempt(attempt) {
			continue
		}
		completion := attempt.CompletionTime.Time
		if firstCompletion.IsZero() || completion.Before(firstCompletion) {
			firstCompletion = completion
		}
	}
	findings := make(map[PostUpgradeFinding]struct{})
	for _, attempt := range history {
		start, end := attempt.StartedTime.Time, attempt.CompletionTime.Time
		if !completedAttempt(attempt) || !firstCompletion.Before(start) || end.Sub(start) > upgradeWindow || now.Before(end) || !now.Before(end.Add(upgradeWindow)) {
			continue
		}
		// An episode belongs to the latest attempt that started at or before its activation.
		var next time.Time
		for _, later := range history {
			if s := later.StartedTime.Time; s.After(start) && (next.IsZero() || s.Before(next)) {
				next = s
			}
		}
		collectNewAlerts(findings, attempt.Version, start, end, next, now, episodes)
	}
	return findings
}

func completedAttempt(attempt hyperv1.ControlPlaneUpdateHistory) bool {
	return attempt.State == configv1.CompletedUpdate && len(attempt.Version) > 0 && !attempt.StartedTime.IsZero() && !attempt.CompletionTime.IsZero() && !attempt.CompletionTime.Before(&attempt.StartedTime)
}

// Baseline and candidates share a rule. Different pods and namespaces of the same rule count.
func collectNewAlerts(findings map[PostUpgradeFinding]struct{}, version string, start, end, next, now time.Time, episodes []episode) {
	baseline := map[string]bool{}
	for _, e := range episodes {
		if e.upgradeEligible && e.FiredAt.Time.Before(start) && (e.resolvedAt.IsZero() || e.resolvedAt.After(start.Add(-upgradeWindow))) {
			baseline[e.AlertName] = true
		}
	}
	for _, e := range episodes {
		if !e.upgradeEligible || baseline[e.AlertName] || e.activation.IsZero() || e.activation.Before(start) || (!next.IsZero() && !e.activation.Before(next)) || e.FiredAt.After(now) {
			continue
		}
		if e.resolvedAt.IsZero() || e.resolvedAt.After(end) {
			findings[PostUpgradeFinding{Version: version, AlertName: e.AlertName}] = struct{}{}
		}
	}
}
