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

package metricgate

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"
)

// metricNamePattern is the classic Prometheus metric name syntax.
var metricNamePattern = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)

// Exemption declares that a metric (or every metric matching a regex) exists
// in production, so new or changed alerts may use it even though no rule on
// the base branch references it.
type Exemption struct {
	// Metric is an exact metric name. Exactly one of Metric and Regex is set.
	Metric string `json:"metric,omitempty"`
	// Regex is an RE2 expression that must match the whole metric name.
	Regex string `json:"regex,omitempty"`
	// Reason explains why the metric is known to exist in production.
	Reason string `json:"reason"`
	// Jira optionally references the tracking issue.
	Jira string `json:"jira,omitempty"`

	re *regexp.Regexp
}

func (e *Exemption) String() string {
	if e.Metric != "" {
		return "metric " + e.Metric
	}
	return "regex " + e.Regex
}

func (e *Exemption) matches(metric string) bool {
	if e.Metric != "" {
		return e.Metric == metric
	}
	return e.re.MatchString(metric)
}

type exemptionsFile struct {
	Exemptions []Exemption `json:"exemptions"`
}

// Exemptions is a parsed exemptions file. The nil value has no exemptions.
type Exemptions struct {
	source  string
	entries []Exemption
}

// ParseExemptions validates the content of an exemptions file. Unknown keys,
// entries without a reason, entries that set both or neither of metric and
// regex, invalid regexes and duplicate entries are errors. source is only
// used in messages.
func ParseExemptions(raw []byte, source string) (*Exemptions, error) {
	var file exemptionsFile
	if err := yaml.UnmarshalStrict(raw, &file); err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	var errs []error
	seen := map[string]bool{}
	for i := range file.Exemptions {
		e := &file.Exemptions[i]
		e.Metric = strings.TrimSpace(e.Metric)
		e.Regex = strings.TrimSpace(e.Regex)
		entry := fmt.Sprintf("%s: exemptions[%d]", source, i)
		switch {
		case e.Metric == "" && e.Regex == "":
			errs = append(errs, fmt.Errorf("%s: one of metric or regex is required", entry))
			continue
		case e.Metric != "" && e.Regex != "":
			errs = append(errs, fmt.Errorf("%s: set only one of metric or regex", entry))
			continue
		case e.Metric != "" && !metricNamePattern.MatchString(e.Metric):
			errs = append(errs, fmt.Errorf("%s: %q is not a valid metric name", entry, e.Metric))
			continue
		case e.Regex != "":
			re, err := regexp.Compile("^(?:" + e.Regex + ")$")
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: invalid regex %q: %w", entry, e.Regex, err))
				continue
			}
			e.re = re
		}
		if strings.TrimSpace(e.Reason) == "" {
			errs = append(errs, fmt.Errorf("%s (%s): reason is required", entry, e))
		}
		if seen[e.String()] {
			errs = append(errs, fmt.Errorf("%s: duplicate exemption for %s", entry, e))
		}
		seen[e.String()] = true
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return &Exemptions{source: source, entries: file.Exemptions}, nil
}

// Match returns the first exemption that covers metric, or nil.
func (e *Exemptions) Match(metric string) *Exemption {
	if e == nil {
		return nil
	}
	for i := range e.entries {
		if e.entries[i].matches(metric) {
			return &e.entries[i]
		}
	}
	return nil
}

// unneeded returns a warning for every exemption that no longer serves a
// purpose: an exact metric that is already known on the base branch (stale)
// or that no rule references, and a regex that matches no referenced metric
// unknown on the base branch.
func (e *Exemptions) unneeded(referenced map[string]bool, known func(string) bool) []string {
	if e == nil {
		return nil
	}
	var warnings []string
	for i := range e.entries {
		entry := &e.entries[i]
		if entry.Metric != "" {
			switch {
			case known(entry.Metric):
				warnings = append(warnings, fmt.Sprintf("stale exemption for %s: a rule on the base branch already records or references it; remove it from %s", entry, e.source))
			case !referenced[entry.Metric]:
				warnings = append(warnings, fmt.Sprintf("unused exemption for %s: no rule references it; remove it from %s", entry, e.source))
			}
			continue
		}
		matched, needed := false, false
		for metric := range referenced {
			if entry.matches(metric) {
				matched = true
				if !known(metric) {
					needed = true
					break
				}
			}
		}
		switch {
		case !matched:
			warnings = append(warnings, fmt.Sprintf("unused exemption for %s: it matches no metric referenced by a rule; remove it from %s", entry, e.source))
		case !needed:
			warnings = append(warnings, fmt.Sprintf("stale exemption for %s: every metric it matches is already recorded or referenced on the base branch; remove it from %s", entry, e.source))
		}
	}
	return warnings
}
