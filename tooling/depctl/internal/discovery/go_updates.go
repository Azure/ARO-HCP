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
	consumers, err := goConsumers(ctx, repo, base, only)
	if err != nil {
		return GoUpdatePlan{}, fmt.Errorf("collect Go requirements: %w", err)
	}
	plan := GoUpdatePlan{Envelope: schema.Envelope{SchemaVersion: schema.Version, Kind: "GoUpdatePlan"}, BaseSHA: base, Modules: []GoModuleUpdate{}}
	for _, name := range slices.Sorted(maps.Keys(consumers)) {
		pins := consumers[name]
		if !slices.ContainsFunc(pins, func(pin GoConsumer) bool { return !pin.Indirect }) {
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
		row.Status, row.Reason = goUpdateState(pins, latest)
		if row.Status == model.VersionOutdated {
			row.Target = latest
		}
		plan.Modules = append(plan.Modules, row)
	}
	return plan, nil
}

// Only direct requirements drive updates. Indirect consumers follow Go's resolver.
func goUpdateState(pins []GoConsumer, latest string) (string, string) {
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

// Read committed manifests, including standalone modules, without consulting generated vendor trees.
func goConsumers(ctx context.Context, repo *repository.Repo, base, only string) (map[string][]GoConsumer, error) {
	files, err := repo.NativeGit(ctx, nil, "", "ls-tree", "-rz", "--name-only", base)
	if err != nil {
		return nil, fmt.Errorf("list tracked manifests: %w", err)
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
		for _, req := range file.Require {
			pkg := req.Mod.Path
			if only != "" && pkg != only {
				continue
			}
			if slices.ContainsFunc(file.Replace, func(r *modfile.Replace) bool {
				return r.Old == req.Mod || r.Old == (module.Version{Path: pkg})
			}) {
				continue
			}
			consumers[pkg] = append(consumers[pkg], GoConsumer{Manifest: name, Current: req.Mod.Version, Indirect: req.Indirect})
		}
	}
	for name := range local {
		delete(consumers, name)
	}
	return consumers, nil
}
