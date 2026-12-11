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

package fleetapi

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

// ConditionTypeAlertSuppressionRendered reports whether the alert suppression
// controller has successfully rendered a suppression ended into actual state.
const ConditionTypeAlertSuppressionRendered = "Rendered"

// AlertRuleCatalogEntry is a document in the Fleet container recording one
// alert rule discovered on one of the region's Azure Monitor Workspaces. It
// is the known source of truth the Admin API validates
// operator-supplied suppressions against, so every suppression is scoped to a
// single known alert rule. The alert suppression controller is the sole
// writer of Status: it polls the Prometheus rule groups scoped to each
// configured workspace and renders the observed alert rules into these
// documents. The Admin API is the sole writer of Suppression: operators
// declare (and clear) the suppression desired state through it.
//
// The document is a child of the alert scope's resource path, named by the
// encoded alert rule name. The scope's name is the partition key of the
// entry — the root ancestor of its resource hierarchy, per the fleet
// container's top-level-name partitioning (see FleetPartitionKeyDeriver) —
// so everything belonging to one scope co-locates in a single partition.
// The pair (Status.Scope, Status.AlertRuleName) is the document's identity
// and the join key the controller and the Admin API share.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type AlertRuleCatalogEntry struct {
	coreapi.CosmosMetadata `json:"cosmosMetadata"`

	// Generation is bumped by every Admin API write of the Suppression
	// member (declare, re-declare, clear). The controller records the
	// generation it has acted on in Status.ObservedGeneration; the two
	// differing marks the entry as needing (re-)rendering.
	// Written by: Admin API PUT AlertRule (Suppress)
	Generation int64 `json:"generation"`

	// Suppression is the operator-declared desired state for suppressing
	// this alert rule's notifications, or nil when the rule is not
	// suppressed.
	//
	// +optional
	Suppression *AlertSuppressionSpec `json:"suppression,omitempty"`

	// Status contains the observed catalog entry content.
	Status AlertRuleCatalogEntryStatus `json:"status"`
}

// AlertRuleCatalogEntryStatus contains the decoded identity of a cataloged
// alert rule and the reconciliation state of its suppression. The pair
// (Scope, AlertRuleName) is the document's identity and the join key the
// controller and the Admin API share.
type AlertRuleCatalogEntryStatus struct {
	// Scope identifies the regional Azure Monitor Workspace the alert rule
	// was discovered in (e.g. "hcps" or "services"). Alert rules are
	// cataloged per scope because a suppression only silences alerts
	// evaluated by the workspace it is scoped to.
	// Written by: AlertSuppressionController
	Scope string `json:"scope"`

	// AlertRuleName is the fully qualified Azure Monitor alert rule name
	// (for example "<rule group>/<alert name>"); it may contain any number
	// of "/" separators. This is the value the AlertRuleName condition of a
	// rendered alert processing rule matches on.
	// Written by: AlertSuppressionController
	AlertRuleName string `json:"alertRuleName"`

	// ObservedGeneration is the entry Generation the controller has last
	// acted on (rendered or removed actual state for). It lags Generation
	// between an Admin API write and the next reconcile; the two differing
	// is the controller's work signal.
	// Written by: AlertSuppressionController
	ObservedGeneration int64 `json:"observedGeneration"`

	// RenderedAPRs is the inventory of alert processing rule names the
	// controller has rendered for this entry's current suppression. It is
	// informational: deletions are driven by the controller's Azure listing
	// of the entry's rules (keyed by their ownership tags), so shards that
	// were rendered but never recorded are still deleted.
	// Written by: AlertSuppressionController
	//
	// +optional
	RenderedAPRs []string `json:"renderedAPRs,omitempty"`

	// MissingSince is when the controller first observed the alert rule
	// absent from the region's Prometheus rule groups, or nil while it is
	// present. The entry — and the suppression declared on it — is retired
	// once the rule has been missing for the controller's retirement grace
	// period, so a deployment that briefly removes a rule does not destroy
	// its suppression.
	// Written by: AlertSuppressionController
	//
	// +optional
	MissingSince *metav1.Time `json:"missingSince,omitempty"`

	// Conditions tracks the reconciliation of the suppression into actual
	// state. Known condition types: "Rendered" — True while the controller
	// has rendered the suppression (whose window has not ended) into the
	// suppression mechanism.
	// Written by: AlertSuppressionController
	//
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// AlertSuppressionSpec contains the desired state of a suppression of one
// alert rule's notifications, carried on the alert rule's catalog entry. The
// Admin API is the sole writer of this section; the controller never
// modifies it (it deletes whole catalog entries when retiring alert rules
// missing upstream past the grace period, which retires the suppression
// with it).
type AlertSuppressionSpec struct {
	// Filters narrows the suppression to alerts whose alert context
	// contains one of these substrings (e.g. cluster IDs). An empty list
	// suppresses every instance of the named alert rule.
	// Written by: Admin API PUT AlertSuppressionRule
	//
	// +optional
	Filters []string `json:"filters,omitempty"`

	// Jira is the mandatory tracking reference for the follow-up work that
	// retires the suppression, keeping every suppression self-liquidating.
	// Written by: Admin API PUT AlertSuppressionRule
	Jira string `json:"jira"`

	// Reason is the operator-supplied justification for the suppression.
	// Written by: Admin API PUT AlertSuppressionRule
	Reason string `json:"reason"`

	// Start is the beginning of the suppression window (UTC).
	// Written by: Admin API PUT AlertSuppressionRule
	Start metav1.Time `json:"start"`

	// End is the end of the suppression window (UTC). Azure enforces the
	// window through the rendered rule's own schedule, and the controller
	// removes rendered rules once the window elapses.
	// Written by: Admin API PUT AlertSuppressionRule
	End metav1.Time `json:"end"`
}
