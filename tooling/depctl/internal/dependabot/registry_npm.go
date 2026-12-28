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

package dependabot

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"time"

	"golang.org/x/mod/semver"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

const npmLock = "api/package-lock.json"

type npmMetadata struct {
	Tags struct {
		Latest string `json:"latest"`
	} `json:"dist-tags"`
	Time map[string]time.Time `json:"time"`
}

// PlanNPM checks only direct packages resolved by the committed API lockfile.
func PlanNPM(ctx context.Context, repo *repository.Repo, base string, now time.Time, days uint32) ([]discovery.Update, error) {
	data, err := repo.NativeGit(ctx, nil, "", "show", base+":"+npmLock)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", npmLock, err)
	}
	return planNPMPins(ctx, data, now, days, fetchNPMMetadata)
}

// Decode direct names separately from resolved versions to exclude transitive pins.
func planNPMPins(ctx context.Context, data []byte, now time.Time, days uint32, lookup func(context.Context, string) (npmMetadata, error)) ([]discovery.Update, error) {
	var lock struct {
		Packages map[string]struct {
			Version                                             string
			Dependencies, DevDependencies, OptionalDependencies map[string]string
		}
	}
	if err := json.Unmarshal(data, &lock); err != nil {
		return nil, fmt.Errorf("decode %s: %w", npmLock, err)
	}
	root, ok := lock.Packages[""]
	if !ok {
		return nil, fmt.Errorf("missing root package in %s", npmLock)
	}
	direct := root.Dependencies
	if direct == nil {
		direct = make(map[string]string)
	}
	maps.Copy(direct, root.DevDependencies)
	maps.Copy(direct, root.OptionalDependencies)
	updates := make([]discovery.Update, 0, len(direct))
	for _, name := range slices.Sorted(maps.Keys(direct)) {
		current := lock.Packages["node_modules/"+name].Version
		row := discovery.Update{Package: name, Consumers: []discovery.Consumer{{Manifest: npmLock, Current: current}}, Status: "error"}
		if !semver.IsValid("v" + current) {
			row.Reason = "missing or invalid locked version"
			updates = append(updates, row)
			continue
		}
		metadata, err := lookup(ctx, name)
		if ctx.Err() != nil {
			return nil, fmt.Errorf("check npm package %s: %w", name, ctx.Err())
		}
		if err != nil {
			row.Reason = err.Error()
			updates = append(updates, row)
			continue
		}
		updates = append(updates, metadata.selectUpdate(row, now, days))
	}
	return updates, nil
}

// Select the highest mature stable release without crossing the latest tag.
func (m npmMetadata) selectUpdate(row discovery.Update, now time.Time, days uint32) discovery.Update {
	latest := "v" + m.Tags.Latest
	if !semver.IsValid(latest) || m.Time[m.Tags.Latest].IsZero() {
		row.Reason = "invalid npm latest tag or missing publication time"
		return row
	}
	selection := repository.ReleaseSelection{Current: row.Consumers[0].Current, Now: now, Days: days}
	for version, published := range m.Time {
		if semver.Compare("v"+version, latest) <= 0 {
			selection.Consider(version, published)
		}
	}
	switch {
	case selection.Target != "":
		row.Status, row.Target = "outdated", selection.Target
	case !selection.Next.IsZero():
		row.Status, row.Reason = "blocked", "cooldown until "+selection.Next.Format(time.RFC3339)
	default:
		row.Status = "current"
	}
	return row
}

// Fetch release times from the full packument; abbreviated metadata omits them.
func fetchNPMMetadata(ctx context.Context, name string) (npmMetadata, error) {
	var metadata npmMetadata
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://registry.npmjs.org/"+url.PathEscape(name), nil)
	if err != nil {
		return metadata, fmt.Errorf("build npm request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return metadata, fmt.Errorf("query npm: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return metadata, fmt.Errorf("npm registry: %s", resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&metadata); err != nil {
		return metadata, fmt.Errorf("decode npm metadata: %w", err)
	}
	return metadata, nil
}
