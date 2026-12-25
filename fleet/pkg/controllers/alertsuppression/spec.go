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

// Package alertsuppression implements the alert suppression controller: a
// leader-elected controller in the fleet controller-manager that renders
// operator-declared alert suppression desired state (the Suppression member
// of AlertRuleCatalogEntry documents in the regional CosmosDB, written by
// the Admin API) into actual state — Azure alert processing rules that
// remove action groups for matching alerts, so ICM notifications are
// withheld while the underlying alerts keep firing and stay visible in
// Azure Monitor.
//
// Every poll interval the controller runs one reconcile pass on a single
// worker. The pass lists three things — the region's Prometheus rule
// groups, each scope's alert rule catalog, and the rendered alert
// processing rules — and converges by comparing them in memory, writing
// only what changed: it catalogs newly listed alert rules, retires the
// entries of rules missing upstream for longer than the retirement grace
// period (deleting the rendered actual state first, then the entry with
// the suppression declared on it), renders every entry's declared
// suppression (re-rendering drifted rules, deleting those of cleared or
// ended suppressions), and deletes orphaned rendered rules. A steady-state
// pass therefore costs three listings and no per-item reads.
//
// A suppression is rendered as soon as it is declared, whether or not its
// window has opened: the rendered rules carry the window as their own
// schedule, so Azure enforces both bounds and window transitions need no
// reconcile.
package alertsuppression

import (
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
)

const (
	// Mechanism identifies the suppression mechanism the controller renders
	// into. The mechanism is an implementation detail hidden from operators;
	// Azure alert processing rules ("apr") is the chosen mechanism.
	Mechanism = "apr"

	// maxFilterValuesPerCondition is the Azure alert processing rule limit on
	// the number of OR'd values in a single condition. The desired state's
	// filter list is unbounded; the controller shards it across multiple
	// rules (this many filters per rule) so operators are not constrained by
	// the per-rule limit.
	maxFilterValuesPerCondition = 5

	// monitorConditionFired restricts suppression to firing alerts so
	// resolution notifications still flow (allowing ICM tickets to
	// auto-mitigate).
	monitorConditionFired = "Fired"

	alertProcessingRuleLocation = "Global"

	// maxAPRNameLength bounds the generated alert processing rule names.
	// Azure caps them at 128 characters
	maxAPRNameLength = 128

	// scheduleTimeFormat is the ISO-8601 date-time format (no timezone
	// suffix) the alert processing rule schedule accepts. Times are UTC.
	scheduleTimeFormat = "2006-01-02T15:04:05"
)

// Tags carried by every alert processing rule the controller renders.
const (
	purposeTagKey   = "aroHCPPurpose"
	purposeTagValue = "fleet-alertsuppression-controller"
	scopeTagKey     = "fleet-alertsuppression-scope"
	alertRuleTagKey = "fleet-alertsuppression-alertRuleName"
	jiraTagKey      = "fleet-alertsuppression-jira"
)

func WindowEnded(now, end time.Time) bool {
	return !now.Before(end)
}

// ShardFilters shards values into groups of at most
// maxFilterValuesPerCondition elements.
func ShardFilters(filters []string) [][]string {
	if len(filters) == 0 {
		return nil
	}
	size := maxFilterValuesPerCondition
	shards := make([][]string, 0, (len(filters)+size-1)/size)
	for len(filters) > 0 {
		n := min(len(filters), size)
		shard := make([]string, n)
		copy(shard, filters[:n])
		shards = append(shards, shard)
		filters = filters[n:]
	}
	return shards
}

// APRResourceName computes the deterministic name of the shard'th alert
// processing rule rendered for a (scope, alertRuleName) pair:
//
//	<kubepodnotready>-<a1b2c3d4>-<hcps>-<0>
func APRResourceName(scope, alertRuleName string, shard int) string {
	// The slug is the last "/"-separated segment of the alert rule name, or
	// the whole name when it contains no separator.
	alert := alertRuleName[strings.LastIndex(alertRuleName, "/")+1:]
	slug := truncate(strings.ToLower(alert), maxAPRNameLength-32)
	return fmt.Sprintf("%s-%s-%s-%d", slug, documentNameHash(scope, alertRuleName), truncate(strings.ToLower(scope), 12), shard)
}

func documentNameHash(scope, alertRuleName string) string {
	h := fnv.New32a()
	fmt.Fprintf(h, "%s~%s", strings.ToLower(scope), strings.ToLower(alertRuleName))
	return fmt.Sprintf("%08x", h.Sum32())
}

func FormatScheduleTime(t time.Time) string {
	return t.UTC().Format(scheduleTimeFormat)
}

// DesiredAPRRules computes the complete set of alert processing rules the
// controller renders for a suppression.
func DesiredAPRRules(scope, alertRuleName string, spec *fleetapi.AlertSuppressionSpec, amwResourceID string) map[string]armalertprocessingrules.AlertProcessingRule {
	shards := ShardFilters(spec.Filters)
	if len(shards) == 0 {
		shards = [][]string{nil}
	}

	rules := make(map[string]armalertprocessingrules.AlertProcessingRule, len(shards))
	for i, shardFilters := range shards {
		rule := RenderAlertProcessingRule(scope, alertRuleName, spec, amwResourceID, shardFilters, i)
		rules[*rule.Name] = rule
	}
	return rules
}

// RenderAlertProcessingRule renders one shard of a suppression into an alert
// processing rule that removes all action groups for matching alerts.
func RenderAlertProcessingRule(scope, alertRuleName string, spec *fleetapi.AlertSuppressionSpec, amwResourceID string, shardFilters []string, shard int) armalertprocessingrules.AlertProcessingRule {
	conditions := []*armalertprocessingrules.Condition{
		{
			Field:    to.Ptr(armalertprocessingrules.FieldAlertRuleName),
			Operator: to.Ptr(armalertprocessingrules.OperatorEquals),
			Values:   []*string{to.Ptr(alertRuleName)},
		},
		{
			Field:    to.Ptr(armalertprocessingrules.FieldMonitorCondition),
			Operator: to.Ptr(armalertprocessingrules.OperatorEquals),
			Values:   []*string{to.Ptr(monitorConditionFired)},
		},
	}
	if len(shardFilters) > 0 {
		conditions = append(conditions, &armalertprocessingrules.Condition{
			Field:    to.Ptr(armalertprocessingrules.FieldAlertContext),
			Operator: to.Ptr(armalertprocessingrules.OperatorContains),
			Values:   to.SliceOfPtrs(shardFilters...),
		})
	}

	rule := armalertprocessingrules.AlertProcessingRule{
		Name:     to.Ptr(APRResourceName(scope, alertRuleName, shard)),
		Location: to.Ptr(alertProcessingRuleLocation),
		Tags: map[string]*string{
			purposeTagKey:   to.Ptr(purposeTagValue),
			scopeTagKey:     to.Ptr(scope),
			alertRuleTagKey: to.Ptr(alertRuleName),
			jiraTagKey:      to.Ptr(spec.Jira),
		},
		Properties: &armalertprocessingrules.AlertProcessingRuleProperties{
			Enabled:     to.Ptr(true),
			Description: to.Ptr(fmt.Sprintf("ARO HCP alert suppression (jira: %s): %s", spec.Jira, spec.Reason)),
			Scopes:      []*string{to.Ptr(amwResourceID)},
			Conditions:  conditions,
			Actions: []armalertprocessingrules.ActionClassification{
				&armalertprocessingrules.RemoveAllActionGroups{},
			},
			Schedule: &armalertprocessingrules.Schedule{
				EffectiveFrom:  to.Ptr(FormatScheduleTime(spec.Start.Time)),
				EffectiveUntil: to.Ptr(FormatScheduleTime(spec.End.Time)),
			},
		},
	}
	return rule
}

// APRConfigHash returns a stable fingerprint of a rule's functional
// configuration, computed from its Properties.
//
// Be sure to update TestAPRConfigHashCoversEveryRenderedProperty
// if this ever changes!
func APRConfigHash(rule armalertprocessingrules.AlertProcessingRule) string {
	p := rule.Properties
	if p == nil {
		return ""
	}

	h := fnv.New64a()
	fmt.Fprintf(h, "enabled=%t\x00", derefBool(p.Enabled))
	fmt.Fprintf(h, "description=%s\x00", deref(p.Description))
	for _, s := range p.Scopes {
		fmt.Fprintf(h, "scope=%s\x00", deref(s))
	}
	for _, c := range p.Conditions {
		fmt.Fprintf(h, "condition=%s|%s", derefField(c.Field), derefOperator(c.Operator))
		for _, v := range c.Values {
			fmt.Fprintf(h, "|%s", deref(v))
		}
		h.Write([]byte{0})
	}
	for _, a := range p.Actions {
		fmt.Fprintf(h, "action=%s\x00", actionType(a))
	}
	var from, until string
	if p.Schedule != nil {
		from = deref(p.Schedule.EffectiveFrom)
		until = deref(p.Schedule.EffectiveUntil)
	}
	fmt.Fprintf(h, "effectiveFrom=%s\x00", from)
	fmt.Fprintf(h, "effectiveUntil=%s\x00", until)
	return fmt.Sprintf("%016x", h.Sum64())
}

func actionType(a armalertprocessingrules.ActionClassification) string {
	switch a.(type) {
	case *armalertprocessingrules.RemoveAllActionGroups:
		return "removeAllActionGroups"
	case *armalertprocessingrules.AddActionGroups:
		return "addActionGroups"
	default:
		return fmt.Sprintf("unknown:%T", a)
	}
}

// IsOwnedAPR reports whether the rule was rendered by this controller.
func IsOwnedAPR(rule armalertprocessingrules.AlertProcessingRule) bool {
	return rule.Tags != nil && strings.EqualFold(deref(rule.Tags[purposeTagKey]), purposeTagValue)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefBool(b *bool) bool {
	if b == nil {
		return false
	}
	return *b
}

func derefField(f *armalertprocessingrules.Field) string {
	if f == nil {
		return ""
	}
	return string(*f)
}

func derefOperator(o *armalertprocessingrules.Operator) string {
	if o == nil {
		return ""
	}
	return string(*o)
}
