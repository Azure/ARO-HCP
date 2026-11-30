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

package catalog

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
)

const poolNameLabel = "pool.name"
const customLabelPrefix = "slots.aro-hcp.azure.com/"

func validatePoolLabels(environment string, pool Pool) error {
	if problems := validation.IsValidLabelValue(pool.Name); len(problems) != 0 {
		return fmt.Errorf("environment %q pool.name %q: %s", environment, pool.Name, strings.Join(problems, "; "))
	}
	for key, value := range pool.Labels {
		if key == poolNameLabel || !strings.HasPrefix(key, customLabelPrefix) {
			return fmt.Errorf("environment %q pool %q label key %q must use prefix %q and cannot override pool.name", environment, pool.Name, key, customLabelPrefix)
		}
		if problems := validation.IsQualifiedName(key); len(problems) != 0 {
			return fmt.Errorf("environment %q pool %q label key %q: %s", environment, pool.Name, key, strings.Join(problems, "; "))
		}
		if problems := validation.IsValidLabelValue(value); len(problems) != 0 {
			return fmt.Errorf("environment %q pool %q label %q: %s", environment, pool.Name, key, strings.Join(problems, "; "))
		}
	}
	return nil
}

// SelectPools applies the selector only within the resolved environment, then a hard
// placement: in a fixed-region environment only pools of that region remain (weighted and
// runtime-selected environments validate placement when the region is resolved).
func (c *Catalog) SelectPools(environment, expression, placement string) ([]Pool, error) {
	matches, err := c.selectPoolsByLabels(environment, expression)
	if err != nil || placement == "" {
		return matches, err
	}
	mode, err := c.RegionModeForEnvironment(environment)
	if err != nil || mode != RegionModeFixed {
		return matches, err
	}
	placed := matches[:0:0]
	for _, pool := range matches {
		if pool.Region == placement {
			placed = append(placed, pool)
		}
	}
	if len(placed) == 0 {
		return nil, fmt.Errorf("no pool matching selector %q in environment %q is placed in %q", expression, environment, placement)
	}
	return placed, nil
}

// poolRequirement is one key=value equality requirement.
type poolRequirement struct {
	key   string
	value string
}

func (r poolRequirement) matches(pool Pool) bool {
	if r.key == poolNameLabel {
		return pool.Name == r.value
	}
	value, found := pool.Labels[r.key]
	return found && value == r.value
}

// selectPoolsByLabels accepts the equality subset of the Kubernetes label selector syntax: a
// comma-separated list of key=value requirements that must all match. Keys are pool.name or a
// declared pool label; unknown keys and any other operator are rejected so a typo cannot
// silently widen or narrow the selection.
func (c *Catalog) selectPoolsByLabels(environment, expression string) ([]Pool, error) {
	env, found := c.Environments[environment]
	if !found {
		return nil, fmt.Errorf("unknown environment %q", environment)
	}
	selector, err := labels.Parse(expression)
	if err != nil {
		return nil, fmt.Errorf("environment %q pool selector %q: %w", environment, expression, err)
	}
	known := sets.New(poolNameLabel)
	for _, pool := range env.Pools {
		for key := range pool.Labels {
			known.Insert(key)
		}
	}
	rawRequirements, _ := selector.Requirements()
	requirements := make([]poolRequirement, 0, len(rawRequirements))
	for _, requirement := range rawRequirements {
		if !known.Has(requirement.Key()) {
			return nil, fmt.Errorf("environment %q selector requirement %q uses unknown key %q", environment, requirement.String(), requirement.Key())
		}
		if operator := requirement.Operator(); operator != selection.Equals && operator != selection.DoubleEquals {
			return nil, fmt.Errorf("environment %q selector requirement %q uses operator %q; only key=value equality is supported", environment, requirement.String(), operator)
		}
		requirements = append(requirements, poolRequirement{key: requirement.Key(), value: requirement.Values().UnsortedList()[0]})
	}
	matches := make([]Pool, 0, len(env.Pools))
	for _, pool := range env.Pools {
		matched := true
		for _, requirement := range requirements {
			if !requirement.matches(pool) {
				matched = false
				break
			}
		}
		if matched {
			matches = append(matches, pool)
		}
	}
	if len(matches) == 0 {
		exclusions := make([]string, 0, len(env.Pools))
		for _, pool := range env.Pools {
			reasons := make([]string, 0, len(requirements))
			for _, requirement := range requirements {
				if !requirement.matches(pool) {
					reasons = append(reasons, requirement.key+"="+requirement.value)
				}
			}
			exclusions = append(exclusions, fmt.Sprintf("pool %q: selector mismatch [%s]", pool.Name, strings.Join(reasons, ", ")))
		}
		return nil, fmt.Errorf("no pool found for environment %q matching selector %q; exclusions: %s", environment, expression, strings.Join(exclusions, "; "))
	}
	return matches, nil
}
