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
// maps each open alert number to the manifest path it was raised against.
type AlertForge interface {
	OpenAlerts(ctx context.Context) (map[int]string, error)
	ManifestPresent(ctx context.Context, path, ref string) (bool, error)
	Dismiss(ctx context.Context, number int) error
}

// DismissStaleManifestAlerts dismisses open alerts whose manifest no longer
// exists on ref, and returns the alert numbers it dismissed or would dismiss.
// A manifest probe that fails is fatal, so a broken credential can never cause
// a sweep. Alerts without a manifest path are left alone.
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
	stale := []int{}
	for _, number := range numbers {
		path := alerts[number]
		if path == "" {
			continue
		}
		present, err := forge.ManifestPresent(ctx, path, ref)
		if err != nil {
			return nil, fmt.Errorf("checking manifest %s for alert %d: %w", path, number, err)
		}
		if present {
			continue
		}
		stale = append(stale, number)
		if !apply {
			continue
		}
		if err := forge.Dismiss(ctx, number); err != nil {
			return stale, fmt.Errorf("dismissing alert %d: %w", number, err)
		}
	}
	return stale, nil
}
