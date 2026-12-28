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

package repository

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/semver"
)

// ReleaseSelection tracks the best stable upgrade without buffering registry pages.
type ReleaseSelection struct {
	Current string
	Now     time.Time
	Days    uint32
	Target  string
	Next    time.Time
}

// Consider keeps the highest eligible version and the first pending release date.
func (s *ReleaseSelection) Consider(version string, published time.Time) {
	if !semver.IsStable(version) || published.IsZero() {
		return
	}
	best := s.Target
	if best == "" {
		best = s.Current
	}
	order, err := semver.CompareStrings(version, best)
	if err != nil || order < 0 || (order == 0 && (s.Target == "" || version >= best)) {
		return
	}
	if when := EligibleAt(published, s.Days); when.After(s.Now) {
		if s.Next.IsZero() || when.Before(s.Next) {
			s.Next = when
		}
		return
	}
	s.Target = version
}

// MinimumReleaseAgeDays reads the shared release age for routine updates at the scanned revision.
func MinimumReleaseAgeDays(ctx context.Context, repo *Repo, base string) (uint32, error) {
	const configPath = ".github/depctl.yml"
	const defaultDays = 7
	entry, err := repo.NativeGit(ctx, nil, "", "ls-tree", "--format=%(objectname)", base, "--", configPath)
	if err != nil {
		return 0, fmt.Errorf("find %s at %s: %w", configPath, base, err)
	}
	object := strings.TrimSpace(string(entry))
	if object == "" {
		return defaultDays, nil
	}
	data, err := repo.NativeGit(ctx, nil, "", "cat-file", "blob", object)
	if err != nil {
		return 0, fmt.Errorf("read %s at %s: %w", configPath, base, err)
	}
	var config struct {
		MinimumReleaseAgeDays yaml.Node `yaml:"minimumReleaseAgeDays"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		return 0, fmt.Errorf("decode %s: %w", configPath, err)
	}
	value := config.MinimumReleaseAgeDays
	if value.Kind == 0 || value.ShortTag() == "!!null" {
		return defaultDays, nil
	}
	var days uint32
	if value.ShortTag() != "!!int" || value.Decode(&days) != nil {
		return 0, fmt.Errorf("%s: minimumReleaseAgeDays must be a non-negative whole number of days", configPath)
	}
	return days, nil
}

// EligibleAt returns the first instant a routine update can use this release.
func EligibleAt(published time.Time, days uint32) time.Time {
	return time.Unix(published.Unix()+int64(days)*86400, int64(published.Nanosecond())).UTC()
}
