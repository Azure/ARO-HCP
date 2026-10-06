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

package ksmhcp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/yaml"

	"github.com/Azure/ARO-Tools/testutil"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

// catalogEntries wraps one entry under the synthetic file name.
func catalogEntries(entry string) map[string]string {
	return map[string]string{"synthetic.yaml": entry}
}

// catalogFS builds an in-memory catalog from file contents keyed by name.
func catalogFS(entries map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{}
	for name, content := range entries {
		fsys["resourcesets/"+name] = &fstest.MapFile{Data: []byte(content)}
	}
	return fsys
}

// embeddedKarpenterEntry returns the reviewed karpenter entry from the
// embedded catalog.
func embeddedKarpenterEntry(t *testing.T) resourceSet {
	t.Helper()
	catalog, err := loadResourceSetCatalog(resourceSetFS)
	if err != nil {
		t.Fatalf("failed to load the embedded catalog: %v", err)
	}
	for _, entry := range catalog.entries {
		if entry.ID == "karpenter" {
			return entry
		}
	}
	t.Fatal("the embedded catalog has no karpenter entry")
	return resourceSet{}
}

// autoNodeKarpenterSpec returns an HCP spec that selects the karpenter set.
func autoNodeKarpenterSpec() hypershiftv1beta1.HostedControlPlaneSpec {
	return hypershiftv1beta1.HostedControlPlaneSpec{
		AutoNode: hypershiftv1beta1.AutoNode{
			Provisioner: hypershiftv1beta1.ProvisionerConfig{
				Name: hypershiftv1beta1.Provisioner("Karpenter"),
			},
		},
	}
}

// validSyntheticEntry is a complete, valid catalog entry.
const validSyntheticEntry = `
id: synthetic
select:
  all: true
resources:
- scope: Cluster
  crs:
    groupVersionKind:
      group: synthetic.example.com
      version: v1
      kind: Widget
    resourcePlural: widgets
    metricNamePrefix: synthetic_widget
    labelsFromPath:
      name: [metadata, name]
    metrics:
    - name: ready
      help: Synthetic widget readiness
      each:
        type: Gauge
        gauge:
          path: [status, ready]
`

// specEqualsKarpenterEntry selects on the AutoNode provisioner name.
const specEqualsKarpenterEntry = `
id: karpenter
select:
  specEquals:
    path: [autoNode, provisionerConfig, name]
    value: Karpenter
resources:
- scope: Cluster
  crs:
    groupVersionKind:
      group: spec-equals.example.com
      version: v1
      kind: Widget
    resourcePlural: widgets
    metricNamePrefix: spec_equals_widget
    labelsFromPath:
      name: [metadata, name]
    metrics:
    - name: ready
      help: Synthetic widget readiness
      each:
        type: Gauge
        gauge:
          path: [status, ready]
`

// ownedNodesEntry owns the family karpenter_nodepool_nodes. The rule
// fixtures below guard on that family, so they reach regex validation.
const ownedNodesEntry = `
id: ownednodes
select:
  all: true
resources:
- scope: Cluster
  crs:
    groupVersionKind:
      group: karpenter.sh
      version: v1
      kind: NodePool
    resourcePlural: nodepools
    metricNamePrefix: karpenter_nodepool
    labelsFromPath:
      name: [metadata, name]
    metrics:
    - name: nodes
      help: Node count
      each:
        type: Gauge
        gauge:
          path: [status, nodes]
`

// withRules appends literal metric relabel rules to an entry.
func withRules(entry string, rules ...string) string {
	return entry + "metricRelabelings:\n" + strings.Join(rules, "")
}

func dropRule(regex string) string {
	return fmt.Sprintf("- sourceLabels: [__name__]\n  regex: %s\n  action: drop\n", regex)
}

func markRule(regex string) string {
	return fmt.Sprintf("- sourceLabels: [__name__]\n  targetLabel: __tmp_ownednodes_marker\n  regex: %s\n  replacement: \"true\"\n  action: replace\n", regex)
}

// TestEmbeddedCatalog pins the reviewed first entry: its selector, its
// four families, its marker, and its three literal rules.
func TestEmbeddedCatalog(t *testing.T) {
	entry := embeddedKarpenterEntry(t)

	if entry.Select.All {
		t.Error("the karpenter entry must select by spec, not select.all")
	}
	want := specEqualsSelector{Path: []string{"autoNode", "provisionerConfig", "name"}, Value: "Karpenter"}
	if !reflect.DeepEqual(entry.Select.SpecEquals, want) {
		t.Errorf("selector = %#v, want %#v", entry.Select.SpecEquals, want)
	}

	// The families keep their declaration order within the entry.
	wantFamilies := []string{
		"karpenter_nodepool_status_condition_transition_time_seconds",
		"karpenter_nodepool_status_nodes",
		"karpenter_nodeclaim_status_condition_transition_time_seconds",
		"karpenter_openshiftazurenodeclass_status_condition_transition_time_seconds",
	}
	if diff := cmp.Diff(wantFamilies, entry.Families); diff != "" {
		t.Errorf("families mismatch (-want +got):\n%s", diff)
	}

	if entry.MarkerLabel != "__tmp_karpenter_retained_true_condition" {
		t.Errorf("marker = %q, want __tmp_karpenter_retained_true_condition", entry.MarkerLabel)
	}
	if len(entry.RelabelConfigs) != 3 {
		t.Fatalf("rule count = %d, want 3", len(entry.RelabelConfigs))
	}
	actions := make([]string, 0, len(entry.RelabelConfigs))
	for _, rule := range entry.RelabelConfigs {
		actions = append(actions, rule.Action)
	}
	if diff := cmp.Diff([]string{"replace", "drop", "labeldrop"}, actions); diff != "" {
		t.Errorf("rule actions mismatch (-want +got):\n%s", diff)
	}

	// The drop regex spells out all three full transition families.
	drop := entry.RelabelConfigs[1]
	for _, family := range []string{
		"karpenter_nodepool_status_condition_transition_time_seconds",
		"karpenter_nodeclaim_status_condition_transition_time_seconds",
		"karpenter_openshiftazurenodeclass_status_condition_transition_time_seconds",
	} {
		if !strings.Contains(drop.Regex, family) {
			t.Errorf("drop regex %q does not spell out %q", drop.Regex, family)
		}
	}
}

// TestSelectResourceSets covers old HCP data, one set, two sets, and no
// set. Older objects carry no autoNode value and select nothing.
func TestSelectResourceSets(t *testing.T) {
	catalog, err := loadResourceSetCatalog(catalogFS(map[string]string{
		"karpenter.yaml": specEqualsKarpenterEntry,
		"synthetic.yaml": validSyntheticEntry,
	}))
	if err != nil {
		t.Fatalf("failed to load the catalog: %v", err)
	}

	tests := []struct {
		name        string
		spec        hypershiftv1beta1.HostedControlPlaneSpec
		wantEntries []string
	}{
		{
			name:        "old HCP data selects nothing",
			spec:        hypershiftv1beta1.HostedControlPlaneSpec{},
			wantEntries: []string{"synthetic"},
		},
		{
			name:        "Karpenter selects both sets",
			spec:        autoNodeKarpenterSpec(),
			wantEntries: []string{"karpenter", "synthetic"},
		},
		{
			name:        "non-Karpenter AutoNode selects only the all set",
			spec:        hypershiftv1beta1.HostedControlPlaneSpec{AutoNode: hypershiftv1beta1.AutoNode{}},
			wantEntries: []string{"synthetic"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			selected, err := catalog.Select(tt.spec)
			if err != nil {
				t.Fatalf("Select() error: %v", err)
			}
			got := make([]string, 0, len(selected))
			for _, entry := range selected {
				got = append(got, entry.ID)
			}
			if diff := cmp.Diff(tt.wantEntries, got); diff != "" {
				t.Errorf("selected sets mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestSelectNoSet covers a catalog whose only entry selects on spec.
func TestSelectNoSet(t *testing.T) {
	catalog := resourceSetCatalog{entries: []resourceSet{embeddedKarpenterEntry(t)}}

	selected, err := catalog.Select(hypershiftv1beta1.HostedControlPlaneSpec{})
	if err != nil {
		t.Fatalf("Select() error: %v", err)
	}
	if len(selected) != 0 {
		t.Errorf("selected %d sets for an old HCP, want 0", len(selected))
	}

	selected, err = catalog.Select(autoNodeKarpenterSpec())
	if err != nil {
		t.Fatalf("Select() error: %v", err)
	}
	if len(selected) != 1 || selected[0].ID != "karpenter" {
		t.Errorf("selected %#v, want one karpenter set", selected)
	}
	other := autoNodeKarpenterSpec()
	other.AutoNode.Provisioner.Name = "karpenter"
	selected, err = catalog.Select(other)
	if err != nil || len(selected) != 0 {
		t.Errorf("lowercase provisioner selected %#v, err = %v; want no sets and no error", selected, err)
	}
}

// TestLoadResourceSetCatalogValidation rejects every invalid declaration
// loudly. Invalid data is never treated as an empty selection.
func TestLoadResourceSetCatalogValidation(t *testing.T) {
	tests := []struct {
		name    string
		entries map[string]string
		wantErr string
	}{
		{
			name:    "missing id",
			entries: catalogEntries("select:\n  all: true\nresources: []\n"),
			wantErr: "id is required",
		},
		{
			name:    "id is not a DNS label",
			entries: catalogEntries("id: Not_A_Label\nselect:\n  all: true\nresources: []\n"),
			wantErr: "not a DNS label",
		},
		{
			name:    "id does not match the file name",
			entries: catalogEntries("id: other\nselect:\n  all: true\nresources: []\n"),
			wantErr: "must match the file name",
		},
		{
			name: "selector sets both all and specEquals",
			entries: catalogEntries(`id: synthetic
select:
  all: true
  specEquals:
    path: [autoNode, provisionerConfig, name]
    value: Karpenter
resources: []
`),
			wantErr: "exactly one of all or specEquals",
		},
		{
			name:    "selector sets neither all nor specEquals",
			entries: catalogEntries("id: synthetic\nselect: {}\nresources: []\n"),
			wantErr: "exactly one of all or specEquals",
		},
		{
			name:    "all is false",
			entries: catalogEntries("id: synthetic\nselect:\n  all: false\nresources: []\n"),
			wantErr: "select.all must be true",
		},
		{
			name: "specEquals path is empty",
			entries: catalogEntries(`id: synthetic
select:
  specEquals:
    value: Karpenter
resources: []
`),
			wantErr: "specEquals.path is required",
		},
		{
			name: "specEquals value is empty",
			entries: catalogEntries(`id: synthetic
select:
  specEquals:
    path: [autoNode, provisionerConfig, name]
resources: []
`),
			wantErr: "specEquals.value is required",
		},
		{
			name: "specEquals path does not exist in the HCP type",
			entries: catalogEntries(`id: synthetic
select:
  specEquals:
    path: [bogusField]
    value: Karpenter
resources: []
`),
			wantErr: "does not exist",
		},
		{
			name: "specEquals path does not end in a string",
			entries: catalogEntries(`id: synthetic
select:
  specEquals:
    path: [autoNode]
    value: Karpenter
resources: []
`),
			wantErr: "does not end in a string field",
		},
		{
			name:    "resources list is empty",
			entries: catalogEntries("id: synthetic\nselect:\n  all: true\nresources: []\n"),
			wantErr: "resources must not be empty",
		},
		{
			name:    "scope is missing",
			entries: catalogEntries(missingScopeEntry()),
			wantErr: "scope must be Cluster",
		},
		{
			name:    "scope is not Cluster",
			entries: catalogEntries(scopeEntry("Namespaced", "synthetic.example.com", "v1", "Widget", "widgets", "synthetic_widget")),
			wantErr: "scope must be Cluster",
		},
		{
			name:    "reserved base pair nodes",
			entries: catalogEntries(scopeEntry("Cluster", "", "v1", "Node", "nodes", "kube_node")),
			wantErr: "the base collector already watches",
		},
		{
			name:    "reserved base pair ingress under a different version, kind, and prefix",
			entries: catalogEntries(scopeEntry("Cluster", "operator.openshift.io", "v2", "Ingress", "ingresscontrollers", "ingress_v2")),
			wantErr: "the base collector already watches",
		},
		{
			name:    "group is empty",
			entries: catalogEntries(scopeEntry("Cluster", "", "v1", "Widget", "widgets", "synthetic_widget")),
			wantErr: "group is required",
		},
		{
			name:    "plural is empty",
			entries: catalogEntries(scopeEntry("Cluster", "synthetic.example.com", "v1", "Widget", "", "synthetic_widget")),
			wantErr: "resourcePlural is required",
		},
		{
			name:    "plural contains a wildcard",
			entries: catalogEntries(scopeEntry("Cluster", "synthetic.example.com", "v1", "Widget", "wid*gets", "synthetic_widget")),
			wantErr: "wildcard",
		},
		{
			name: "duplicate group and plural across entries",
			entries: map[string]string{
				"a.yaml": scopeEntryFull("a", "Cluster", "synthetic.example.com", "v1", "Widget", "widgets", "synthetic_a", "ready", "h"),
				"b.yaml": scopeEntryFull("b", "Cluster", "synthetic.example.com", "v2", "WidgetV2", "widgets", "synthetic_b", "ready", "h"),
			},
			wantErr: "duplicate watch",
		},
		{
			name:    "metrics list is empty",
			entries: catalogEntries(noMetricsEntry()),
			wantErr: "metrics must not be empty",
		},
		{
			name:    "metric name is empty",
			entries: catalogEntries(metricEntry("", "help")),
			wantErr: "name is required",
		},
		{
			name:    "metric name is invalid",
			entries: catalogEntries(metricEntry("not;valid", "help")),
			wantErr: "not a valid metric name",
		},
		{
			name:    "metric help is empty",
			entries: catalogEntries(metricEntry("ready", "")),
			wantErr: "help is required",
		},
		{
			name:    "each type is unknown",
			entries: catalogEntries(eachTypeEntry("Histogram")),
			wantErr: "not one of Info, Gauge, StateSet",
		},
		{
			name:    "gauge type without a gauge block",
			entries: catalogEntries(gaugeBlockMissing()),
			wantErr: "each.gauge is required",
		},
		{
			name:    "family collides with a base family",
			entries: catalogEntries(scopeEntryFull("synthetic", "Cluster", "synthetic.example.com", "v1", "Widget", "widgets", "kube_node", "info", "h")),
			wantErr: "collides with a base or synthetic family",
		},
		{
			name:    "family collides with a synthetic scrape family",
			entries: catalogEntries(scopeEntryFull("synthetic", "Cluster", "synthetic.example.com", "v1", "Widget", "widgets", "scrape_duration", "seconds", "h")),
			wantErr: "collides with a base or synthetic family",
		},
		{
			name: "duplicate family across entries",
			entries: map[string]string{
				"a.yaml": scopeEntryFull("a", "Cluster", "a.example.com", "v1", "Widget", "widgets", "synthetic_widget", "ready", "h"),
				"b.yaml": scopeEntryFull("b", "Cluster", "b.example.com", "v1", "Widget", "widgets", "synthetic_widget", "ready", "h"),
			},
			wantErr: "duplicate metric family",
		},
		{
			name:    "unknown entry field",
			entries: catalogEntries(validSyntheticEntry + "bogus: true\n"),
			wantErr: `unknown field "bogus"`,
		},
		{
			name:    "duplicate YAML key",
			entries: catalogEntries(validSyntheticEntry + "id: synthetic\n"),
			wantErr: "already set in map",
		},
		{
			name:    "unknown crs field",
			entries: catalogEntries(unknownCRSFieldEntry()),
			wantErr: `unknown field "resourcePlurals"`,
		},
		{
			name:    "non-yaml catalog file",
			entries: map[string]string{"note.txt": "hello"},
			wantErr: "unexpected catalog file",
		},
		{
			name: "marker collision across entries",
			entries: map[string]string{
				"a.yaml": withRules(scopeEntryFull("a", "Cluster", "a.example.com", "v1", "Widget", "widgets", "synthetic_a", "ready", "h"), sharedMarkerRule("synthetic_a_ready")),
				"b.yaml": withRules(scopeEntryFull("b", "Cluster", "b.example.com", "v1", "Widget", "widgets", "synthetic_b", "ready", "h"), sharedMarkerRule("synthetic_b_ready")),
			},
			wantErr: "already reserved by another set",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadResourceSetCatalog(catalogFS(tt.entries))
			if err == nil {
				t.Fatal("expected an error, got none")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func scopeEntry(scope, group, version, kind, plural, prefix string) string {
	return scopeEntryFull("synthetic", scope, group, version, kind, plural, prefix, "ready", "Synthetic widget readiness")
}

func scopeEntryFull(id, scope, group, version, kind, plural, prefix, metric, help string) string {
	return fmt.Sprintf(`id: %s
select:
  all: true
resources:
- scope: %s
  crs:
    groupVersionKind:
      group: %s
      version: %s
      kind: %s
    resourcePlural: %s
    metricNamePrefix: %s
    labelsFromPath:
      name: [metadata, name]
    metrics:
    - name: %s
      help: %s
      each:
        type: Gauge
        gauge:
          path: [status, ready]
`, id, scope, group, version, kind, plural, prefix, metric, help)
}

func missingScopeEntry() string {
	return strings.Replace(scopeEntry("Cluster", "synthetic.example.com", "v1", "Widget", "widgets", "synthetic_widget"), "- scope: Cluster\n  crs:", "- crs:", 1)
}

func noMetricsEntry() string {
	return strings.Replace(scopeEntry("Cluster", "synthetic.example.com", "v1", "Widget", "widgets", "synthetic_widget"),
		"    metrics:\n    - name: ready\n      help: Synthetic widget readiness\n      each:\n        type: Gauge\n        gauge:\n          path: [status, ready]\n",
		"    metrics: []\n", 1)
}

func metricEntry(name, help string) string {
	entry := scopeEntry("Cluster", "synthetic.example.com", "v1", "Widget", "widgets", "synthetic_widget")
	entry = strings.Replace(entry, "    - name: ready", "    - name: "+name, 1)
	return strings.Replace(entry, "      help: Synthetic widget readiness", "      help: "+help, 1)
}

func eachTypeEntry(eachType string) string {
	return strings.Replace(scopeEntry("Cluster", "synthetic.example.com", "v1", "Widget", "widgets", "synthetic_widget"),
		"type: Gauge", "type: "+eachType, 1)
}

func gaugeBlockMissing() string {
	return strings.Replace(scopeEntry("Cluster", "synthetic.example.com", "v1", "Widget", "widgets", "synthetic_widget"),
		"        type: Gauge\n        gauge:\n          path: [status, ready]\n", "        type: Gauge\n", 1)
}

func unknownCRSFieldEntry() string {
	return strings.Replace(validSyntheticEntry, "    resourcePlural: widgets",
		"    resourcePlural: widgets\n    resourcePlurals: widgets", 1)
}

// sharedMarkerRule builds a replace plus labeldrop pair on one marker.
func sharedMarkerRule(family string) string {
	return fmt.Sprintf("- sourceLabels: [__name__]\n  targetLabel: __tmp_shared_marker\n  regex: %s;true\n  replacement: \"true\"\n  action: replace\n- regex: __tmp_shared_marker\n  action: labeldrop\n", family)
}

// TestLoadResourceSetCatalogEmptyCatalog rejects an empty catalog.
func TestLoadResourceSetCatalogEmptyCatalog(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "resourcesets")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("failed to create the catalog dir: %v", err)
	}
	_, err := loadResourceSetCatalog(os.DirFS(filepath.Dir(dir)))
	if err == nil || !strings.Contains(err.Error(), "catalog is empty") {
		t.Errorf("error = %v, want a catalog-is-empty error", err)
	}
}

// TestRelabelRuleValidation rejects invalid retention rules.
func TestRelabelRuleValidation(t *testing.T) {
	tests := []struct {
		name    string
		rules   string
		wantErr string
	}{
		{
			name:    "unbalanced drop regex",
			rules:   dropRule("karpenter_nodepool_nodes;x)|(.*)"),
			wantErr: "does not parse",
		},
		{
			name:    "unbalanced replace regex",
			rules:   markRule("karpenter_nodepool_nodes;x)|(.*)"),
			wantErr: "does not parse",
		},
		{
			name:    "top-level alternation",
			rules:   dropRule("karpenter_nodepool_nodes;x|.*"),
			wantErr: "top-level alternation is not allowed",
		},
		{
			name:    "non-capturing group with alternation",
			rules:   dropRule("(?:karpenter_nodepool_nodes;x|.*)"),
			wantErr: "top-level alternation is not allowed",
		},
		{
			name:    "group matches an unbounded expression",
			rules:   dropRule("(karpenter_nodepool_nodes|.*);x"),
			wantErr: "leading group must list literal owned families",
		},
		{
			name:    "separator hidden inside a group after the family",
			rules:   dropRule("karpenter_nodepool_nodes(;\\|.*)"),
			wantErr: `literal ";" must follow the family`,
		},
		{
			name:    "family under a quantifier",
			rules:   dropRule("(karpenter_nodepool_nodes)?;x"),
			wantErr: "must start with an owned family",
		},
		{
			name:    "case folding",
			rules:   dropRule("(?i)karpenter_nodepool_nodes;x"),
			wantErr: "case-insensitive matching",
		},
		{
			name:    "regex does not start with an owned family",
			rules:   dropRule("other_family;x"),
			wantErr: "must start with an owned family",
		},
		{
			name:    "family without a separator",
			rules:   dropRule("karpenter_nodepool_nodes"),
			wantErr: "must start with an owned family",
		},
		{
			name:    "explicit separator is rejected",
			rules:   "- sourceLabels: [__name__]\n  separator: \"|\"\n  regex: karpenter_nodepool_nodes;x\n  action: drop\n",
			wantErr: "separator must stay unset",
		},
		{
			name:    "source labels do not start with __name__",
			rules:   "- sourceLabels: [condition]\n  regex: karpenter_nodepool_nodes;x\n  action: drop\n",
			wantErr: "sourceLabels must start with __name__",
		},
		{
			name:    "unknown action",
			rules:   "- sourceLabels: [__name__]\n  regex: karpenter_nodepool_nodes;x\n  action: keep\n",
			wantErr: "not one of drop, replace, labeldrop",
		},
		{
			name:    "replace writes a non-marker label",
			rules:   "- sourceLabels: [__name__]\n  targetLabel: not_the_marker\n  regex: karpenter_nodepool_nodes;x\n  replacement: \"true\"\n  action: replace\n",
			wantErr: "must start with __tmp_",
		},
		{
			name:    "rules disagree on the marker",
			rules:   "- sourceLabels: [__name__]\n  targetLabel: __tmp_ownednodes_marker\n  regex: karpenter_nodepool_nodes;x\n  replacement: \"true\"\n  action: replace\n- regex: __tmp_other_marker\n  action: labeldrop\n",
			wantErr: "one marker",
		},
		{
			name:    "replace replacement references a capture group",
			rules:   "- sourceLabels: [__name__]\n  targetLabel: __tmp_ownednodes_marker\n  regex: karpenter_nodepool_nodes;x\n  replacement: \"$1\"\n  action: replace\n",
			wantErr: "without \"$\" references",
		},
		{
			name:    "replace replacement is missing",
			rules:   "- sourceLabels: [__name__]\n  targetLabel: __tmp_ownednodes_marker\n  regex: karpenter_nodepool_nodes;x\n  action: replace\n",
			wantErr: "replacement is required",
		},
		{
			name:    "marker without the __tmp_ prefix",
			rules:   "- sourceLabels: [__name__]\n  targetLabel: tmp_ownednodes_marker\n  regex: karpenter_nodepool_nodes;x\n  replacement: \"true\"\n  action: replace\n",
			wantErr: "must start with __tmp_",
		},
		{
			name:    "labeldrop matches a non-marker label",
			rules:   "- regex: condition\n  action: labeldrop\n",
			wantErr: "must start with __tmp_",
		},
		{
			name:    "labeldrop without a marker",
			rules:   "- action: labeldrop\n  regex: \"\"\n",
			wantErr: "requires a marker label",
		},
		{
			name:    "drop targets a protected label",
			rules:   "- sourceLabels: [__name__]\n  targetLabel: hostedcontrolplane\n  regex: karpenter_nodepool_nodes;x\n  action: drop\n",
			wantErr: "must not change",
		},
		{
			name:    "replace targets a protected label",
			rules:   "- sourceLabels: [__name__]\n  targetLabel: microsoft_metrics_include_label\n  regex: karpenter_nodepool_nodes;x\n  replacement: \"true\"\n  action: replace\n",
			wantErr: "must start with __tmp_",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadResourceSetCatalog(catalogFS(map[string]string{
				"ownednodes.yaml": withRules(ownedNodesEntry, tt.rules),
			}))
			if err == nil {
				t.Fatal("expected an error, got none")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

// TestRelabelRuleCrossEntryOwnership rejects a group rule that guards on
// another set's family.
func TestRelabelRuleCrossEntryOwnership(t *testing.T) {
	_, err := loadResourceSetCatalog(catalogFS(map[string]string{
		"ownednodes.yaml": withRules(ownedNodesEntry,
			dropRule("(karpenter_nodepool_nodes|synthetic_widget_ready);x")),
		"synthetic.yaml": validSyntheticEntry,
	}))
	if err == nil {
		t.Fatal("expected an error, got none")
	}
	if !strings.Contains(err.Error(), "does not own") {
		t.Errorf("error %q does not name the unowned family", err.Error())
	}
}

// TestFamilyRegexGuard checks the raw parse tree directly, including the
// valid single-family and shared-prefix forms.
func TestFamilyRegexGuard(t *testing.T) {
	owned := []string{"fam_one", "fam_two", "fam_three"}
	valid := []string{
		"fam_one;x",
		"fam_one;True;",
		"fam_one;(InstanceTerminating);True",
		"(fam_one);x",
		"(fam_one|fam_two);True;",
		"(fam_one|fam_two|fam_three);True;",
	}
	for _, raw := range valid {
		t.Run("valid/"+raw, func(t *testing.T) {
			if err := validateFamilyRegex(raw, owned); err != nil {
				t.Errorf("validateFamilyRegex(%q) error: %v", raw, err)
			}
		})
	}

	invalid := []struct {
		raw     string
		wantErr string
	}{
		{"fam_one;x)|(.*)", "does not parse"},
		{"fam_one;x|.*", "top-level alternation"},
		{"(?:fam_one;x|.*)", "top-level alternation"},
		{"(fam_one|.*);x", "leading group must list literal owned families"},
		{"fam_one(;\\|.*)", `literal ";" must follow`},
		{"(fam_one)?;x", "must start with an owned family"},
		{"(?i)fam_one;x", "case-insensitive matching"},
		{"fam_one", "must start with an owned family"},
		{"fam_other;x", "must start with an owned family"},
		{"fam_on", "must start with an owned family"},
		{"(fam_one|fam_other);x", "does not own"},
	}
	for _, tt := range invalid {
		t.Run("invalid/"+tt.raw, func(t *testing.T) {
			err := validateFamilyRegex(tt.raw, owned)
			if err == nil {
				t.Fatalf("validateFamilyRegex(%q) succeeded, want error", tt.raw)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

// TestRenderSecondaryCollector pins the rendered output of the karpenter
// entry and proves order independence.
func TestRenderSecondaryCollector(t *testing.T) {
	karpenter := embeddedKarpenterEntry(t)

	rendered, err := renderSecondaryCollector([]resourceSet{karpenter})
	if err != nil {
		t.Fatalf("renderSecondaryCollector() error: %v", err)
	}
	wantAllowlist := strings.Join([]string{
		"karpenter_nodeclaim_status_condition_transition_time_seconds",
		"karpenter_nodepool_status_condition_transition_time_seconds",
		"karpenter_nodepool_status_nodes",
		"karpenter_openshiftazurenodeclass_status_condition_transition_time_seconds",
	}, ",")
	if rendered.allowlist != wantAllowlist {
		t.Errorf("allowlist = %q, want %q", rendered.allowlist, wantAllowlist)
	}
	sum := sha256.Sum256([]byte(rendered.crsConfig))
	if got := hex.EncodeToString(sum[:]); got != rendered.configHash {
		t.Errorf("configHash = %s, want %s", rendered.configHash, got)
	}
	if !strings.Contains(rendered.crsConfig, "kind: NodeClaim") {
		t.Errorf("rendered config lacks NodeClaim:\n%s", rendered.crsConfig)
	}

	// A two-entry selection renders a deterministic union. The input
	// order must not change the output.
	synthetic, err := loadResourceSetCatalog(catalogFS(map[string]string{"synthetic.yaml": validSyntheticEntry}))
	if err != nil {
		t.Fatalf("failed to load the synthetic catalog: %v", err)
	}
	forward, err := renderSecondaryCollector([]resourceSet{karpenter, synthetic.entries[0]})
	if err != nil {
		t.Fatalf("renderSecondaryCollector() error: %v", err)
	}
	reverse, err := renderSecondaryCollector([]resourceSet{synthetic.entries[0], karpenter})
	if err != nil {
		t.Fatalf("renderSecondaryCollector() error: %v", err)
	}
	if forward.crsConfig != reverse.crsConfig {
		t.Errorf("reversed selection changed the CRS config:\nforward:\n%s\nreverse:\n%s", forward.crsConfig, reverse.crsConfig)
	}
	if forward.allowlist != reverse.allowlist {
		t.Errorf("reversed selection changed the allowlist: %q vs %q", forward.allowlist, reverse.allowlist)
	}
	if forward.configHash != reverse.configHash {
		t.Errorf("reversed selection changed the hash: %s vs %s", forward.configHash, reverse.configHash)
	}
	if diff := cmp.Diff(forward.relabelings, reverse.relabelings); diff != "" {
		t.Errorf("reversed selection changed the rules (-forward +reverse):\n%s", diff)
	}
	if !strings.Contains(forward.crsConfig, "kind: Widget") {
		t.Errorf("rendered config lacks the synthetic kind:\n%s", forward.crsConfig)
	}
	if want := wantAllowlist + ",synthetic_widget_ready"; forward.allowlist != want {
		t.Errorf("two-set allowlist = %q, want %q", forward.allowlist, want)
	}

	if _, err := renderSecondaryCollector(nil); err == nil {
		t.Error("renderSecondaryCollector(nil) succeeded, want an empty-selection error")
	}
}

// TestSecondaryCRSConfigSize keeps the largest reviewed combination below
// the ConfigMap size limit.
func TestSecondaryCRSConfigSize(t *testing.T) {
	synthetic, err := loadResourceSetCatalog(catalogFS(map[string]string{"synthetic.yaml": validSyntheticEntry}))
	if err != nil {
		t.Fatalf("failed to load the synthetic catalog: %v", err)
	}
	rendered, err := renderSecondaryCollector([]resourceSet{embeddedKarpenterEntry(t), synthetic.entries[0]})
	if err != nil {
		t.Fatalf("renderSecondaryCollector() error: %v", err)
	}
	if len(rendered.crsConfig) == 0 {
		t.Fatal("rendered config is empty")
	}
	if limit := 1024 * 1024; len(rendered.crsConfig) >= limit {
		t.Errorf("rendered config is %d bytes, above the 1 MiB ConfigMap limit", len(rendered.crsConfig))
	}
}

// TestRenderedKarpenterCRS verifies the rendered custom resource state
// config field by field.
func TestRenderedKarpenterCRS(t *testing.T) {
	rendered, err := renderSecondaryCollector([]resourceSet{embeddedKarpenterEntry(t)})
	if err != nil {
		t.Fatalf("renderSecondaryCollector() error: %v", err)
	}

	type gaugeConfig struct {
		Path           []string            `json:"path"`
		LabelsFromPath map[string][]string `json:"labelsFromPath"`
		ValueFrom      []string            `json:"valueFrom"`
	}
	type metricConfig struct {
		Name string `json:"name"`
		Each struct {
			Type  string       `json:"type"`
			Gauge *gaugeConfig `json:"gauge"`
		} `json:"each"`
	}
	type resourceConfig struct {
		GroupVersionKind struct {
			Group   string `json:"group"`
			Version string `json:"version"`
			Kind    string `json:"kind"`
		} `json:"groupVersionKind"`
		MetricNamePrefix string              `json:"metricNamePrefix"`
		LabelsFromPath   map[string][]string `json:"labelsFromPath"`
		Metrics          []metricConfig      `json:"metrics"`
	}
	var config struct {
		Spec struct {
			Resources []resourceConfig `json:"resources"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(rendered.crsConfig), &config); err != nil {
		t.Fatalf("failed to parse the rendered config: %v", err)
	}
	if len(config.Spec.Resources) != 3 {
		t.Fatalf("rendered config has %d resources, want 3", len(config.Spec.Resources))
	}

	wantResources := map[string]string{
		"NodePool":                "karpenter.sh/v1",
		"NodeClaim":               "karpenter.sh/v1",
		"OpenShiftAzureNodeClass": "karpenter.hypershift.openshift.io/v1alpha1",
	}
	for _, resource := range config.Spec.Resources {
		gv, want := wantResources[resource.GroupVersionKind.Kind]
		if !want {
			t.Errorf("unexpected kind %q", resource.GroupVersionKind.Kind)
			continue
		}
		if got := resource.GroupVersionKind.Group + "/" + resource.GroupVersionKind.Version; got != gv {
			t.Errorf("%s group/version = %q, want %q", resource.GroupVersionKind.Kind, got, gv)
		}
		if got, want := resource.LabelsFromPath, map[string][]string{"name": {"metadata", "name"}}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s labelsFromPath = %#v, want %#v", resource.GroupVersionKind.Kind, got, want)
		}
	}

	wantConditionLabels := map[string][]string{
		"condition": {"type"},
		"status":    {"status"},
		"reason":    {"reason"},
	}
	for _, resource := range config.Spec.Resources {
		if want := "karpenter_" + strings.ToLower(resource.GroupVersionKind.Kind); resource.MetricNamePrefix != want {
			t.Errorf("%s metricNamePrefix = %q, want %q", resource.GroupVersionKind.Kind, resource.MetricNamePrefix, want)
		}
		if resource.GroupVersionKind.Kind == "NodePool" {
			index := slices.IndexFunc(resource.Metrics, func(metric metricConfig) bool { return metric.Name == "status_nodes" })
			if index < 0 {
				t.Error("NodePool does not define status_nodes")
			} else {
				each := resource.Metrics[index].Each
				if each.Type != "Gauge" || !reflect.DeepEqual(each.Gauge, &gaugeConfig{Path: []string{"status", "resources", "nodes"}}) {
					t.Errorf("NodePool status_nodes must read a gauge from status.resources.nodes: type=%q gauge=%+v", each.Type, each.Gauge)
				}
			}
		}
		var conditionMetric *metricConfig
		for i := range resource.Metrics {
			if resource.Metrics[i].Name == "status_condition_transition_time_seconds" {
				conditionMetric = &resource.Metrics[i]
				break
			}
		}
		if conditionMetric == nil {
			t.Errorf("%s does not define status_condition_transition_time_seconds", resource.GroupVersionKind.Kind)
			continue
		}
		if conditionMetric.Each.Type != "Gauge" {
			t.Errorf("%s condition metric type = %q, want Gauge", resource.GroupVersionKind.Kind, conditionMetric.Each.Type)
		}
		if got, want := conditionMetric.Each.Gauge.Path, []string{"status", "conditions"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s condition path = %#v, want %#v", resource.GroupVersionKind.Kind, got, want)
		}
		if got, want := conditionMetric.Each.Gauge.ValueFrom, []string{"lastTransitionTime"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s condition valueFrom = %#v, want %#v", resource.GroupVersionKind.Kind, got, want)
		}
		if got := conditionMetric.Each.Gauge.LabelsFromPath; !reflect.DeepEqual(got, wantConditionLabels) {
			t.Errorf("%s condition labels = %#v, want %#v", resource.GroupVersionKind.Kind, got, wantConditionLabels)
		}
	}
}

// relabelSourceValue joins the source label values with ";" the way
// Prometheus does with its default separator.
func relabelSourceValue(sample map[string]string, sources []monitoringv1.LabelName) string {
	values := make([]string, 0, len(sources))
	for _, source := range sources {
		values = append(values, sample[string(source)])
	}
	return strings.Join(values, ";")
}

// applyRelabelRules replays metric relabel rules over one sample. It
// returns the surviving labels and true when the sample survives.
func applyRelabelRules(rules []monitoringv1.RelabelConfig, sample map[string]string) (map[string]string, bool) {
	labels := make(map[string]string, len(sample)+1)
	for k, v := range sample {
		labels[k] = v
	}
	for _, rule := range rules {
		switch rule.Action {
		case "replace":
			pattern := rule.Regex
			if pattern == "" {
				pattern = "(.*)"
			}
			re := regexp.MustCompile("^(?s:" + pattern + ")$")
			value := relabelSourceValue(labels, rule.SourceLabels)
			match := re.FindStringSubmatchIndex(value)
			if match == nil {
				continue
			}
			labels[rule.TargetLabel] = string(re.ExpandString(nil, ptr.Deref(rule.Replacement, "$1"), value, match))
		case "drop":
			re := regexp.MustCompile("^(?s:" + rule.Regex + ")$")
			if re.MatchString(relabelSourceValue(labels, rule.SourceLabels)) {
				return nil, false
			}
		case "labeldrop":
			re := regexp.MustCompile("^(?s:" + rule.Regex + ")$")
			for name := range labels {
				if re.MatchString(name) {
					delete(labels, name)
				}
			}
		}
	}
	return labels, true
}

// TestSecondaryRetentionRules replays samples through the karpenter
// rules. All True conditions disappear except
// InstanceTerminating=True. No marker label escapes. False and Unknown
// samples survive. Foreign samples are untouched.
func TestSecondaryRetentionRules(t *testing.T) {
	entry := embeddedKarpenterEntry(t)
	marker := entry.MarkerLabel

	claimFamily := "karpenter_nodeclaim_status_condition_transition_time_seconds"
	poolFamily := "karpenter_nodepool_status_condition_transition_time_seconds"
	classFamily := "karpenter_openshiftazurenodeclass_status_condition_transition_time_seconds"

	samples := []struct {
		name   string
		sample map[string]string
		drop   bool
	}{
		{
			name:   "completed launch",
			sample: map[string]string{"__name__": claimFamily, "condition": "Launched", "status": "True"},
			drop:   true,
		},
		{
			name:   "failed launch",
			sample: map[string]string{"__name__": claimFamily, "condition": "Launched", "status": "False"},
		},
		{
			name:   "unresolved launch",
			sample: map[string]string{"__name__": claimFamily, "condition": "Launched", "status": "Unknown"},
		},
		{
			name:   "active instance termination",
			sample: map[string]string{"__name__": claimFamily, "condition": "InstanceTerminating", "status": "True"},
		},
		{
			name:   "drift lifecycle signal",
			sample: map[string]string{"__name__": claimFamily, "condition": "Drifted", "status": "True"},
			drop:   true,
		},
		{
			name:   "healthy NodePool",
			sample: map[string]string{"__name__": poolFamily, "condition": "Ready", "status": "True"},
			drop:   true,
		},
		{
			name:   "termination exception excludes NodePools",
			sample: map[string]string{"__name__": poolFamily, "condition": "InstanceTerminating", "status": "True"},
			drop:   true,
		},
		{
			name:   "unresolved NodePool",
			sample: map[string]string{"__name__": poolFamily, "condition": "Ready", "status": "Unknown"},
		},
		{
			name:   "healthy OpenShiftAzureNodeClass",
			sample: map[string]string{"__name__": classFamily, "condition": "Ready", "status": "True"},
			drop:   true,
		},
		{
			name:   "unhealthy OpenShiftAzureNodeClass",
			sample: map[string]string{"__name__": classFamily, "condition": "Ready", "status": "False"},
		},
		{
			name:   "NodePool gauge",
			sample: map[string]string{"__name__": "karpenter_nodepool_status_nodes"},
		},
		{
			name:   "another set's family",
			sample: map[string]string{"__name__": "synthetic_widget_ready"},
		},
		{
			name:   "synthetic up",
			sample: map[string]string{"__name__": "up", "job": "kube-state-metrics-hcp-cluster"},
		},
		{
			name:   "foreign base family",
			sample: map[string]string{"__name__": "kube_node_info", "provider_id": "azure://vm"},
		},
		{
			name:   "foreign ingress family",
			sample: map[string]string{"__name__": "ingresscontroller_available", "status": "True"},
		},
	}
	for _, tt := range samples {
		t.Run(tt.name, func(t *testing.T) {
			want := make(map[string]string, len(tt.sample))
			for k, v := range tt.sample {
				want[k] = v
			}
			got, kept := applyRelabelRules(entry.RelabelConfigs, tt.sample)
			if kept != !tt.drop {
				t.Errorf("kept = %t, want %t", kept, !tt.drop)
				return
			}
			if !kept {
				return
			}
			if _, leak := got[marker]; leak {
				t.Errorf("marker label %q leaked: %#v", marker, got)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("sample labels changed (-want +got):\n%s", diff)
			}
		})
	}

	// Immediately after the replace rule, a foreign sample carries no
	// marker. This catches a marker leak that the cleanup rule would hide.
	foreign := map[string]string{"__name__": "up"}
	marked, kept := applyRelabelRules(entry.RelabelConfigs[:1], foreign)
	if !kept {
		t.Fatal("the replace rule dropped a foreign sample")
	}
	if _, leak := marked[marker]; leak {
		t.Errorf("replace leaked the marker %q onto a foreign sample: %#v", marker, marked)
	}
}

func testOwnerReference() metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: "hypershift.openshift.io/v1beta1",
		Kind:       "HostedControlPlane",
		Name:       "test-hcp",
		UID:        "uid-123",
	}
}

// TestBuildSecondaryConfigMap pins the secondary ConfigMap.
func TestBuildSecondaryConfigMap(t *testing.T) {
	rendered, err := renderSecondaryCollector([]resourceSet{embeddedKarpenterEntry(t)})
	if err != nil {
		t.Fatalf("renderSecondaryCollector() error: %v", err)
	}
	cm := buildSecondaryConfigMap("ocm-arohcppers-abc123-xyz", testOwnerReference(), rendered)
	testutil.CompareWithFixture(t, cm)
}

// TestBuildSecondaryDeployment pins the secondary Deployment.
func TestBuildSecondaryDeployment(t *testing.T) {
	rendered, err := renderSecondaryCollector([]resourceSet{embeddedKarpenterEntry(t)})
	if err != nil {
		t.Fatalf("renderSecondaryCollector() error: %v", err)
	}
	dep := buildSecondaryDeployment(
		"ocm-arohcppers-abc123-xyz",
		"mcr.microsoft.com/oss/v2/kubernetes/kube-state-metrics@sha256:abc",
		serviceNetworkKubeconfigSecret,
		serviceNetworkKubeconfigKey,
		testOwnerReference(),
		rendered,
	)
	testutil.CompareWithFixture(t, dep)
}

// TestBuildSecondaryService pins the secondary Service.
func TestBuildSecondaryService(t *testing.T) {
	svc := buildSecondaryService("ocm-arohcppers-abc123-xyz", testOwnerReference())
	testutil.CompareWithFixture(t, svc)
}

// TestBuildSecondaryServiceMonitor pins the secondary ServiceMonitor and
// its rule count: one fixed hostedcontrolplane rule plus the three
// karpenter rules.
func TestBuildSecondaryServiceMonitor(t *testing.T) {
	rendered, err := renderSecondaryCollector([]resourceSet{embeddedKarpenterEntry(t)})
	if err != nil {
		t.Fatalf("renderSecondaryCollector() error: %v", err)
	}
	sm, err := buildSecondaryServiceMonitor("ocm-arohcppers-abc123-xyz", DefaultMonitoringAPIGroup, testOwnerReference(), rendered)
	if err != nil {
		t.Fatalf("buildSecondaryServiceMonitor() error: %v", err)
	}
	testutil.CompareWithFixture(t, sm)

	if len(rendered.relabelings) != 3 {
		t.Errorf("the karpenter set contributes %d rules, want 3", len(rendered.relabelings))
	}
	monitor := &monitoringv1.ServiceMonitor{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(sm.Object, monitor); err != nil {
		t.Fatalf("failed to convert the monitor: %v", err)
	}
	assertSampleRouted(t, monitor, map[string]string{
		"__name__":  "karpenter_nodeclaim_status_condition_transition_time_seconds",
		"name":      "claim-1",
		"condition": "Launched",
		"status":    "False",
		"reason":    "LaunchFailed",
	})
	if got, want := len(monitor.Spec.Endpoints[0].MetricRelabelConfigs), 1+3; got != want {
		t.Errorf("monitor metric relabelings = %d, want %d", got, want)
	}
	if got, want := monitor.Spec.Endpoints[0].RelabelConfigs, []monitoringv1.RelabelConfig{{
		TargetLabel: "microsoft_metrics_include_label",
		Replacement: ptr.To("hcp"),
		Action:      "replace",
	}}; !reflect.DeepEqual(got, want) {
		t.Errorf("target relabelings = %#v, want %#v", got, want)
	}
	if got, want := monitor.Spec.Selector.MatchLabels, map[string]string{labelApp: secondaryResourceName}; !reflect.DeepEqual(got, want) {
		t.Errorf("selector = %#v, want %#v", got, want)
	}
}

// assertSampleRouted checks that the monitor adds the HCP namespace and preserves the sample labels.
func assertSampleRouted(t *testing.T, monitor *monitoringv1.ServiceMonitor, sample map[string]string) {
	t.Helper()
	want := maps.Clone(sample)
	want["hostedcontrolplane"] = monitor.Namespace
	got, kept := applyRelabelRules(monitor.Spec.Endpoints[0].MetricRelabelConfigs, sample)
	if !kept {
		t.Fatalf("monitor dropped %s", sample["__name__"])
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("%s routed labels mismatch (-want +got):\n%s", sample["__name__"], diff)
	}
}

// TestSecondaryDeploymentComposition proves that two selected sets share
// one Deployment without reconciliation changes. The Deployment carries
// the union allowlist and the hash of the combined CRS bytes.
func TestSecondaryDeploymentComposition(t *testing.T) {
	synthetic, err := loadResourceSetCatalog(catalogFS(map[string]string{"synthetic.yaml": validSyntheticEntry}))
	if err != nil {
		t.Fatalf("failed to load the synthetic catalog: %v", err)
	}
	rendered, err := renderSecondaryCollector([]resourceSet{embeddedKarpenterEntry(t), synthetic.entries[0]})
	if err != nil {
		t.Fatalf("renderSecondaryCollector() error: %v", err)
	}
	dep := buildSecondaryDeployment("ns", "image", "secret", "key", testOwnerReference(), rendered)

	if got := *dep.Spec.Replicas; got != 1 {
		t.Errorf("replicas = %d, want 1", got)
	}
	var allowlistArg string
	for _, arg := range dep.Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(arg, "--metric-allowlist=") {
			allowlistArg = strings.TrimPrefix(arg, "--metric-allowlist=")
		}
	}
	if !strings.Contains(allowlistArg, "synthetic_widget_ready") || !strings.Contains(allowlistArg, "karpenter_nodepool_status_nodes") {
		t.Errorf("allowlist %q does not union both sets", allowlistArg)
	}
	if got := dep.Spec.Template.Annotations[crsConfigHashAnnotation]; got != rendered.configHash {
		t.Errorf("hash annotation = %q, want %q", got, rendered.configHash)
	}
	if !strings.Contains(rendered.crsConfig, "kind: Widget") || !strings.Contains(rendered.crsConfig, "kind: NodeClaim") {
		t.Errorf("combined config lacks a kind:\n%s", rendered.crsConfig)
	}
	// One Deployment serves both sets: the render runs once and yields one
	// resource list holding all selected kinds.
	if want := 4; countKinds(rendered.crsConfig) != want {
		t.Errorf("combined config holds %d kinds, want %d", countKinds(rendered.crsConfig), want)
	}
}

// countKinds counts the resource declarations in a rendered config.
func countKinds(crsConfig string) int {
	return strings.Count(crsConfig, "groupVersionKind:")
}

// TestLabelSelector pins the informer selector: it matches both
// collectors and nothing else.
func TestLabelSelector(t *testing.T) {
	selector, err := labels.Parse(LabelSelector)
	if err != nil {
		t.Fatalf("failed to parse LabelSelector %q: %v", LabelSelector, err)
	}
	for _, name := range []string{resourceName, secondaryResourceName} {
		if !selector.Matches(labels.Set{labelApp: name}) {
			t.Errorf("LabelSelector %q does not match %q", LabelSelector, name)
		}
	}
	if selector.Matches(labels.Set{labelApp: "something-else"}) {
		t.Errorf("LabelSelector %q matches a foreign name", LabelSelector)
	}
}

// TestSpecPathValidation pins which spec paths are valid.
func TestSpecPathValidation(t *testing.T) {
	valid := [][]string{
		{"autoNode", "provisionerConfig", "name"},
		{"clusterID"},
	}
	for _, path := range valid {
		if err := validateSpecPath(path); err != nil {
			t.Errorf("validateSpecPath(%v) error: %v", path, err)
		}
	}
	invalid := []struct {
		path    []string
		wantErr string
	}{
		{nil, "path is empty"},
		{[]string{"bogus"}, "does not exist"},
		{[]string{"autoNode"}, "does not end in a string field"},
		{[]string{"autoNode", "provisionerConfig"}, "does not end in a string field"},
	}
	for _, tt := range invalid {
		err := validateSpecPath(tt.path)
		if err == nil {
			t.Errorf("validateSpecPath(%v) succeeded, want error", tt.path)
			continue
		}
		if !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("error %q does not contain %q", err.Error(), tt.wantErr)
		}
	}
}

// TestSpecMatchesPath pins the runtime selector evaluation, including the
// missing-field and nil-pointer cases.
func TestSpecMatchesPath(t *testing.T) {
	match, err := specMatchesPath(autoNodeKarpenterSpec(), []string{"autoNode", "provisionerConfig", "name"}, "Karpenter")
	if err != nil || !match {
		t.Errorf("Karpenter spec match = %t, err = %v; want true, nil", match, err)
	}
	match, err = specMatchesPath(hypershiftv1beta1.HostedControlPlaneSpec{}, []string{"autoNode", "provisionerConfig", "name"}, "Karpenter")
	if err != nil {
		t.Fatalf("old HCP data returned an error: %v", err)
	}
	if match {
		t.Error("old HCP data selected the karpenter set")
	}

	type inner struct {
		Name string `json:"name"`
	}
	type outer struct {
		Inner *inner `json:"inner"`
	}
	var nilPointer outer
	match, err = specMatchesPath(nilPointer, []string{"inner", "name"}, "x")
	if err != nil || match {
		t.Errorf("nil pointer match = %t, err = %v; want false, nil", match, err)
	}

	// An invalid path is an error, not a deselection.
	if _, err := specMatchesPath(hypershiftv1beta1.HostedControlPlaneSpec{}, []string{"bogus"}, "x"); err == nil {
		t.Error("an invalid path returned no error")
	}
}

// TestSecondaryCollectorHasNoBaseFamilies proves that only the secondary
// configuration declares the four Karpenter families. The base collector
// keeps the upstream shape.
func TestSecondaryCollectorHasNoBaseFamilies(t *testing.T) {
	for _, base := range strings.Split(metricAllowlist(), ",") {
		if strings.Contains(base, "karpenter") {
			t.Errorf("base allowlist contains the Karpenter family %q", base)
		}
	}
	if strings.Contains(customResourceStateConfig, "karpenter") {
		t.Error("base custom resource state config declares Karpenter resources")
	}
	rendered, err := renderSecondaryCollector([]resourceSet{embeddedKarpenterEntry(t)})
	if err != nil {
		t.Fatalf("renderSecondaryCollector() error: %v", err)
	}
	if got := strings.Count(rendered.allowlist, "karpenter"); got != 4 {
		t.Errorf("secondary allowlist holds %d Karpenter families, want 4: %q", got, rendered.allowlist)
	}
}
