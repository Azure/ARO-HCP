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

package alertsuppression

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
)

func TestWindowEnded(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	require.False(t, WindowEnded(now, now.Add(time.Hour)), "an open or scheduled window has not ended")
	require.True(t, WindowEnded(now, now), "the end boundary is excluded from the window")
	require.True(t, WindowEnded(now, now.Add(-time.Hour)), "after end")
}

func TestShardFilters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		filters []string
		size    int
		want    [][]string
	}{
		{
			name:    "empty filter list yields no shards",
			filters: nil,
			want:    nil,
		},
		{
			name:    "fewer than the shard size stays one shard",
			filters: []string{"a", "b"},
			want:    [][]string{{"a", "b"}},
		},
		{
			name:    "exactly the shard size stays one shard",
			filters: []string{"a", "b", "c", "d", "e"},
			want:    [][]string{{"a", "b", "c", "d", "e"}},
		},
		{
			name:    "one over the shard size splits into two",
			filters: []string{"a", "b", "c", "d", "e", "f"},
			want:    [][]string{{"a", "b", "c", "d", "e"}, {"f"}},
		},
		{
			name:    "many shards preserve order and content",
			filters: []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11"},
			want:    [][]string{{"1", "2", "3", "4", "5"}, {"6", "7", "8", "9", "10"}, {"11"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, ShardFilters(tt.filters))
		})
	}
}

func TestAPRResourceName(t *testing.T) {
	t.Parallel()

	name := APRResourceName("hcps", "kubernetes-apps/KubePodNotReady", 0)

	// The slug makes the rule recognizable, the hash disambiguates, and the
	// scope and shard index complete the identity.
	require.True(t, strings.HasPrefix(name, "kubepodnotready-"), "name %q should start with the alert slug", name)
	require.True(t, strings.HasSuffix(name, "-hcps-0"), "name %q should end with scope and shard", name)
	require.Len(t, strings.Split(name, "-"), 4, "name %q should be <slug>-<hash>-<scope>-<shard>", name)

	// Names are deterministic and differ per shard, scope, and rule.
	require.Equal(t, name, APRResourceName("hcps", "kubernetes-apps/KubePodNotReady", 0))
	require.NotEqual(t, name, APRResourceName("hcps", "kubernetes-apps/KubePodNotReady", 1))
	require.NotEqual(t, name, APRResourceName("services", "kubernetes-apps/KubePodNotReady", 0))
	require.NotEqual(t, name, APRResourceName("hcps", "kubernetes-apps/KubeDeploymentNotReady", 0))

	// The same alert name in two rule groups must not collide.
	a := APRResourceName("hcps", "group-one/ClusterDown", 0)
	b := APRResourceName("hcps", "group-two/ClusterDown", 0)
	require.NotEqual(t, a, b, "same alert name in different groups must produce distinct rules")

	// Alert rule names with zero or multiple separators are supported; the
	// slug is the last segment, or the whole name when there is none.
	require.True(t, strings.HasPrefix(APRResourceName("hcps", "ClusterDown", 0), "clusterdown-"),
		"a name without a separator uses the whole name as the slug")
	require.True(t, strings.HasPrefix(APRResourceName("hcps", "group/one/ClusterDown", 0), "clusterdown-"),
		"a name with multiple separators uses the last segment as the slug")
	require.NotEqual(t,
		APRResourceName("hcps", "group/one/ClusterDown", 0),
		APRResourceName("hcps", "group/two/ClusterDown", 0),
		"the same last segment under different prefixes must produce distinct rules")

	// Very long alert names stay within the ARM limit.
	long := strings.Repeat("A", 300)
	require.LessOrEqual(t, len(APRResourceName("services", "grp/"+long, 99)), maxAPRNameLength)
}

func TestFormatScheduleTime(t *testing.T) {
	t.Parallel()

	in := time.Date(2026, 11, 30, 23, 4, 5, 0, time.FixedZone("PST", -8*3600))
	require.Equal(t, "2026-12-01T07:04:05", FormatScheduleTime(in), "times are rendered UTC without a timezone suffix")
}

const (
	testScopeName     = "hcps"
	testAlertRuleName = "kubernetes-apps/KubePodNotReady"
)

func testSuppression() *fleetapi.AlertSuppressionSpec {
	return &fleetapi.AlertSuppressionSpec{
		Filters: []string{"cluster-one", "cluster-two"},
		Jira:    "ARO-1234",
		Reason:  "Noisy customer during known-issue investigation",
		Start:   metav1.Time{Time: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)},
		End:     metav1.Time{Time: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
	}
}

func TestRenderAlertProcessingRule(t *testing.T) {
	t.Parallel()

	suppression := testSuppression()
	rule := RenderAlertProcessingRule(testScopeName, testAlertRuleName, suppression, testAMWResourceID, suppression.Filters, 0)

	require.Equal(t, "Global", *rule.Location)
	require.Equal(t, purposeTagValue, *rule.Tags[purposeTagKey])
	require.Equal(t, "hcps", *rule.Tags[scopeTagKey])
	require.Equal(t, "kubernetes-apps/KubePodNotReady", *rule.Tags[alertRuleTagKey])
	require.Equal(t, "ARO-1234", *rule.Tags[jiraTagKey])
	require.Equal(t, "ARO HCP alert suppression (jira: ARO-1234): Noisy customer during known-issue investigation", *rule.Properties.Description)
	require.True(t, *rule.Properties.Enabled)
	require.Equal(t, []*string{to.Ptr(testAMWResourceID)}, rule.Properties.Scopes)

	// Conditions: the alert rule, only firing alerts, and the shard's filters.
	require.Len(t, rule.Properties.Conditions, 3)
	require.Equal(t, armalertprocessingrules.FieldAlertRuleName, *rule.Properties.Conditions[0].Field)
	require.Equal(t, armalertprocessingrules.OperatorEquals, *rule.Properties.Conditions[0].Operator)
	require.Equal(t, []*string{to.Ptr("kubernetes-apps/KubePodNotReady")}, rule.Properties.Conditions[0].Values)
	require.Equal(t, armalertprocessingrules.FieldMonitorCondition, *rule.Properties.Conditions[1].Field)
	require.Equal(t, []*string{to.Ptr("Fired")}, rule.Properties.Conditions[1].Values)
	require.Equal(t, armalertprocessingrules.FieldAlertContext, *rule.Properties.Conditions[2].Field)
	require.Equal(t, armalertprocessingrules.OperatorContains, *rule.Properties.Conditions[2].Operator)
	require.Equal(t, []*string{to.Ptr("cluster-one"), to.Ptr("cluster-two")}, rule.Properties.Conditions[2].Values)

	// The window is carried as the rule's own schedule so Azure enforces expiry.
	require.Equal(t, "2026-11-30T00:00:00", *rule.Properties.Schedule.EffectiveFrom)
	require.Equal(t, "2026-12-01T00:00:00", *rule.Properties.Schedule.EffectiveUntil)

	// The action removes all action groups, which withholds the ICM page.
	require.Len(t, rule.Properties.Actions, 1)
	require.IsType(t, &armalertprocessingrules.RemoveAllActionGroups{}, rule.Properties.Actions[0])
}

func TestRenderAlertProcessingRuleWholeAlert(t *testing.T) {
	t.Parallel()

	suppression := testSuppression()
	suppression.Filters = nil

	rule := RenderAlertProcessingRule(testScopeName, testAlertRuleName, suppression, testAMWResourceID, nil, 0)

	// Whole-alert suppression has no AlertContext condition.
	require.Len(t, rule.Properties.Conditions, 2)
	for _, condition := range rule.Properties.Conditions {
		require.NotEqual(t, armalertprocessingrules.FieldAlertContext, *condition.Field)
	}
}

func TestDesiredAPRRules(t *testing.T) {
	t.Parallel()

	t.Run("whole alert renders a single rule", func(t *testing.T) {
		t.Parallel()
		suppression := testSuppression()
		suppression.Filters = nil

		rules := DesiredAPRRules(testScopeName, testAlertRuleName, suppression, testAMWResourceID)
		require.Len(t, rules, 1)
	})

	t.Run("six filters render two sharded rules", func(t *testing.T) {
		t.Parallel()
		suppression := testSuppression()
		suppression.Filters = []string{"c1", "c2", "c3", "c4", "c5", "c6"}

		rules := DesiredAPRRules(testScopeName, testAlertRuleName, suppression, testAMWResourceID)
		require.Len(t, rules, 2, "the 5-value APR condition limit shards six filters across two rules")

		shard0 := rules[APRResourceName("hcps", "kubernetes-apps/KubePodNotReady", 0)]
		shard1 := rules[APRResourceName("hcps", "kubernetes-apps/KubePodNotReady", 1)]
		require.NotNil(t, shard0)
		require.NotNil(t, shard1)
		require.Len(t, shard0.Properties.Conditions[2].Values, 5)
		require.Len(t, shard1.Properties.Conditions[2].Values, 1)
		require.Equal(t, []*string{to.Ptr("c6")}, shard1.Properties.Conditions[2].Values)
	})
}

func TestAPRConfigHash(t *testing.T) {
	t.Parallel()

	suppression := testSuppression()
	render := func(s *fleetapi.AlertSuppressionSpec, filters ...string) armalertprocessingrules.AlertProcessingRule {
		return RenderAlertProcessingRule(testScopeName, testAlertRuleName, s, testAMWResourceID, filters, 0)
	}
	desired := render(suppression, suppression.Filters...)

	// mutated returns a copy of testSuppression with one field changed.
	mutated := func(f func(*fleetapi.AlertSuppressionSpec)) *fleetapi.AlertSuppressionSpec {
		s := testSuppression()
		f(s)
		return s
	}

	t.Run("a deterministic config hash can be calculated for a rendered rule", func(t *testing.T) {
		t.Parallel()
		desiredHash := APRConfigHash(desired)
		require.NotEmpty(t, desiredHash)
		require.Equal(t, desiredHash, APRConfigHash(desired))
	})

	t.Run("a round-tripped rule has the same hash, unaffected by server fields", func(t *testing.T) {
		t.Parallel()
		actual := render(suppression, suppression.Filters...)
		actual.ID = to.Ptr("/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.AlertsManagement/actionRules/whatever")
		actual.Type = to.Ptr("Microsoft.AlertsManagement/actionRules")
		actual.SystemData = &armalertprocessingrules.SystemData{
			CreatedAt: to.Ptr(time.Now()),
		}
		actual.Tags["someOtherTag"] = to.Ptr("not ours")
		require.Equal(t, APRConfigHash(desired), APRConfigHash(actual))
	})

	t.Run("reordered filter values change the hash", func(t *testing.T) {
		t.Parallel()
		reordered := render(suppression, "cluster-two", "cluster-one")
		require.NotEqual(t, APRConfigHash(desired), APRConfigHash(reordered))
	})

	t.Run("a changed schedule changes the hash", func(t *testing.T) {
		t.Parallel()
		changed := render(mutated(func(s *fleetapi.AlertSuppressionSpec) {
			s.End = metav1.Time{Time: s.End.Add(24 * time.Hour)}
		}), suppression.Filters...)
		require.NotEqual(t, APRConfigHash(desired), APRConfigHash(changed))
	})

	t.Run("changed filters change the hash", func(t *testing.T) {
		t.Parallel()
		changed := render(suppression, "cluster-one")
		require.NotEqual(t, APRConfigHash(desired), APRConfigHash(changed))
	})

	t.Run("a different scope (AMW) changes the hash", func(t *testing.T) {
		t.Parallel()
		changed := RenderAlertProcessingRule(testScopeName, testAlertRuleName, suppression, testAMWResourceID+"-other", suppression.Filters, 0)
		require.NotEqual(t, APRConfigHash(desired), APRConfigHash(changed))
	})

	t.Run("a changed jira or reason changes the hash", func(t *testing.T) {
		t.Parallel()
		changedJira := render(mutated(func(s *fleetapi.AlertSuppressionSpec) { s.Jira = "ARO-9999" }), suppression.Filters...)
		changedReason := render(mutated(func(s *fleetapi.AlertSuppressionSpec) { s.Reason = "different reason" }), suppression.Filters...)
		require.NotEqual(t, APRConfigHash(desired), APRConfigHash(changedJira))
		require.NotEqual(t, APRConfigHash(desired), APRConfigHash(changedReason))
	})

	t.Run("a rule without properties has an empty hash", func(t *testing.T) {
		t.Parallel()
		require.Empty(t, APRConfigHash(armalertprocessingrules.AlertProcessingRule{}))
	})

	t.Run("a rule with properties but no tags hashes independently of them", func(t *testing.T) {
		t.Parallel()
		// Drift detection no longer depends on any tag being present.
		untagged := render(suppression, suppression.Filters...)
		untagged.Tags = nil
		require.Equal(t, APRConfigHash(desired), APRConfigHash(untagged))
	})
}

// TestAPRConfigHashCoversEveryRenderedProperty ensures that every property
// that should impact the config hash does change the hash.
func TestAPRConfigHashCoversEveryRenderedProperty(t *testing.T) {
	t.Parallel()

	suppression := testSuppression()

	mutations := map[string]func(p *armalertprocessingrules.AlertProcessingRuleProperties){
		"enabled":     func(p *armalertprocessingrules.AlertProcessingRuleProperties) { p.Enabled = to.Ptr(false) },
		"description": func(p *armalertprocessingrules.AlertProcessingRuleProperties) { p.Description = to.Ptr("changed") },
		"scopes": func(p *armalertprocessingrules.AlertProcessingRuleProperties) {
			p.Scopes = []*string{to.Ptr(testAMWResourceID + "-other")}
		},
		"condition field": func(p *armalertprocessingrules.AlertProcessingRuleProperties) {
			p.Conditions[0].Field = to.Ptr(armalertprocessingrules.FieldAlertRuleID)
		},
		"condition operator": func(p *armalertprocessingrules.AlertProcessingRuleProperties) {
			p.Conditions[0].Operator = to.Ptr(armalertprocessingrules.OperatorContains)
		},
		"condition value": func(p *armalertprocessingrules.AlertProcessingRuleProperties) {
			p.Conditions[0].Values = []*string{to.Ptr("other-rule")}
		},
		"condition removed": func(p *armalertprocessingrules.AlertProcessingRuleProperties) { p.Conditions = p.Conditions[1:] },
		"alert context value": func(p *armalertprocessingrules.AlertProcessingRuleProperties) {
			p.Conditions[2].Values = []*string{to.Ptr("cluster-nine")}
		},
		"action": func(p *armalertprocessingrules.AlertProcessingRuleProperties) {
			p.Actions = []armalertprocessingrules.ActionClassification{&armalertprocessingrules.AddActionGroups{}}
		},
		"effective from": func(p *armalertprocessingrules.AlertProcessingRuleProperties) {
			p.Schedule.EffectiveFrom = to.Ptr("2001-01-01T00:00:00")
		},
		"effective until": func(p *armalertprocessingrules.AlertProcessingRuleProperties) {
			p.Schedule.EffectiveUntil = to.Ptr("2001-01-01T00:00:00")
		},
		"schedule removed": func(p *armalertprocessingrules.AlertProcessingRuleProperties) { p.Schedule = nil },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Fresh renders per subtest: the rule contains pointers and
			// slices, so copies of the struct share state.
			base := RenderAlertProcessingRule(testScopeName, testAlertRuleName, suppression, testAMWResourceID, suppression.Filters, 0)
			mutatedRule := RenderAlertProcessingRule(testScopeName, testAlertRuleName, suppression, testAMWResourceID, suppression.Filters, 0)
			mutate(mutatedRule.Properties)
			require.NotEqual(t, APRConfigHash(base), APRConfigHash(mutatedRule),
				"mutating %q did not change the hash; APRConfigHash is missing it", name)
		})
	}
}

func TestIsOwnedAPR(t *testing.T) {
	t.Parallel()

	suppression := testSuppression()
	owned := RenderAlertProcessingRule(testScopeName, testAlertRuleName, suppression, testAMWResourceID, nil, 0)
	require.True(t, IsOwnedAPR(owned))

	legacy := armalertprocessingrules.AlertProcessingRule{
		Tags: map[string]*string{purposeTagKey: to.Ptr("alert-processing-rule")},
	}
	require.False(t, IsOwnedAPR(legacy), "the legacy direct-ARM admin route's rules are not adopted")

	require.False(t, IsOwnedAPR(armalertprocessingrules.AlertProcessingRule{}), "untagged rules are not adopted")
}

func TestDocumentNameHash(t *testing.T) {
	t.Parallel()

	// The hash is over the lowercased identity, so case differences in the
	// alert rule name do not produce different rules for the same document.
	require.Equal(t,
		documentNameHash("hcps", "kubernetes-apps/KubePodNotReady"),
		documentNameHash("HCPS", "kubernetes-apps/kubepodnotready"))
	require.NotEqual(t,
		documentNameHash("hcps", "kubernetes-apps/KubePodNotReady"),
		documentNameHash("services", "kubernetes-apps/KubePodNotReady"))
	require.Len(t, documentNameHash("hcps", "kubernetes-apps/KubePodNotReady"), 8)
}
