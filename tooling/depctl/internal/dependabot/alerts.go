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
	"fmt"
	"sort"
)

// AlertForge is the GitHub surface the stale-manifest sweep needs. OpenAlerts
// maps each open alert number to the manifest path it was raised against, and
// TreePaths returns every file path at a ref.
type AlertForge interface {
	OpenAlerts(ctx context.Context) (map[int]string, error)
	TreePaths(ctx context.Context, ref string) (map[string]bool, error)
	Dismiss(ctx context.Context, number int) error
}

// DismissStaleManifestAlerts dismisses open alerts whose manifest no longer
// exists on ref, and returns the alert numbers it dismissed or would dismiss.
// The listing and the tree are both read completely before any dismissal, so a
// partial listing, an unreadable ref or a truncated tree never dismisses
// anything. The returned numbers are exactly the alerts already dismissed or
// eligible, so a failure reports what happened rather than erasing it.
func DismissStaleManifestAlerts(ctx context.Context, forge AlertForge, ref string, apply bool) ([]int, error) {
	alerts, err := forge.OpenAlerts(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing open alerts: %w", err)
	}
	numbers := make([]int, 0, len(alerts))
	for number := range alerts {
		numbers = append(numbers, number)
	}
	sort.Ints(numbers)
	paths, err := forge.TreePaths(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", ref, err)
	}
	stale := []int{}
	for _, number := range numbers {
		path := alerts[number]
		if path == "" || paths[path] {
			continue
		}
		if apply {
			if err := forge.Dismiss(ctx, number); err != nil {
				return stale, fmt.Errorf("dismissing alert %d: %w", number, err)
			}
		}
		stale = append(stale, number)
	}
	return stale, nil
}
