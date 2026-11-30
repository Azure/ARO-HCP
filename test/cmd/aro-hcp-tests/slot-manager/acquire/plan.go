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

	// PoolSelector selects the pool selector route, whether set explicitly as
	// an empty flag or supplied as a nonempty value. An empty selector selects
	// every pool in the environment. AllowedSubscriptions filters whichever
	// route resolves the pools; AllowedLocations is legacy-only.
	PoolSelector        string
	PoolSelectorSet     bool
	AllowedLocationsSet bool

	// PlacementRegion is a hard runtime region, an alias of SelectedLocation.
	// It never selects the route.
	PlacementRegion    string
	PlacementRegionSet bool
}

// usesPoolSelector reports whether the request uses the pool selector route.
func (in PlanInput) usesPoolSelector() bool {
	return in.PoolSelectorSet || strings.TrimSpace(in.PoolSelector) != ""
}

// placement returns the hard runtime region for the request. PlacementRegion and
// SelectedLocation are aliases; supplying both with different values is an error
// so a job cannot silently acquire a slot in a region it did not ask for.
func (in PlanInput) placement() (string, error) {
	placementRegion := strings.TrimSpace(in.PlacementRegion)
	selectedLocation := strings.TrimSpace(in.SelectedLocation)
	switch {
	case in.PlacementRegionSet && placementRegion == "":
		return "", fmt.Errorf("--placement-region must not be empty when explicitly supplied")
	case placementRegion != "" && selectedLocation != "" && placementRegion != selectedLocation:
		return "", fmt.Errorf("--placement-region %q conflicts with MULTISTAGE_PARAM_OVERRIDE_LOCATION %q; they are aliases, so both must name the same region", placementRegion, selectedLocation)
	case placementRegion != "":
		return placementRegion, nil
	default:
		return selectedLocation, nil
	}
}

func (in PlanInput) validatePoolSelectorRequest() error {
	if !in.usesPoolSelector() {
		return nil
	}
	if in.AllowedLocationsSet || len(in.AllowedLocations) != 0 {
		return fmt.Errorf("--pool-selector cannot be combined with --allowed-locations; use --placement-region instead")
	}
	return nil
}

// filterByAllowedSubscriptions intersects the candidate pools with the allowed
// subscriptions in both routes. Subscription pinning is orthogonal to pool
// selection: it is how a job pins a specific tenant, for example the PROD canary
// pinning the test-tenant subscription per region.
func filterByAllowedSubscriptions(pools []catalog.Pool, allowed sets.Set[string]) []catalog.Pool {
	if allowed.Len() == 0 {
		return pools
	}
	kept := make([]catalog.Pool, 0, len(pools))
	for _, pool := range pools {
		if allowed.Has(pool.Subscriptions.E2E) {
			kept = append(kept, pool)
		}
	}
	return kept
}

// NewPlan resolves the environment and candidate pools for in and chooses the
// runtime region.
func NewPlan(in PlanInput) (*Plan, error) {
	if err := in.validatePoolSelectorRequest(); err != nil {
		return nil, err
	}
	selectedLocation, err := in.placement()
	if err != nil {
		return nil, err
	}
	slotCatalog := in.Catalog
	environment := strings.TrimSpace(in.Environment)
	if environment == "" {
		environment, err = slotCatalog.ResolveEnvironmentForDeployEnv(in.DeployEnv)
		if err != nil {
			return nil, err
		}
	} else if _, found := slotCatalog.Environments[environment]; !found {
		return nil, fmt.Errorf("unknown environment %q", environment)
	}

	allowedSubscriptions := sets.New(in.AllowedSubscriptions...)
	var candidatePools []catalog.Pool
	if in.usesPoolSelector() {
		candidatePools, err = slotCatalog.SelectPools(environment, strings.TrimSpace(in.PoolSelector), selectedLocation)
		if err != nil {
			return nil, err
		}
		allPools := candidatePools
		candidatePools = filterByAllowedSubscriptions(candidatePools, allowedSubscriptions)
		if len(candidatePools) == 0 {
			return nil, fmt.Errorf("no pool matching selector %q in environment %q has an allowed subscription; allowed subscriptions: %s, matched pools: %s", strings.TrimSpace(in.PoolSelector), environment, strings.Join(sets.List(allowedSubscriptions), ","), strings.Join(poolNames(allPools), ","))
		}
	} else {
		candidatePools, err = slotCatalog.CandidatePools(environment, allowedSubscriptions, sets.New(in.AllowedLocations...), selectedLocation)
		if err != nil {
			return nil, err
		}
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

func poolNames(pools []catalog.Pool) []string {
	names := make([]string, 0, len(pools))
	for _, pool := range pools {
		names = append(names, pool.Name)
	}
	return names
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
