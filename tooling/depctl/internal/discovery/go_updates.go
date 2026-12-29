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
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/model"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/schema"
)

// UpdatePlan reports direct dependency updates independently of source PRs.
type UpdatePlan struct {
	schema.Envelope
	BaseSHA   string   `json:"baseSHA"`
	Ecosystem string   `json:"ecosystem"`
	Updates   []Update `json:"updates"`
}

// Update groups the consumers of a package that share a resolution.
type Update struct {
	AffectedRanges []string   `json:"affectedRanges,omitempty"`
	Alerts         []int      `json:"alerts,omitempty"`
	Package        string     `json:"package"`
	Target         string     `json:"target,omitempty"`
	Status         string     `json:"status"`
	Reason         string     `json:"reason,omitempty"`
	Consumers      []Consumer `json:"consumers"`
}

// Consumer records the requirement as declared, not the workspace-selected version.
type Consumer struct {
	Manifest string `json:"manifest"`
	Current  string `json:"current"`
	Indirect bool   `json:"indirect"`
}

// Fix identifies the first patched release for an open alert in one consumer.
type Fix struct {
	Number                   int
	Manifest, Version, Range string
}

// Evaluate the comma-separated comparator bounds returned by GitHub.
func affectedVersion(version, bounds string) (bool, error) {
	if bounds == "" {
		return true, nil
	}
	if !semver.IsValid(version) {
		return false, fmt.Errorf("invalid installed version %q", version)
	}
	for term := range strings.SplitSeq(bounds, ",") {
		term = strings.TrimSpace(term)
		value := strings.TrimLeft(term, "<>=")
		op := strings.TrimSuffix(term, value)
		bound := "v" + strings.TrimPrefix(strings.TrimSpace(value), "v")
		if !semver.IsValid(bound) {
			return false, fmt.Errorf("invalid affected range %q", bounds)
		}
		cmp := semver.Compare(version, bound)
		switch op {
		case "<", "<=", ">", ">=", "=", "", "==":
			if cmp == 0 && (op == "<" || op == ">") || cmp < 0 && !strings.HasPrefix(op, "<") || cmp > 0 && !strings.HasPrefix(op, ">") {
				return false, nil
			}
		default:
			return false, fmt.Errorf("invalid affected range %q", bounds)
		}
	}
	return true, nil
}

// Affected reports whether any selected advisory covers the supplied semver.
func (u Update) Affected(version string) (bool, error) {
	for _, bounds := range u.AffectedRanges {
		match, err := affectedVersion(version, bounds)
		if err != nil || match {
			return match, err
		}
	}
	return false, nil
}

// SecurityUpdate selects only affected consumers and the highest required patch, never latest.
func SecurityUpdate(row Update, fixes []Fix, prefix string) (Update, bool) {
	fix := Update{Package: row.Package, Status: model.VersionOutdated}
	for _, pin := range row.Consumers {
		affected := false
		for _, alert := range fixes {
			if alert.Manifest != pin.Manifest {
				continue
			}
			matches, err := affectedVersion(prefix+pin.Current, alert.Range)
			if err != nil {
				fix.Status, fix.Reason = model.VersionBlocked, err.Error()
			} else if !matches {
				continue
			}
			version := "v" + strings.TrimPrefix(alert.Version, "v")
			if !semver.IsValid(version) || semver.Prerelease(version) != "" {
				fix.Status, fix.Reason = model.VersionBlocked, "no stable patched release"
			} else if semver.Compare(prefix+pin.Current, version) >= 0 {
				if alert.Range == "" {
					continue
				}
				fix.Status, fix.Reason = model.VersionBlocked, "patch does not advance affected version"
			} else if fix.Target == "" || semver.Compare(version, prefix+fix.Target) > 0 {
				fix.Target = strings.TrimPrefix(version, prefix)
			}
			affected = true
			fix.Alerts = append(fix.Alerts, alert.Number)
			if prefix == "v" && alert.Range != "" {
				fix.AffectedRanges = append(fix.AffectedRanges, alert.Range)
			}
		}
		if affected {
			fix.Consumers = append(fix.Consumers, pin)
		}
	}
	return fix, len(fix.Alerts) != 0
}

// PlanGoUpdates resolves direct dependencies and vulnerable indirect requirements.
func PlanGoUpdates(ctx context.Context, repo *repository.Repo, resolver *CLiResolver, only string, fixes map[string][]Fix) (UpdatePlan, error) {
	base, err := repo.Head(ctx)
	if err != nil {
		return UpdatePlan{}, fmt.Errorf("resolve Go update base: %w", err)
	}
	days, err := repository.MinimumReleaseAgeDays(ctx, repo, base)
	if err != nil {
		return UpdatePlan{}, fmt.Errorf("read gomod cooldown: %w", err)
	}
	now := time.Now()
	inventory, err := goConsumers(ctx, repo, base, only)
	if err != nil {
		return UpdatePlan{}, fmt.Errorf("collect Go requirements: %w", err)
	}
	plan := UpdatePlan{
		Envelope:  schema.Envelope{SchemaVersion: schema.Version, Kind: "UpdatePlan"},
		BaseSHA:   base,
		Ecosystem: "go",
		Updates:   []Update{},
	}
	for _, name := range slices.Sorted(maps.Keys(inventory.consumers)) {
		pins := slices.DeleteFunc(inventory.consumers[name], func(pin Consumer) bool {
			return inventory.rules[pin.Manifest].replaces(module.Version{Path: name, Version: pin.Current})
		})
		if alerts := fixes[name]; len(alerts) != 0 {
			before := len(plan.Updates)
			for i, pin := range pins {
				fix, ok := SecurityUpdate(Update{Package: name, Consumers: pins[i : i+1]}, alerts, "")
				if !ok {
					continue
				}
				target := module.Version{Path: name, Version: fix.Target}
				rules := inventory.rules[pin.Manifest]
				if fix.Status == model.VersionOutdated && (rules.excluded[target] || rules.replaces(target) || module.Check(name, fix.Target) != nil) {
					fix.Status, fix.Reason = model.VersionBlocked, "unavailable or invalid patched module"
				}
				plan.Updates = append(plan.Updates, fix)
			}
			if len(plan.Updates) != before {
				continue
			}
		}
		if !slices.ContainsFunc(pins, directConsumer) {
			continue
		}
		row := Update{Package: name, Consumers: pins}
		latest, reason, err := resolver.eligibleModule(ctx, name, pins, days, now)
		if ctx.Err() != nil {
			return UpdatePlan{}, fmt.Errorf("resolve %s: %w", name, ctx.Err())
		}
		if err != nil {
			row.Status, row.Reason = model.VersionError, err.Error()
			plan.Updates = append(plan.Updates, row)
			continue
		}
		if reason != "" {
			row.Status, row.Reason = model.VersionBlocked, reason
			plan.Updates = append(plan.Updates, row)
			continue
		}
		target := module.Version{Path: name, Version: latest}
		row.Consumers = slices.DeleteFunc(pins, func(pin Consumer) bool {
			rules := inventory.rules[pin.Manifest]
			return rules.excluded[target] || rules.replaces(target)
		})
		row.Status, row.Reason = goUpdateState(row.Consumers, latest)
		// Work sync selects the highest requirement across members, including indirect pins.
		if row.Status == model.VersionOutdated && slices.ContainsFunc(row.Consumers, func(pin Consumer) bool {
			return inventory.rules[pin.Manifest].workspace && semver.Compare(pin.Current, latest) > 0
		}) {
			row.Consumers = slices.DeleteFunc(row.Consumers, func(pin Consumer) bool {
				return inventory.rules[pin.Manifest].workspace
			})
			row.Status, row.Reason = goUpdateState(row.Consumers, latest)
		}
		if row.Status == model.VersionOutdated {
			row.Target = latest
		}
		plan.Updates = append(plan.Updates, row)
	}
	return plan, nil
}

// Search Go's ascending, retraction-filtered list backwards only for a cooling update.
func (r *CLiResolver) eligibleModule(ctx context.Context, name string, pins []Consumer, days uint32, now time.Time) (string, string, error) {
	latest, err := r.lookupModule(ctx, name, "latest", days > 0)
	if err != nil {
		return "", "", fmt.Errorf("resolve latest release: %w", err)
	}
	if days == 0 || semver.Prerelease(latest.Version) != "" {
		return latest.Version, "", nil
	}
	var lowest string
	for _, pin := range pins {
		if !pin.Indirect && (lowest == "" || semver.Compare(pin.Current, lowest) < 0) {
			lowest = pin.Current
		}
	}
	if semver.Compare(latest.Version, lowest) <= 0 {
		return latest.Version, "", nil
	}
	if latest.Time.IsZero() {
		return "", "cannot verify release time for " + latest.Version, nil
	}
	selection := repository.ReleaseSelection{Current: lowest, Now: now, Days: days}
	selection.Consider(latest.Version, latest.Time)
	if selection.Target != "" {
		return selection.Target, "", nil
	}
	for _, v := range slices.Backward(latest.Versions) {
		if semver.Compare(v, lowest) <= 0 {
			break
		}
		if semver.Prerelease(v) != "" || semver.Compare(v, latest.Version) >= 0 {
			continue
		}
		candidate, err := r.lookupModule(ctx, name, v, false)
		if err != nil {
			return "", "", fmt.Errorf("resolve fallback release: %w", err)
		}
		selection.Consider(v, candidate.Time)
		if selection.Target != "" {
			return selection.Target, "", nil
		}
	}
	return "", "cooldown until " + selection.Next.Format(time.RFC3339), nil
}

// Direct requirements drive updates. Indirect consumers follow Go's resolver.
func directConsumer(pin Consumer) bool { return !pin.Indirect }

// Report a blocked target only when no direct consumer can use it.
func goUpdateState(pins []Consumer, latest string) (string, string) {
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
	consumers map[string][]Consumer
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
	consumers := map[string][]Consumer{}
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
			consumers[pkg] = append(consumers[pkg], Consumer{Manifest: name, Current: req.Mod.Version, Indirect: req.Indirect})
		}
	}
	for name := range local {
		delete(consumers, name)
	}
	return &goInventory{consumers: consumers, rules: rules}, nil
}
