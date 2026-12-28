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

package discovery

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/model"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/schema"
)

// GoUpdatePlan reports direct dependency updates independently of source PRs.
type GoUpdatePlan struct {
	schema.Envelope
	BaseSHA string           `json:"baseSHA"`
	Modules []GoModuleUpdate `json:"modules"`
}

// GoModuleUpdate groups consumers of one module path, including indirect users.
type GoModuleUpdate struct {
	Module    string       `json:"module"`
	Target    string       `json:"target,omitempty"`
	Status    string       `json:"status"`
	Reason    string       `json:"reason,omitempty"`
	Consumers []GoConsumer `json:"consumers"`
}

// GoConsumer records the requirement as declared, not the workspace-selected version.
type GoConsumer struct {
	Manifest string `json:"manifest"`
	Current  string `json:"current"`
	Indirect bool   `json:"indirect"`
}

// PlanGoUpdates resolves each direct dependency once and preserves successful rows on lookup failure.
func PlanGoUpdates(ctx context.Context, repo *repository.Repo, resolver Resolver, only string) (GoUpdatePlan, error) {
	base, err := repo.Head(ctx)
	if err != nil {
		return GoUpdatePlan{}, fmt.Errorf("resolve Go update base: %w", err)
	}
	inventory, err := goConsumers(ctx, repo, base, only)
	if err != nil {
		return GoUpdatePlan{}, fmt.Errorf("collect Go requirements: %w", err)
	}
	plan := GoUpdatePlan{Envelope: schema.Envelope{SchemaVersion: schema.Version, Kind: "GoUpdatePlan"}, BaseSHA: base, Modules: []GoModuleUpdate{}}
	for _, name := range slices.Sorted(maps.Keys(inventory.consumers)) {
		pins := slices.DeleteFunc(inventory.consumers[name], func(pin GoConsumer) bool {
			return inventory.rules[pin.Manifest].replaces(module.Version{Path: name, Version: pin.Current})
		})
		if !slices.ContainsFunc(pins, directConsumer) {
			continue
		}
		row := GoModuleUpdate{Module: name, Consumers: pins}
		latest, err := resolveFamily(ctx, resolver, model.Family{Family: name, Kind: model.FamilyGoModule})
		if ctx.Err() != nil {
			return GoUpdatePlan{}, fmt.Errorf("resolve %s: %w", name, ctx.Err())
		}
		if err != nil {
			row.Status, row.Reason = model.VersionError, err.Error()
			plan.Modules = append(plan.Modules, row)
			continue
		}
		target := module.Version{Path: name, Version: latest}
		row.Consumers = slices.DeleteFunc(pins, func(pin GoConsumer) bool {
			rules := inventory.rules[pin.Manifest]
			return rules.excluded[target] || rules.replaces(target)
		})
		row.Status, row.Reason = goUpdateState(row.Consumers, latest)
		// Work sync selects the highest requirement across members, including indirect pins.
		if row.Status == model.VersionOutdated && slices.ContainsFunc(row.Consumers, func(pin GoConsumer) bool {
			return inventory.rules[pin.Manifest].workspace && semver.Compare(pin.Current, latest) > 0
		}) {
			row.Consumers = slices.DeleteFunc(row.Consumers, func(pin GoConsumer) bool {
				return inventory.rules[pin.Manifest].workspace
			})
			row.Status, row.Reason = goUpdateState(row.Consumers, latest)
		}
		if row.Status == model.VersionOutdated {
			row.Target = latest
		}
		plan.Modules = append(plan.Modules, row)
	}
	return plan, nil
}

// Direct requirements drive updates. Indirect consumers follow Go's resolver.
func directConsumer(pin GoConsumer) bool { return !pin.Indirect }

// Report a blocked target only when no direct consumer can use it.
func goUpdateState(pins []GoConsumer, latest string) (string, string) {
	if !slices.ContainsFunc(pins, directConsumer) {
		return model.VersionBlocked, "no direct consumer can select the target"
	}
	status := model.VersionCurrent
	for _, pin := range pins {
		if pin.Indirect {
			continue
		}
		state, reason := versionState(pin.Current, latest)
		switch state {
		case model.VersionBlocked, model.VersionError:
			return state, reason
		case model.VersionOutdated:
			status = state
		case model.VersionAhead:
			if status == model.VersionCurrent {
				status = state
			}
		}
	}
	return status, ""
}

type goInventory struct {
	consumers map[string][]GoConsumer
	rules     map[string]*goRules
}

type goRules struct {
	workspace bool
	replaced  map[module.Version]bool
	excluded  map[module.Version]bool
}

// Create one set of rules per workspace or standalone module.
func newGoRules() *goRules {
	return &goRules{replaced: map[module.Version]bool{}, excluded: map[module.Version]bool{}}
}

// Match both version-specific and unversioned replace directives.
func (r *goRules) replaces(v module.Version) bool {
	return r.replaced[v] || r.replaced[module.Version{Path: v.Path}]
}

// Only the root go.work defines a workspace in ARO-HCP. Other modules are standalone.
func workspaceRules(ctx context.Context, repo *repository.Repo, base string, files []byte) (map[string]*goRules, error) {
	rules := map[string]*goRules{}
	if !bytes.HasPrefix(files, []byte("go.work\x00")) && !bytes.Contains(files, []byte("\x00go.work\x00")) {
		return rules, nil
	}
	data, err := repo.NativeGit(ctx, nil, "", "show", base+":go.work")
	if err != nil {
		return nil, fmt.Errorf("read go.work: %w", err)
	}
	work, err := modfile.ParseWork("go.work", data, nil)
	if err != nil {
		return nil, fmt.Errorf("parse go.work: %w", err)
	}
	shared := newGoRules()
	shared.workspace = true
	for _, r := range work.Replace {
		shared.replaced[r.Old] = true
	}
	for _, use := range work.Use {
		rules[path.Join(use.Path, "go.mod")] = shared
	}
	return rules, nil
}

// Read committed manifests, including standalone modules, without consulting generated vendor trees.
func goConsumers(ctx context.Context, repo *repository.Repo, base, only string) (*goInventory, error) {
	files, err := repo.NativeGit(ctx, nil, "", "ls-tree", "-rz", "--name-only", base)
	if err != nil {
		return nil, fmt.Errorf("list tracked manifests: %w", err)
	}
	rules, err := workspaceRules(ctx, repo, base, files)
	if err != nil {
		return nil, fmt.Errorf("load workspace constraints: %w", err)
	}
	consumers := map[string][]GoConsumer{}
	local := map[string]bool{}
	for raw := range bytes.SplitSeq(files, []byte{0}) {
		if !bytes.HasSuffix(raw, []byte("go.mod")) {
			continue
		}
		name := string(raw)
		if path.Base(name) != "go.mod" || strings.Contains("/"+name, "/vendor/") || strings.HasPrefix(name, ".bingo/") {
			continue
		}
		data, err := repo.NativeGit(ctx, nil, "", "show", base+":"+name)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		file, err := modfile.Parse(name, data, nil)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		if file.Module == nil {
			return nil, fmt.Errorf("%s has no module directive", name)
		}
		local[file.Module.Mod.Path] = true
		if rules[name] == nil {
			rules[name] = newGoRules()
		}
		for _, r := range file.Replace {
			rules[name].replaced[r.Old] = true
		}
		for _, e := range file.Exclude {
			rules[name].excluded[e.Mod] = true
		}
		for _, req := range file.Require {
			pkg := req.Mod.Path
			if only != "" && pkg != only {
				continue
			}
			consumers[pkg] = append(consumers[pkg], GoConsumer{Manifest: name, Current: req.Mod.Version, Indirect: req.Indirect})
		}
	}
	for name := range local {
		delete(consumers, name)
	}
	return &goInventory{consumers: consumers, rules: rules}, nil
}
