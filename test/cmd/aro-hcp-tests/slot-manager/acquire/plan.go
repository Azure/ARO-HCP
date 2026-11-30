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

package acquire

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/Azure/ARO-HCP/test/cmd/aro-hcp-tests/slot-manager/catalog"
)

// Plan is the side-effect-free outcome of resolving an acquire request against
// the catalog: which environment, which candidate pools in catalog order, and
// how the runtime region is chosen. Every request validation that does not need
// the network or Azure happens in NewPlan.
type Plan struct {
	PoolEnvironment string
	CandidatePools  []catalog.Pool
	RegionSelection RegionSelection
}

// PlanInput holds the selectors an acquire request supplies. Empty values mean
// "not specified".
type PlanInput struct {
	Catalog              *catalog.Catalog
	Environment          string
	DeployEnv            string
	AllowedSubscriptions []string
	AllowedLocations     []string
	SelectedLocation     string
	LocationWeights      string
	BuildID              string

	// PoolSelector is a Kubernetes-style label selector over the pools of the
	// resolved environment and PlacementRegion a hard runtime region. Either
	// one, or its *Set flag (explicit presence, even when empty), selects the
	// pool selector route. That route cannot be combined with
	// AllowedSubscriptions/AllowedLocations (or their *Set flags) nor with
	// SelectedLocation.
	PoolSelector            string
	PlacementRegion         string
	PoolSelectorSet         bool
	PlacementRegionSet      bool
	AllowedSubscriptionsSet bool
	AllowedLocationsSet     bool
}

// usesPoolSelector reports whether the request uses the pool selector route.
// An empty selector is valid and selects every pool in the environment.
func (in PlanInput) usesPoolSelector() bool {
	return in.PoolSelectorSet || in.PlacementRegionSet || in.PoolSelector != "" || in.PlacementRegion != ""
}

func (in PlanInput) validatePoolSelectorRequest() error {
	switch {
	case !in.usesPoolSelector():
		return nil
	case in.PlacementRegionSet && strings.TrimSpace(in.PlacementRegion) == "":
		return fmt.Errorf("--placement-region must not be empty when explicitly supplied")
	case in.AllowedSubscriptionsSet || in.AllowedLocationsSet || len(in.AllowedSubscriptions) != 0 || len(in.AllowedLocations) != 0:
		return fmt.Errorf("--pool-selector/--placement-region cannot be combined with --allowed-subscriptions or --allowed-locations")
	case strings.TrimSpace(in.PlacementRegion) != "" && strings.TrimSpace(in.SelectedLocation) != "":
		return fmt.Errorf("--placement-region and MULTISTAGE_PARAM_OVERRIDE_LOCATION are duplicate placement sources")
	}
	return nil
}

// NewPlan resolves the environment and candidate pools for in and chooses the
// runtime region.
func NewPlan(in PlanInput) (*Plan, error) {
	if err := in.validatePoolSelectorRequest(); err != nil {
		return nil, err
	}
	slotCatalog := in.Catalog
	selectedLocation := strings.TrimSpace(in.SelectedLocation)
	if placement := strings.TrimSpace(in.PlacementRegion); placement != "" {
		selectedLocation = placement
	}
	environment := strings.TrimSpace(in.Environment)
	var err error
	if environment == "" {
		environment, err = slotCatalog.ResolveEnvironmentForDeployEnv(in.DeployEnv)
		if err != nil {
			return nil, err
		}
	} else if _, found := slotCatalog.Environments[environment]; !found {
		return nil, fmt.Errorf("unknown environment %q", environment)
	}

	var candidatePools []catalog.Pool
	if in.usesPoolSelector() {
		candidatePools, err = slotCatalog.SelectPools(environment, strings.TrimSpace(in.PoolSelector), selectedLocation)
	} else {
		candidatePools, err = slotCatalog.CandidatePools(environment, sets.New(in.AllowedSubscriptions...), sets.New(in.AllowedLocations...), selectedLocation)
	}
	if err != nil {
		return nil, err
	}
	if in.DeployEnv != "" && in.DeployEnv != slotCatalog.Environments[environment].DeploymentEnvironment.Name {
		return nil, fmt.Errorf("environment %q has no candidate pool with deploy_env %q", environment, in.DeployEnv)
	}

	regionMode, err := slotCatalog.RegionModeForEnvironment(environment)
	if err != nil {
		return nil, err
	}
	regionSelection, err := resolveRegionSelection(slotCatalog, environment, regionMode, selectedLocation, in.LocationWeights, in.BuildID)
	if err != nil {
		return nil, err
	}
	return &Plan{PoolEnvironment: environment, CandidatePools: candidatePools, RegionSelection: regionSelection}, nil
}

func (p *Plan) ResolveLeasedSlot(pool catalog.Pool, resourceName string) (*catalog.ExpandedSlot, error) {
	for _, slot := range catalog.ExpandSlotsForPool(p.PoolEnvironment, pool) {
		if slot.ResourceName == resourceName {
			resolvedSlot := slot
			return &resolvedSlot, nil
		}
	}

	return nil, fmt.Errorf(
		"leased resource %q is not part of selected pool %s in environment %q",
		resourceName,
		describePool(pool),
		p.PoolEnvironment,
	)
}

// RuntimeRegionForPool returns the region the slot runs in: the selected
// runtime region when one was chosen, otherwise the pool's own region.
func (p *Plan) RuntimeRegionForPool(pool catalog.Pool) string {
	if p.RegionSelection.RuntimeRegion != "" {
		return p.RegionSelection.RuntimeRegion
	}
	return pool.Region
}

func describePool(pool catalog.Pool) string {
	switch pool.EffectiveRegionMode() {
	case catalog.RegionModeRuntimeSelected:
		return fmt.Sprintf("subscription_name=%q, region_mode=%q, default_region=%q", pool.Subscriptions.E2E, pool.EffectiveRegionMode(), pool.Region)
	case catalog.RegionModeWeighted:
		return fmt.Sprintf("subscription_name=%q, region_mode=%q, regions=%q", pool.Subscriptions.E2E, pool.EffectiveRegionMode(), strings.Join(pool.Regions, ","))
	default:
		return fmt.Sprintf("subscription_name=%q, region=%q", pool.Subscriptions.E2E, pool.Region)
	}
}
