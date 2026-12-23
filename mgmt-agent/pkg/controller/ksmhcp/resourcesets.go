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
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"sync"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	appsac "k8s.io/client-go/applyconfigurations/apps/v1"
	coreac "k8s.io/client-go/applyconfigurations/core/v1"
	metaac "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/yaml"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

// Names of the secondary, cluster-scoped collector objects.
const (
	// secondaryResourceName names the secondary collector Deployment,
	// Service, and ServiceMonitor.
	secondaryResourceName = "kube-state-metrics-hcp-cluster"

	// secondaryConfigMapName carries the rendered custom resource state
	// configuration of the secondary collector.
	secondaryConfigMapName = secondaryResourceName + "-crs-config"

	// crsConfigHashAnnotation holds the SHA-256 of the rendered custom
	// resource state bytes. A change rolls the secondary Pod.
	crsConfigHashAnnotation = "aro-hcp.azure.com/crs-config-hash"
)

// maxGroupAlternatives caps the enumeration of a leading family group.
// A group of plain owned families stays far below this bound.
const maxGroupAlternatives = 1024

// metricNameRE is the Prometheus metric name grammar.
var metricNameRE = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)

// labelNameRE is the Prometheus label name grammar.
var labelNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// dnsLabelRE matches one lowercase DNS label.
var dnsLabelRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// protectedRelabelLabels carry routing or identity state. Catalog rules
// must never write them.
var protectedRelabelLabels = sets.New(
	"microsoft_metrics_include_label",
	"hostedcontrolplane",
	"_id",
	"resource_id",
)

// reservedBaseResourcePairs are group/plural pairs the base collector
// already watches. A catalog entry must not watch them under any version,
// kind, or metric prefix.
var reservedBaseResourcePairs = sets.New(
	serializeGroupPlural("", "nodes"),
	serializeGroupPlural("operator.openshift.io", "ingresscontrollers"),
)

func serializeGroupPlural(group, plural string) string {
	return group + "/" + plural
}

//go:embed resourcesets/*.yaml
var resourceSetFS embed.FS

// defaultResourceSetCatalog loads the embedded catalog once per process.
// It stores the error, so an invalid catalog fails every reconcile loudly.
var defaultResourceSetCatalog = sync.OnceValues(func() (*resourceSetCatalog, error) {
	return loadResourceSetCatalog(resourceSetFS)
})

// resourceSetCatalog is the validated set of embedded resource set entries.
type resourceSetCatalog struct {
	// entries is sorted by ID, so selection and rendering are deterministic.
	entries []resourceSet
}

// resourceSet is one reviewed catalog entry.
type resourceSet struct {
	ID             string
	Select         setSelector
	Resources      []resourceSetResource
	Families       []string
	MarkerLabel    string
	RelabelConfigs []monitoringv1.RelabelConfig
}

// setSelector selects the HCPs an entry applies to.
type setSelector struct {
	// All selects every HCP.
	All bool
	// SpecEquals matches one scalar string under the HCP spec.
	SpecEquals specEqualsSelector
}

type specEqualsSelector struct {
	Path  []string
	Value string
}

type resourceSetResource struct {
	Scope string
	CRS   crsResource
}

// setSelectorYAML is the on-disk selector shape.
type setSelectorYAML struct {
	All        *bool                   `json:"all"`
	SpecEquals *specEqualsSelectorYAML `json:"specEquals"`
}

type specEqualsSelectorYAML struct {
	Path  []string `json:"path"`
	Value string   `json:"value"`
}

// resourceSetYAML is the on-disk entry shape.
type resourceSetYAML struct {
	ID                string                    `json:"id"`
	Select            setSelectorYAML           `json:"select"`
	Resources         []resourceSetResourceYAML `json:"resources"`
	MetricRelabelings []relabelRuleYAML         `json:"metricRelabelings"`
}

type resourceSetResourceYAML struct {
	Scope string      `json:"scope"`
	CRS   crsResource `json:"crs"`
}

// crsResource is one kube-state-metrics custom resource state resource.
// ResourcePlural is validation-only. It never enters the rendered YAML.
type crsResource struct {
	GroupVersionKind crsGroupVersionKind `json:"groupVersionKind"`
	ResourcePlural   string              `json:"resourcePlural"`
	MetricNamePrefix string              `json:"metricNamePrefix"`
	LabelsFromPath   map[string][]string `json:"labelsFromPath"`
	Metrics          []crsMetric         `json:"metrics"`
}

type crsGroupVersionKind struct {
	Group   string `json:"group"`
	Version string `json:"version"`
	Kind    string `json:"kind"`
}

type crsMetric struct {
	Name string  `json:"name"`
	Help string  `json:"help"`
	Each crsEach `json:"each"`
}

type crsEach struct {
	Type     string       `json:"type"`
	Info     *crsInfo     `json:"info,omitempty"`
	Gauge    *crsGauge    `json:"gauge,omitempty"`
	StateSet *crsStateSet `json:"stateSet,omitempty"`
}

type crsInfo struct {
	LabelsFromPath map[string][]string `json:"labelsFromPath,omitempty"`
}

type crsGauge struct {
	Path           []string            `json:"path"`
	LabelsFromPath map[string][]string `json:"labelsFromPath,omitempty"`
	ValueFrom      []string            `json:"valueFrom,omitempty"`
}

type crsStateSet struct {
	Path      []string `json:"path"`
	LabelName string   `json:"labelName"`
	List      []string `json:"list"`
}

// crsResourceRender is the rendered resource shape. It omits the
// validation-only fields and the empty optional fields.
type crsResourceRender struct {
	GroupVersionKind crsGroupVersionKind `json:"groupVersionKind"`
	MetricNamePrefix string              `json:"metricNamePrefix"`
	LabelsFromPath   map[string][]string `json:"labelsFromPath,omitempty"`
	Metrics          []crsMetric         `json:"metrics"`
}

// relabelRuleYAML is the on-disk rule shape.
type relabelRuleYAML struct {
	SourceLabels []string `json:"sourceLabels"`
	Separator    *string  `json:"separator"`
	TargetLabel  string   `json:"targetLabel"`
	Regex        string   `json:"regex"`
	Replacement  *string  `json:"replacement"`
	Action       string   `json:"action"`
}

// loadResourceSetCatalog reads and validates every entry below
// resourcesets/ in fsys. It rejects invalid data loudly. It never returns
// a catalog that silently selects nothing.
func loadResourceSetCatalog(fsys fs.FS) (*resourceSetCatalog, error) {
	files, err := fs.ReadDir(fsys, "resourcesets")
	if err != nil {
		return nil, fmt.Errorf("failed to read the resource set catalog: %w", err)
	}
	slices.SortFunc(files, func(a, b fs.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})

	seenIDs := sets.New[string]()
	seenGroupPlurals := sets.New[string]()
	seenFamilies := sets.New[string]()
	seenMarkers := sets.New[string]()
	catalog := &resourceSetCatalog{}
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".yaml") {
			return nil, fmt.Errorf("unexpected catalog file %q: only .yaml entries are allowed", file.Name())
		}
		fileName := strings.TrimSuffix(file.Name(), ".yaml")

		data, err := fs.ReadFile(fsys, "resourcesets/"+file.Name())
		if err != nil {
			return nil, fmt.Errorf("%s: failed to read the entry: %w", file.Name(), err)
		}
		var raw resourceSetYAML
		// Strict decoding rejects unknown fields and duplicate YAML keys.
		if err := yaml.UnmarshalStrict(data, &raw); err != nil {
			return nil, fmt.Errorf("%s: failed to decode the entry: %w", file.Name(), err)
		}

		entry, err := validateResourceSet(raw, fileName)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file.Name(), err)
		}
		if seenIDs.Has(entry.ID) {
			return nil, fmt.Errorf("%s: duplicate resource set id %q", file.Name(), entry.ID)
		}
		seenIDs.Insert(entry.ID)
		for _, res := range entry.Resources {
			pair := serializeGroupPlural(res.CRS.GroupVersionKind.Group, res.CRS.ResourcePlural)
			if seenGroupPlurals.Has(pair) {
				return nil, fmt.Errorf("%s: duplicate watch for %s", file.Name(), pair)
			}
			seenGroupPlurals.Insert(pair)
		}
		for _, family := range entry.Families {
			if seenFamilies.Has(family) {
				return nil, fmt.Errorf("%s: duplicate metric family %q", file.Name(), family)
			}
			seenFamilies.Insert(family)
		}
		if entry.MarkerLabel != "" {
			if seenMarkers.Has(entry.MarkerLabel) {
				return nil, fmt.Errorf("%s: marker label %q is already reserved by another set", file.Name(), entry.MarkerLabel)
			}
			seenMarkers.Insert(entry.MarkerLabel)
		}
		catalog.entries = append(catalog.entries, entry)
	}
	if len(catalog.entries) == 0 {
		return nil, errors.New("the resource set catalog is empty")
	}
	return catalog, nil
}

// Select returns the entries whose selector matches spec. Selection is
// independent per entry. The entries stay sorted by ID.
func (cat *resourceSetCatalog) Select(spec hypershiftv1beta1.HostedControlPlaneSpec) ([]resourceSet, error) {
	var selected []resourceSet
	for _, entry := range cat.entries {
		match, err := entry.Selects(spec)
		if err != nil {
			return nil, err
		}
		if match {
			selected = append(selected, entry)
		}
	}
	return selected, nil
}

// Selects reports whether the entry applies to the given HCP spec.
func (e resourceSet) Selects(spec hypershiftv1beta1.HostedControlPlaneSpec) (bool, error) {
	if e.Select.All {
		return true, nil
	}
	return specMatchesPath(spec, e.Select.SpecEquals.Path, e.Select.SpecEquals.Value)
}

// validateResourceSet validates one entry and converts it to its runtime
// form.
func validateResourceSet(raw resourceSetYAML, fileName string) (resourceSet, error) {
	entry := resourceSet{ID: raw.ID}

	if raw.ID == "" {
		return entry, errors.New("id is required")
	}
	if !dnsLabelRE.MatchString(raw.ID) {
		return entry, fmt.Errorf("id %q is not a DNS label", raw.ID)
	}
	if raw.ID != fileName {
		return entry, fmt.Errorf("id %q must match the file name %q", raw.ID, fileName)
	}

	// Selector: exactly one of all or specEquals.
	if (raw.Select.All == nil) == (raw.Select.SpecEquals == nil) {
		return entry, fmt.Errorf("select must set exactly one of all or specEquals")
	}
	switch {
	case raw.Select.All != nil:
		if !*raw.Select.All {
			return entry, errors.New("select.all must be true when set")
		}
		entry.Select.All = true
	default:
		if len(raw.Select.SpecEquals.Path) == 0 {
			return entry, errors.New("select.specEquals.path is required")
		}
		if raw.Select.SpecEquals.Value == "" {
			return entry, errors.New("select.specEquals.value is required")
		}
		if err := validateSpecPath(raw.Select.SpecEquals.Path); err != nil {
			return entry, fmt.Errorf("invalid select.specEquals.path: %w", err)
		}
		entry.Select.SpecEquals = specEqualsSelector{
			Path:  raw.Select.SpecEquals.Path,
			Value: raw.Select.SpecEquals.Value,
		}
	}

	if len(raw.Resources) == 0 {
		return entry, errors.New("resources must not be empty")
	}
	baseFamilies := baseAndSyntheticFamilies()
	for i, res := range raw.Resources {
		if res.Scope != "Cluster" {
			return entry, fmt.Errorf("resources[%d].scope must be Cluster, got %q", i, res.Scope)
		}
		if err := validateCRSResource(res.CRS); err != nil {
			return entry, fmt.Errorf("resources[%d].crs: %w", i, err)
		}
		for _, family := range resourceFamilies(res.CRS) {
			if baseFamilies.Has(family) || strings.HasPrefix(family, "scrape_") {
				return entry, fmt.Errorf("metric family %q collides with a base or synthetic family", family)
			}
			if slices.Contains(entry.Families, family) {
				return entry, fmt.Errorf("duplicate metric family %q", family)
			}
			entry.Families = append(entry.Families, family)
		}
		entry.Resources = append(entry.Resources, resourceSetResource(res))
	}

	marker, err := markerLabelOf(raw.MetricRelabelings)
	if err != nil {
		return entry, err
	}
	entry.MarkerLabel = marker
	for i, rule := range raw.MetricRelabelings {
		converted, err := validateRelabelRule(rule, entry.Families, marker)
		if err != nil {
			return entry, fmt.Errorf("metricRelabelings[%d]: %w", i, err)
		}
		entry.RelabelConfigs = append(entry.RelabelConfigs, converted)
	}
	return entry, nil
}

// validateCRSResource validates one custom resource state declaration.
func validateCRSResource(crs crsResource) error {
	// The reserved check runs first. It must catch the base pairs even
	// before the empty-group rejection, so the message names the conflict.
	pair := serializeGroupPlural(crs.GroupVersionKind.Group, crs.ResourcePlural)
	if reservedBaseResourcePairs.Has(pair) {
		return fmt.Errorf("watches %s, which the base collector already watches", pair)
	}
	if crs.GroupVersionKind.Group == "" {
		return errors.New("groupVersionKind.group is required and must not be empty")
	}
	if crs.GroupVersionKind.Version == "" {
		return errors.New("groupVersionKind.version is required")
	}
	if crs.GroupVersionKind.Kind == "" {
		return errors.New("groupVersionKind.kind is required")
	}
	if crs.ResourcePlural == "" {
		return errors.New("resourcePlural is required")
	}
	if strings.ContainsAny(crs.ResourcePlural, "*;") {
		return fmt.Errorf("resourcePlural %q must not contain wildcard or separator characters", crs.ResourcePlural)
	}
	if crs.MetricNamePrefix == "" {
		return errors.New("metricNamePrefix is required")
	}
	if !metricNameRE.MatchString(crs.MetricNamePrefix) {
		return fmt.Errorf("metricNamePrefix %q is not a valid metric name prefix", crs.MetricNamePrefix)
	}
	if len(crs.Metrics) == 0 {
		return errors.New("metrics must not be empty")
	}
	for i, metric := range crs.Metrics {
		if metric.Name == "" {
			return fmt.Errorf("metrics[%d].name is required", i)
		}
		if !metricNameRE.MatchString(metric.Name) {
			return fmt.Errorf("metrics[%d].name %q is not a valid metric name", i, metric.Name)
		}
		if metric.Help == "" {
			return fmt.Errorf("metrics[%d].help is required", i)
		}
		switch metric.Each.Type {
		case "Info":
			if metric.Each.Info == nil {
				return fmt.Errorf("metrics[%d].each.info is required for type Info", i)
			}
		case "Gauge":
			if metric.Each.Gauge == nil {
				return fmt.Errorf("metrics[%d].each.gauge is required for type Gauge", i)
			}
		case "StateSet":
			if metric.Each.StateSet == nil {
				return fmt.Errorf("metrics[%d].each.stateSet is required for type StateSet", i)
			}
		default:
			return fmt.Errorf("metrics[%d].each.type %q is not one of Info, Gauge, StateSet", i, metric.Each.Type)
		}
	}
	return nil
}

// resourceFamilies derives the exact metric families of one resource.
func resourceFamilies(crs crsResource) []string {
	families := make([]string, 0, len(crs.Metrics))
	for _, metric := range crs.Metrics {
		families = append(families, crs.MetricNamePrefix+"_"+metric.Name)
	}
	return families
}

// baseAndSyntheticFamilies returns the metric names the base collector or
// the scrape itself can emit. A catalog family must not collide with them.
func baseAndSyntheticFamilies() sets.Set[string] {
	families := sets.New(strings.Split(metricAllowlist(), ",")...)
	families.Insert("up")
	return families
}

// markerLabelOf reserves the set-private temporary label. Every replace
// and labeldrop rule of one entry must use the same marker.
func markerLabelOf(rules []relabelRuleYAML) (string, error) {
	marker := ""
	for i, rule := range rules {
		candidate := ""
		switch rule.Action {
		case "replace":
			candidate = rule.TargetLabel
		case "labeldrop":
			candidate = rule.Regex
		case "drop":
			continue
		default:
			return "", fmt.Errorf("metricRelabelings[%d]: action %q is not one of drop, replace, labeldrop", i, rule.Action)
		}
		if candidate == "" {
			return "", fmt.Errorf("metricRelabelings[%d]: action %q requires a marker label", i, rule.Action)
		}
		if marker == "" {
			marker = candidate
		} else if marker != candidate {
			return "", fmt.Errorf("metricRelabelings[%d]: marker %q does not match %q; one entry has one marker", i, candidate, marker)
		}
	}
	if marker != "" {
		if !strings.HasPrefix(marker, "__tmp_") {
			return "", fmt.Errorf("marker label %q must start with __tmp_", marker)
		}
		if !labelNameRE.MatchString(marker) {
			return "", fmt.Errorf("marker label %q is not a valid label name", marker)
		}
	}
	return marker, nil
}

// validateRelabelRule validates one rule against the entry's owned
// families and marker, then converts it to its ServiceMonitor form.
func validateRelabelRule(rule relabelRuleYAML, owned []string, marker string) (monitoringv1.RelabelConfig, error) {
	if protectedRelabelLabels.Has(rule.TargetLabel) {
		return monitoringv1.RelabelConfig{}, fmt.Errorf("targetLabel %q carries routing or identity state and must not change", rule.TargetLabel)
	}
	converted := monitoringv1.RelabelConfig{
		SourceLabels: toLabelNames(rule.SourceLabels),
		TargetLabel:  rule.TargetLabel,
		Regex:        rule.Regex,
		Replacement:  rule.Replacement,
		Action:       rule.Action,
	}
	switch rule.Action {
	case "drop", "replace":
		if rule.Separator != nil {
			return monitoringv1.RelabelConfig{}, errors.New("separator must stay unset so Prometheus uses the default \";\"")
		}
		if len(rule.SourceLabels) == 0 || rule.SourceLabels[0] != "__name__" {
			return monitoringv1.RelabelConfig{}, errors.New("sourceLabels must start with __name__")
		}
		if err := validateFamilyRegex(rule.Regex, owned); err != nil {
			return monitoringv1.RelabelConfig{}, err
		}
		if rule.Action == "replace" {
			if rule.TargetLabel != marker {
				return monitoringv1.RelabelConfig{}, fmt.Errorf("targetLabel %q must be the set marker %q", rule.TargetLabel, marker)
			}
			if rule.Replacement == nil {
				return monitoringv1.RelabelConfig{}, errors.New("replacement is required for replace")
			}
			if strings.Contains(*rule.Replacement, "$") {
				return monitoringv1.RelabelConfig{}, errors.New("replacement must be literal text without \"$\" references")
			}
		}
	case "labeldrop":
		if rule.Regex != marker {
			return monitoringv1.RelabelConfig{}, fmt.Errorf("regex %q must be the exact set marker %q", rule.Regex, marker)
		}
		parsed, err := syntax.Parse(rule.Regex, syntax.Perl)
		if err != nil || parsed.Op != syntax.OpLiteral {
			return monitoringv1.RelabelConfig{}, fmt.Errorf("regex %q must be one literal marker name", rule.Regex)
		}
	default:
		return monitoringv1.RelabelConfig{}, fmt.Errorf("action %q is not one of drop, replace, labeldrop", rule.Action)
	}
	return converted, nil
}

func toLabelNames(names []string) []monitoringv1.LabelName {
	out := make([]monitoringv1.LabelName, 0, len(names))
	for _, name := range names {
		out = append(out, monitoringv1.LabelName(name))
	}
	return out
}

// validateFamilyRegex guards one raw drop or replace regex. It parses the
// raw expression alone, before any Prometheus wrapper, and inspects the
// parse tree. The regex must start with an owned family, then a literal
// ";" on every path. The guard rejects unbalanced input, top-level
// alternation, case folding, and any other unverified prefix. Only after
// the raw expression passes does it compile the production wrapper.
func validateFamilyRegex(raw string, owned []string) error {
	parsed, err := syntax.Parse(raw, syntax.Perl)
	if err != nil {
		return fmt.Errorf("regex %q does not parse: %w", raw, err)
	}
	if hasFoldCase(parsed) {
		return fmt.Errorf("regex %q enables case-insensitive matching; families are case-sensitive", raw)
	}
	ownedSet := sets.New(owned...)
	switch parsed.Op {
	case syntax.OpLiteral:
		s := string(parsed.Rune)
		family, ok := ownedLiteralPrefix(s, ownedSet)
		if !ok || s == family {
			return notOwnedFamilyError(raw, ownedSet)
		}
	case syntax.OpConcat:
		if err := validateConcatPrefix(parsed, raw, ownedSet); err != nil {
			return err
		}
	case syntax.OpAlternate:
		return fmt.Errorf("regex %q: top-level alternation is not allowed", raw)
	default:
		return notOwnedFamilyError(raw, ownedSet)
	}
	if _, err := regexp.Compile("^(?s:" + raw + ")$"); err != nil {
		return fmt.Errorf("regex %q does not compile under the Prometheus wrapper: %w", raw, err)
	}
	return nil
}

// validateConcatPrefix validates the leading family expression of a
// concatenation and the literal ";" that must follow it.
func validateConcatPrefix(parsed *syntax.Regexp, raw string, owned sets.Set[string]) error {
	head := parsed.Sub[0]
	switch head.Op {
	case syntax.OpLiteral:
		s := string(head.Rune)
		family, ok := ownedLiteralPrefix(s, owned)
		if !ok {
			return notOwnedFamilyError(raw, owned)
		}
		if s == family {
			// The family stands alone. The next element must carry the separator.
			if len(parsed.Sub) < 2 || !literalStartsWith(parsed.Sub[1], ';') {
				return fmt.Errorf("regex %q: a literal \";\" must follow the family %q", raw, family)
			}
		}
		return nil
	case syntax.OpCapture:
		strs, err := enumerateFinite(head.Sub[0], maxGroupAlternatives)
		if err != nil {
			return fmt.Errorf("regex %q: the leading group must list literal owned families: %w", raw, err)
		}
		for _, s := range strs {
			if !owned.Has(s) {
				return fmt.Errorf("regex %q: the leading group matches %q, which this set does not own", raw, s)
			}
		}
		canonical, err := syntax.Parse("("+strings.Join(strs, "|")+")", syntax.Perl)
		if err != nil || canonical.String() != head.String() {
			return fmt.Errorf("regex %q: the leading group does not match the canonical parse of its owned families", raw)
		}
		if len(parsed.Sub) < 2 || !literalStartsWith(parsed.Sub[1], ';') {
			return fmt.Errorf("regex %q: a literal \";\" must follow the family group", raw)
		}
		return nil
	default:
		return notOwnedFamilyError(raw, owned)
	}
}

// ownedLiteralPrefix reports whether s starts with an owned family. The
// next rune must be ";" unless s equals the family exactly.
func ownedLiteralPrefix(s string, owned sets.Set[string]) (string, bool) {
	for family := range owned {
		if s == family {
			return family, true
		}
		if strings.HasPrefix(s, family) && len(s) > len(family) && s[len(family)] == ';' {
			return family, true
		}
	}
	return "", false
}

func literalStartsWith(node *syntax.Regexp, sep rune) bool {
	return node.Op == syntax.OpLiteral && len(node.Rune) > 0 && node.Rune[0] == sep
}

func notOwnedFamilyError(raw string, owned sets.Set[string]) error {
	return fmt.Errorf("regex %q must start with an owned family of this set followed by \";\"; owned: %v", raw, sets.List(owned))
}

// hasFoldCase reports whether any node folds case.
func hasFoldCase(node *syntax.Regexp) bool {
	if node.Flags&syntax.FoldCase != 0 {
		return true
	}
	for _, sub := range node.Sub {
		if hasFoldCase(sub) {
			return true
		}
	}
	return false
}

// enumerateFinite lists every string the node can match. It permits only
// literals, single-rune character classes, concatenations, and
// alternations. It rejects unbounded or hidden constructs.
func enumerateFinite(node *syntax.Regexp, cap int) ([]string, error) {
	switch node.Op {
	case syntax.OpLiteral:
		return []string{string(node.Rune)}, nil
	case syntax.OpCharClass:
		out := []string{}
		for i := 0; i+1 < len(node.Rune); i += 2 {
			lo, hi := node.Rune[i], node.Rune[i+1]
			if hi-lo > rune(cap) {
				return nil, fmt.Errorf("character class spans %d runes", hi-lo)
			}
			for r := lo; r <= hi; r++ {
				if len(out) >= cap {
					return nil, fmt.Errorf("more than %d alternatives", cap)
				}
				out = append(out, string(r))
			}
		}
		return out, nil
	case syntax.OpConcat:
		results := []string{""}
		for _, sub := range node.Sub {
			strs, err := enumerateFinite(sub, cap)
			if err != nil {
				return nil, err
			}
			var next []string
			for _, prefix := range results {
				for _, s := range strs {
					if len(next) >= cap {
						return nil, fmt.Errorf("more than %d alternatives", cap)
					}
					next = append(next, prefix+s)
				}
			}
			results = next
		}
		return results, nil
	case syntax.OpAlternate:
		out := []string{}
		for _, sub := range node.Sub {
			strs, err := enumerateFinite(sub, cap)
			if err != nil {
				return nil, err
			}
			if len(out)+len(strs) > cap {
				return nil, fmt.Errorf("more than %d alternatives", cap)
			}
			out = append(out, strs...)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("operator %v is not a literal construct", node.Op)
	}
}

// validateSpecPath checks that path addresses a string field of the
// supported HostedControlPlane spec. It uses the versioned JSON field
// names.
func validateSpecPath(path []string) error {
	if len(path) == 0 {
		return errors.New("path is empty")
	}
	t := reflect.TypeOf(hypershiftv1beta1.HostedControlPlaneSpec{})
	for i, name := range path {
		for t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct {
			return fmt.Errorf("path element %d (%q): %s is not a struct", i, name, t)
		}
		field, ok := fieldByJSONName(t, name)
		if !ok {
			return fmt.Errorf("path element %d (%q) does not exist in %s", i, name, t)
		}
		if i == len(path)-1 {
			if field.Type.Kind() != reflect.String {
				return fmt.Errorf("path %v does not end in a string field", path)
			}
			return nil
		}
		t = field.Type
	}
	return nil
}

// specMatchesPath walks spec along path and compares the string it finds.
// A nil pointer selects nothing. An invalid path is an error, not a
// deselection.
func specMatchesPath(spec any, path []string, want string) (bool, error) {
	v := reflect.ValueOf(spec)
	for _, name := range path {
		for v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return false, nil
			}
			v = v.Elem()
		}
		if v.Kind() != reflect.Struct {
			return false, fmt.Errorf("selector path %v does not resolve in %T", path, spec)
		}
		field, ok := fieldByJSONName(v.Type(), name)
		if !ok {
			return false, fmt.Errorf("selector path %v does not resolve in %T", path, spec)
		}
		v = v.FieldByIndex(field.Index)
	}
	if v.Kind() != reflect.String {
		return false, fmt.Errorf("selector path %v does not end in a string field of %T", path, spec)
	}
	return v.String() == want, nil
}

// fieldByJSONName finds a struct field by its JSON name.
func fieldByJSONName(t reflect.Type, name string) (reflect.StructField, bool) {
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if field.PkgPath != "" {
			continue
		}
		jsonName := strings.Split(field.Tag.Get("json"), ",")[0]
		if jsonName == "" {
			jsonName = field.Name
		}
		if jsonName == name {
			return field, true
		}
	}
	return reflect.StructField{}, false
}

// secondaryCollectorConfig is the rendered state of the secondary
// collector for one HCP.
type secondaryCollectorConfig struct {
	// entries are the selected sets, sorted by ID.
	entries []resourceSet
	// families are the derived metric families, sorted and unique.
	families []string
	// crsConfig is the canonical custom resource state YAML.
	crsConfig string
	// allowlist is the --metric-allowlist argument value.
	allowlist string
	// relabelings are the retention rules, in sorted set order and
	// declared rule order.
	relabelings []monitoringv1.RelabelConfig
	// configHash is the SHA-256 of crsConfig.
	configHash string
}

// renderSecondaryCollector combines the selected entries into the
// configuration of one secondary collector. Entry order is the sorted ID
// order, so the output does not depend on catalog file order.
func renderSecondaryCollector(selected []resourceSet) (*secondaryCollectorConfig, error) {
	if len(selected) == 0 {
		return nil, errors.New("cannot render a secondary collector without selected sets")
	}
	sorted := slices.Clone(selected)
	slices.SortFunc(sorted, func(a, b resourceSet) int {
		return strings.Compare(a.ID, b.ID)
	})

	config := &secondaryCollectorConfig{entries: sorted}
	var resources []crsResourceRender
	for _, entry := range sorted {
		for _, res := range entry.Resources {
			resources = append(resources, crsResourceRender{
				GroupVersionKind: res.CRS.GroupVersionKind,
				MetricNamePrefix: res.CRS.MetricNamePrefix,
				LabelsFromPath:   res.CRS.LabelsFromPath,
				Metrics:          res.CRS.Metrics,
			})
		}
		config.families = append(config.families, entry.Families...)
		config.relabelings = append(config.relabelings, entry.RelabelConfigs...)
	}
	slices.Sort(config.families)
	if len(config.families) == 0 {
		return nil, errors.New("the selected sets declare no metric families; refusing an empty allowlist")
	}
	config.allowlist = strings.Join(config.families, ",")

	var document struct {
		Spec struct {
			Resources []crsResourceRender `json:"resources"`
		} `json:"spec"`
	}
	document.Spec.Resources = resources
	crsConfig, err := yaml.Marshal(&document)
	if err != nil {
		return nil, fmt.Errorf("failed to render the custom resource state config: %w", err)
	}
	config.crsConfig = string(crsConfig)
	sum := sha256.Sum256([]byte(config.crsConfig))
	config.configHash = hex.EncodeToString(sum[:])
	return config, nil
}

// buildSecondaryConfigMap builds the ConfigMap that holds the rendered
// custom resource state configuration.
func buildSecondaryConfigMap(namespace string, ownerRef metav1.OwnerReference, config *secondaryCollectorConfig) *coreac.ConfigMapApplyConfiguration {
	return coreac.ConfigMap(secondaryConfigMapName, namespace).
		WithLabels(map[string]string{labelApp: secondaryResourceName}).
		WithOwnerReferences(metaac.OwnerReference().
			WithAPIVersion(ownerRef.APIVersion).
			WithKind(ownerRef.Kind).
			WithName(ownerRef.Name).
			WithUID(ownerRef.UID)).
		WithData(map[string]string{
			"config.yaml": config.crsConfig,
		})
}

// buildSecondaryDeployment builds the secondary, cluster-scoped collector.
// It carries no native resources and no namespace flag, so its custom
// resource watches use root-scoped API paths.
func buildSecondaryDeployment(namespace, ksmImage, kubeconfigSecretName, kubeconfigKey string, ownerRef metav1.OwnerReference, config *secondaryCollectorConfig) *appsac.DeploymentApplyConfiguration {
	return appsac.Deployment(secondaryResourceName, namespace).
		WithLabels(map[string]string{labelApp: secondaryResourceName}).
		WithOwnerReferences(metaac.OwnerReference().
			WithAPIVersion(ownerRef.APIVersion).
			WithKind(ownerRef.Kind).
			WithName(ownerRef.Name).
			WithUID(ownerRef.UID)).
		WithSpec(appsac.DeploymentSpec().
			WithReplicas(1).
			WithSelector(metaac.LabelSelector().
				WithMatchLabels(map[string]string{labelApp: secondaryResourceName})).
			WithTemplate(coreac.PodTemplateSpec().
				WithAnnotations(map[string]string{crsConfigHashAnnotation: config.configHash}).
				WithLabels(map[string]string{labelApp: secondaryResourceName}).
				WithSpec(coreac.PodSpec().
					WithContainers(coreac.Container().
						WithName("kube-state-metrics").
						WithImage(ksmImage).
						WithArgs(
							// No --resources and no --namespaces: the collector
							// runs custom resource state only, and its kinds are
							// cluster-scoped. A namespace flag would force
							// namespaced API paths and break the watches.
							"--kubeconfig=/opt/k8s/.kube/config",
							"--metric-allowlist="+config.allowlist,
							"--custom-resource-state-config-file=/etc/customresourcestate/config.yaml",
							"--custom-resource-state-only",
						).
						WithPorts(
							coreac.ContainerPort().
								WithName("http-metrics").
								WithContainerPort(8080).
								WithProtocol(corev1.ProtocolTCP),
							coreac.ContainerPort().
								WithName("telemetry").
								WithContainerPort(8081).
								WithProtocol(corev1.ProtocolTCP),
						).
						WithLivenessProbe(coreac.Probe().
							WithHTTPGet(coreac.HTTPGetAction().
								WithPath("/livez").
								WithPort(intstr.FromString("http-metrics"))).
							WithInitialDelaySeconds(5).
							WithTimeoutSeconds(5)).
						WithReadinessProbe(coreac.Probe().
							WithHTTPGet(coreac.HTTPGetAction().
								WithPath("/readyz").
								WithPort(intstr.FromString("telemetry"))).
							WithInitialDelaySeconds(5).
							WithTimeoutSeconds(5)).
						WithResources(coreac.ResourceRequirements().
							WithRequests(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("10m"),
								corev1.ResourceMemory: resource.MustParse("64Mi"),
							}).
							WithLimits(corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("256Mi"),
							})).
						WithVolumeMounts(
							coreac.VolumeMount().
								WithName("kubeconfig").
								WithMountPath("/opt/k8s/.kube").
								WithReadOnly(true),
							// No subPath: the kubelet projects new bytes into a
							// running Pod, and the pinned KSM hot-reloads the file.
							coreac.VolumeMount().
								WithName("crs-config").
								WithMountPath("/etc/customresourcestate").
								WithReadOnly(true),
						).
						WithSecurityContext(coreac.SecurityContext().
							WithRunAsNonRoot(true).
							WithAllowPrivilegeEscalation(false).
							WithReadOnlyRootFilesystem(true).
							WithSeccompProfile(coreac.SeccompProfile().
								WithType(corev1.SeccompProfileTypeRuntimeDefault)).
							WithCapabilities(coreac.Capabilities().
								WithDrop(corev1.Capability("ALL"))))).
					WithAutomountServiceAccountToken(false).
					WithVolumes(
						coreac.Volume().
							WithName("kubeconfig").
							WithSecret(coreac.SecretVolumeSource().
								WithSecretName(kubeconfigSecretName).
								WithItems(coreac.KeyToPath().
									WithKey(kubeconfigKey).
									WithPath("config"))),
						coreac.Volume().
							WithName("crs-config").
							WithConfigMap(coreac.ConfigMapVolumeSource().
								WithName(secondaryConfigMapName)),
					).
					WithSecurityContext(coreac.PodSecurityContext().
						WithRunAsNonRoot(true).
						WithRunAsUser(65534).
						WithRunAsGroup(65534).
						WithFSGroup(65534).
						WithSeccompProfile(coreac.SeccompProfile().
							WithType(corev1.SeccompProfileTypeRuntimeDefault))))))
}

// buildSecondaryService builds the Service that exposes the secondary
// collector.
func buildSecondaryService(namespace string, ownerRef metav1.OwnerReference) *coreac.ServiceApplyConfiguration {
	return coreac.Service(secondaryResourceName, namespace).
		WithLabels(map[string]string{labelApp: secondaryResourceName}).
		WithOwnerReferences(metaac.OwnerReference().
			WithAPIVersion(ownerRef.APIVersion).
			WithKind(ownerRef.Kind).
			WithName(ownerRef.Name).
			WithUID(ownerRef.UID)).
		WithSpec(coreac.ServiceSpec().
			WithPorts(
				coreac.ServicePort().
					WithName("http-metrics").
					WithPort(8080).
					WithTargetPort(intstr.FromString("http-metrics")).
					WithProtocol(corev1.ProtocolTCP),
				coreac.ServicePort().
					WithName("telemetry").
					WithPort(8081).
					WithTargetPort(intstr.FromString("telemetry")).
					WithProtocol(corev1.ProtocolTCP),
			).
			WithSelector(map[string]string{labelApp: secondaryResourceName}))
}

// buildSecondaryServiceMonitor builds the ServiceMonitor of the secondary
// collector. It scrapes only the metrics port. The retention rules of the
// selected sets follow the fixed hostedcontrolplane label.
func buildSecondaryServiceMonitor(namespace, apiGroup string, ownerRef metav1.OwnerReference, config *secondaryCollectorConfig) (*unstructured.Unstructured, error) {
	sm := &monitoringv1.ServiceMonitor{
		TypeMeta: metav1.TypeMeta{
			APIVersion: apiGroup + "/v1",
			Kind:       "ServiceMonitor",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            secondaryResourceName,
			Namespace:       namespace,
			Labels:          map[string]string{labelApp: secondaryResourceName},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
		Spec: monitoringv1.ServiceMonitorSpec{
			Endpoints: []monitoringv1.Endpoint{
				{
					Port:     "http-metrics",
					Interval: "30s",
					// The routing label applies to synthetic series too.
					// See buildServiceMonitor for the reasoning.
					RelabelConfigs: []monitoringv1.RelabelConfig{
						{
							TargetLabel: "microsoft_metrics_include_label",
							Replacement: ptr.To("hcp"),
							Action:      "replace",
						},
					},
					MetricRelabelConfigs: append([]monitoringv1.RelabelConfig{
						{
							TargetLabel: "hostedcontrolplane",
							Replacement: ptr.To(namespace),
							Action:      "replace",
						},
					}, config.relabelings...),
				},
			},
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{labelApp: secondaryResourceName},
			},
			NamespaceSelector: monitoringv1.NamespaceSelector{
				MatchNames: []string{namespace},
			},
		},
	}

	data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(sm)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: data}, nil
}
