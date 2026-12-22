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

package stackscopes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/go-logr/logr"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/Azure/ARO-Tools/config"
	"github.com/Azure/ARO-Tools/config/ev2config"
	configtypes "github.com/Azure/ARO-Tools/config/types"
	"github.com/Azure/ARO-Tools/pipelines/topology"
	"github.com/Azure/ARO-Tools/pipelines/types"
)

// stampsChecked are the stamps rendered for stamped resource groups. Two are enough to prove that a resource group
// name changes per stamp; the real stamp count lives outside this repository.
var stampsChecked = []int{1, 2}

// servicePipeline is a pipeline file to check, together with the service group it belongs to.
type servicePipeline struct {
	ServiceGroup string
	Path         string
}

// renderFunc returns the resolved configuration for one region and stamp of the cloud/environment being checked.
type renderFunc func(region string, stamp int) (configtypes.Configuration, error)

// exemptions lists ARMStack steps that may run in more than one execution per scope, keyed by
// "<service group>/<resource group>/<step>", with the reason. A collision is exempt only when every step in it is
// listed. The check compares scopes, not resource IDs, so add a step here only when its executions never deploy the
// same resource: names include the region or stamp, or only one execution deploys anything. When a configuration value
// decides which execution deploys anything, use ownerFlags instead so that two owners still collide.
var exemptions = map[string]string{
	"Microsoft.Azure.ARO.HCP.Geography/kusto-infra/kusto-monitoring": "each region has its own stack, and kusto-monitoring.bicep deploys resources only in the geography's owner region, so the stacks never manage the same resource",
	"Microsoft.Azure.ARO.HCP.Region/kusto/maestroMqttDataConnection": "the data connection name includes the environment and region (maestroMqttEventHub.kustoDataConnectionName), so each region's stack manages its own resource",
}

// ownerFlags lists ARMStack steps whose template deploys nothing unless a boolean configuration value is true, keyed
// like exemptions, with the path of that value. An execution where it is false deploys an empty stack that manages
// nothing, so only executions where it is true count; two of those in one scope still collide.
var ownerFlags = map[string]string{
	"Microsoft.Azure.ARO.HCP.Geography/kusto-infra/deploy": "kusto.manageInstance",
}

// stackScope identifies the resources an ARMStack step deploys within a cloud and environment: the step, and the scope
// it is deployed at (the resource group for ResourceGroup-level stacks, the subscription for Subscription-level
// stacks). Each region or stamp gets its own stack name, so executions that agree on all of these fields deploy
// separate stacks over the same resources.
type stackScope struct {
	Name          string
	Subscription  string
	ResourceGroup string
}

// collision is a stack scope that more than one execution of the same cloud and environment deploys to.
type collision struct {
	Cloud       string
	Environment string
	Scope       stackScope
	Executions  []string
	// Exempt is the reason from exemptions when every step in the collision is exempt; empty otherwise.
	Exempt string
}

func (c collision) String() string {
	scope := fmt.Sprintf("subscription %q", c.Scope.Subscription)
	if c.Scope.ResourceGroup != "" {
		scope += fmt.Sprintf(", resource group %q", c.Scope.ResourceGroup)
	}
	return fmt.Sprintf(
		"%s/%s: ARMStack step %q is deployed by %d executions (%s) into the same %s. "+
			"Each execution deploys its own deployment stack there; if they deploy the same resources, executions on different commits delete and recreate each other's resources. "+
			"Restrict the step to one execution per scope with executionConstraints (a separate resource group entry for the same resource group that lists a single region per environment), move the step to a region- or stamp-scoped resource group, or keep the step as action: ARM. "+
			"If every execution deploys different resources (for example, names include the region), add the step to exemptions in this package with the reason.",
		c.Cloud, c.Environment, c.Scope.Name,
		len(c.Executions), strings.Join(c.Executions, ", "), scope,
	)
}

// orchestratedStepName returns the key that identifies a step across service groups: the service group without its
// first four segments, the logical resource group and the step, e.g. "Global.singleton.acrs". The rollout generator
// derives stack names from the same key, so service groups that differ only in those first segments share it.
func orchestratedStepName(serviceGroup, resourceGroup, step string) string {
	parts := strings.Split(serviceGroup, ".")
	if len(parts) > 4 {
		parts = parts[4:]
	}
	return fmt.Sprintf("%s.%s.%s", strings.Join(parts, "."), resourceGroup, step)
}

// executionRegions returns the regions in which a resource group executes for the given cloud and environment. It
// mirrors how the deployment manifest generator turns executionConstraints into execution scopes: the first constraint
// matching the cloud and environment wins; several listed regions execute in each of them, even for a singleton; no
// listed regions execute in every region; a single listed region, or a singleton without listed regions, executes once.
func executionRegions(constraints []types.ExecutionConstraint, cloud, environment string, allRegions []string) []string {
	if len(constraints) == 0 {
		return allRegions
	}
	for _, constraint := range constraints {
		matchesCloud := len(constraint.Clouds) == 0 || slices.Contains(constraint.Clouds, cloud)
		matchesEnvironment := len(constraint.Environments) == 0 || slices.Contains(constraint.Environments, environment)
		if !matchesCloud || !matchesEnvironment {
			continue
		}
		switch {
		case len(constraint.Regions) == 1:
			return constraint.Regions
		case constraint.Singleton && len(constraint.Regions) == 0:
			return allRegions[:1]
		case len(constraint.Regions) == 0:
			return allRegions
		default:
			return constraint.Regions
		}
	}
	return nil
}

// stackStep is an ARMStack step that deploys (rather than deletes) a deployment stack.
type stackStep struct {
	Name            string
	DeploymentLevel string
}

// stackSteps returns the steps in a resource group that deploy a deployment stack. Steps with operation: delete only
// remove a stack and succeed without changes when it is already gone, so several executions running them is harmless.
func stackSteps(rg *types.ResourceGroup) []stackStep {
	var steps []stackStep
	for _, step := range rg.Steps {
		s, ok := step.(*types.ARMStackStep)
		if !ok || s.IsDelete() {
			continue
		}
		steps = append(steps, stackStep{Name: s.StepName(), DeploymentLevel: s.DeploymentLevel})
	}
	return steps
}

// scopeFor returns the stack scope of a step deployed into the given subscription and resource group. Azure names are
// case-insensitive, so the scope is lowercased to compare it. The pipeline schema only allows ResourceGroup and
// Subscription for ARMStack steps; any other level is an error rather than a guessed scope.
func scopeFor(name, deploymentLevel, subscription, resourceGroup string) (stackScope, error) {
	name, subscription, resourceGroup = strings.ToLower(name), strings.ToLower(subscription), strings.ToLower(resourceGroup)
	switch strings.ToLower(deploymentLevel) {
	case "subscription":
		return stackScope{Name: name, Subscription: subscription}, nil
	case "resourcegroup":
		return stackScope{Name: name, Subscription: subscription, ResourceGroup: resourceGroup}, nil
	default:
		return stackScope{}, fmt.Errorf("unsupported deploymentLevel %q for ARMStack step %s", deploymentLevel, name)
	}
}

// findCollisions renders every pipeline for each execution of the given cloud and environment and reports the stack
// scopes that more than one execution deploys to.
func findCollisions(cloud, environment string, allRegions []string, pipelines []servicePipeline, render renderFunc, exempt, owners map[string]string) ([]collision, error) {
	if len(allRegions) == 0 {
		return nil, nil
	}

	configs := map[string]configtypes.Configuration{}
	raws := map[string][]byte{}
	// parse returns nil when the pipeline, rendered for this region and stamp, has no ARMStack step. Rendering the
	// template text is cheap; parsing and schema-validating every pipeline for every region is not.
	parse := func(p servicePipeline, region string, stamp int) (*types.Pipeline, error) {
		key := fmt.Sprintf("%s/%d", region, stamp)
		cfg, ok := configs[key]
		if !ok {
			var err error
			if cfg, err = render(region, stamp); err != nil {
				return nil, fmt.Errorf("%s/%s/%s stamp %d: failed to render configuration: %w", cloud, environment, region, stamp, err)
			}
			configs[key] = cfg
		}
		raw, ok := raws[p.Path]
		if !ok {
			var err error
			if raw, err = os.ReadFile(p.Path); err != nil {
				return nil, fmt.Errorf("%s: failed to read pipeline %s: %w", p.ServiceGroup, p.Path, err)
			}
			raws[p.Path] = raw
		}
		text, err := config.PreprocessContent(raw, cfg)
		if err != nil {
			return nil, fmt.Errorf("%s/%s/%s stamp %d: %s: failed to render pipeline %s: %w", cloud, environment, region, stamp, p.ServiceGroup, p.Path, err)
		}
		if !strings.Contains(string(text), types.StepActionARMStack) {
			return nil, nil
		}
		parsed, err := types.NewPipelineFromBytes(raw, cfg)
		if err != nil {
			return nil, fmt.Errorf("%s/%s/%s stamp %d: %s: failed to parse pipeline %s: %w", cloud, environment, region, stamp, p.ServiceGroup, p.Path, err)
		}
		return parsed, nil
	}

	executions := map[stackScope]sets.Set[string]{}
	steps := map[stackScope]sets.Set[string]{}
	for _, p := range pipelines {
		// Pipelines are templates: actions, steps, resource groups and constraints can differ per region or stamp, so
		// read them from each execution's own rendering.
		for _, region := range allRegions {
			for _, stamp := range stampsChecked {
				rendered, err := parse(p, region, stamp)
				if err != nil {
					return nil, err
				}
				if rendered == nil {
					continue
				}
				for _, rg := range rendered.ResourceGroups {
					if stamp != stampsChecked[0] && !rg.Stamped {
						continue
					}
					if !slices.Contains(executionRegions(rg.ExecutionConstraints, cloud, environment, allRegions), region) {
						continue
					}
					execution := region
					if rg.Stamped {
						execution = fmt.Sprintf("%s stamp %d", region, stamp)
					}
					for _, step := range stackSteps(rg) {
						name := orchestratedStepName(p.ServiceGroup, rg.Name, step.Name)
						scope, err := scopeFor(name, step.DeploymentLevel, rg.Subscription, rg.ResourceGroup)
						if err != nil {
							return nil, fmt.Errorf("%s/%s/%s: %s: %w", cloud, environment, execution, p.ServiceGroup, err)
						}
						id := fmt.Sprintf("%s/%s/%s", p.ServiceGroup, rg.Name, step.Name)
						if path, ok := owners[id]; ok {
							owns, err := ownsStep(configs[fmt.Sprintf("%s/%d", region, stamp)], path)
							if err != nil {
								return nil, fmt.Errorf("%s/%s/%s: %s: %w", cloud, environment, execution, id, err)
							}
							if !owns {
								continue
							}
						}
						if executions[scope] == nil {
							executions[scope] = sets.New[string]()
							steps[scope] = sets.New[string]()
						}
						executions[scope].Insert(fmt.Sprintf("%s: %s", execution, id))
						steps[scope].Insert(id)
					}
				}
			}
		}
	}

	var collisions []collision
	for scope, execs := range executions {
		if execs.Len() > 1 {
			collisions = append(collisions, collision{Cloud: cloud, Environment: environment, Scope: scope, Executions: sets.List(execs), Exempt: exemptReason(sets.List(steps[scope]), exempt)})
		}
	}
	sort.Slice(collisions, func(i, j int) bool {
		return collisions[i].String() < collisions[j].String()
	})
	return collisions, nil
}

// exemptReason returns the reasons for the given steps when all of them are exempt, and "" otherwise.
func exemptReason(stepIDs []string, exempt map[string]string) string {
	var reasons []string
	for _, id := range stepIDs {
		reason, ok := exempt[id]
		if !ok {
			return ""
		}
		reasons = append(reasons, fmt.Sprintf("%s: %s", id, reason))
	}
	return strings.Join(reasons, "; ")
}

// ownsStep reports whether the boolean configuration value at path is true, i.e. whether the execution deploys anything
// with a step listed in ownerFlags.
func ownsStep(cfg configtypes.Configuration, path string) (bool, error) {
	value, err := cfg.GetByPath(path)
	if err != nil {
		return false, fmt.Errorf("owner flag %s: %w", path, err)
	}
	owns, ok := value.(bool)
	if !ok {
		return false, fmt.Errorf("owner flag %s is %T, not a bool", path, value)
	}
	return owns, nil
}

// ValidateStackScopes fails when two executions of the same cloud and environment deploy the same ARMStack step into
// the same scope.
func (o *StackScopeOptions) ValidateStackScopes(ctx context.Context) error {
	logger := logr.FromContextOrDiscard(ctx)
	pipelines, err := collectPipelines(o.Topology)
	if err != nil {
		return err
	}
	ev2Regions, err := ev2config.AllContexts()
	if err != nil {
		return fmt.Errorf("failed to load ev2 contexts: %w", err)
	}

	var collisions []collision
	for cloud, environments := range o.Config.AllContexts() {
		regions := append([]string(nil), ev2Regions[cloud]...)
		if len(regions) == 0 {
			logger.V(3).Info("Skipping cloud without known regions.", "cloud", cloud)
			continue
		}
		sort.Strings(regions)
		for environment := range environments {
			logger.V(3).Info("Checking deployment stack scopes.", "cloud", cloud, "environment", environment)
			found, err := findCollisions(cloud, environment, regions, pipelines, o.renderer(cloud, environment), exemptions, ownerFlags)
			if err != nil {
				return err
			}
			for _, c := range found {
				if c.Exempt != "" {
					fmt.Printf("exempt: %s Exempt because %s\n", c, c.Exempt)
					continue
				}
				collisions = append(collisions, c)
			}
		}
	}
	if len(collisions) == 0 {
		return nil
	}
	sort.Slice(collisions, func(i, j int) bool { return collisions[i].String() < collisions[j].String() })
	errs := make([]error, 0, len(collisions))
	for _, c := range collisions {
		errs = append(errs, errors.New(c.String()))
	}
	return fmt.Errorf("found %d ARMStack deployment stack scope collision(s):\n%w", len(collisions), errors.Join(errs...))
}

func (o *StackScopeOptions) renderer(cloud, environment string) renderFunc {
	return func(region string, stamp int) (configtypes.Configuration, error) {
		ev2Cfg, err := ev2config.ResolveConfig(cloud, region)
		if err != nil {
			return nil, fmt.Errorf("failed to get ev2 config: %w", err)
		}
		shortName, err := ev2Cfg.GetByPath("regionShortName")
		if err != nil {
			return nil, fmt.Errorf("regionShortName not found in ev2 config: %w", err)
		}
		short, ok := shortName.(string)
		if !ok {
			return nil, fmt.Errorf("regionShortName is %T, not a string", shortName)
		}
		resolver, err := o.Config.GetResolver(&config.ConfigReplacements{
			RegionReplacement:      region,
			RegionShortReplacement: short,
			CloudReplacement:       cloud,
			EnvironmentReplacement: environment,
			StampReplacement:       strconv.Itoa(stamp),
			Ev2Config:              ev2Cfg,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to get resolver: %w", err)
		}
		return resolver.GetRegionConfiguration(region)
	}
}

// collectPipelines returns every pipeline in the topology with its service group.
func collectPipelines(t *topology.CombinedTopology) ([]servicePipeline, error) {
	var pipelines []servicePipeline
	var walk func(service topology.Service) error
	walk = func(service topology.Service) error {
		dir, err := t.GetTopologyDirForServiceGroup(service.ServiceGroup)
		if err != nil {
			return fmt.Errorf("failed to get topology dir for %s: %w", service.ServiceGroup, err)
		}
		pipelines = append(pipelines, servicePipeline{ServiceGroup: service.ServiceGroup, Path: filepath.Join(dir, service.PipelinePath)})
		for _, child := range service.Children {
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	for _, service := range t.Services {
		if err := walk(service); err != nil {
			return nil, err
		}
	}
	return pipelines, nil
}
