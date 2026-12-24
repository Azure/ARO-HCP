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

package release

import (
	"io"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/release"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/updater"
)

// TestRunReleaseWrapsLifecycleErrors covers the lifecycle error prefixes.
// TestReportOutcome pins the outcome lines the Prow step script parses.
func TestReportOutcome(t *testing.T) {
	const detail = "update deferred: asm-1-31 is not ready in every region"
	for _, tt := range []struct {
		name   string
		result release.Result
		want   string
	}{
		{
			name:   "dry run",
			result: release.Result{DryRun: true},
			want:   "component " + testComponent + " committed locally without publishing\n",
		},
		{
			name:   "held",
			result: release.Result{Held: true},
			want:   "component " + testComponent + " is held, leaving it for a human\n",
		},
		{
			name: "blocked",
			result: release.Result{NoChanges: true, Blocked: true, Results: []updater.ComponentResult{{
				Name:    testComponent,
				Blocked: true,
				Detail:  detail,
			}}},
			want: "component " + testComponent + " is blocked: " + detail + "\n",
		},
		{
			name:   "healthy no changes",
			result: release.Result{NoChanges: true},
			want:   "component " + testComponent + " has no changes\n",
		},
		{
			name:   "published",
			result: release.Result{URL: "https://example.invalid/pr/42"},
			want:   "",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			reportOutcome(&out, io.Discard, testComponent, tt.result)
			if out.String() != tt.want {
				t.Fatalf("reportOutcome() = %q, want %q", out.String(), tt.want)
			}
		})
	}
}

// TestReportOutcomeNeedsAttention pins the retest-exhausted line the Prow step
// greps, and the paused stderr line.
func TestReportOutcomeNeedsAttention(t *testing.T) {
	var stdout, stderr strings.Builder
	reportOutcome(&stdout, &stderr, testComponent, release.Result{
		NoChanges:      true,
		NeedsAttention: true,
		URL:            "https://example.invalid/pr/42",
	})
	if stdout.String() != "component "+testComponent+" needs attention: https://example.invalid/pr/42\n" {
		t.Fatalf("stdout = %q, want the needs-attention line", stdout.String())
	}
	if stderr.String() != "" {
		t.Fatalf("stderr = %q, want the stdout contract only", stderr.String())
	}
}

func TestReportOutcomePaused(t *testing.T) {
	var stdout, stderr strings.Builder
	reportOutcome(&stdout, &stderr, testComponent, release.Result{NoChanges: true, Paused: true})
	if stdout.String() != "component "+testComponent+" has no changes\n" {
		t.Fatalf("stdout = %q, want the healthy no-changes line", stdout.String())
	}
	if stderr.String() != "component "+testComponent+" is paused\n" {
		t.Fatalf("stderr = %q, want the paused line", stderr.String())
	}
}
