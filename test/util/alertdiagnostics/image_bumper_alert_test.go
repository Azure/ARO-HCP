// Copyright 2027 Microsoft Corporation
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

package alertdiagnostics

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/promqltest"
)

// TestImageBumperPROpenTooLongEvaluatesAgeAtLastSuccessfulPoll verifies the
// deployed ImageBumperPROpenTooLong rule extracted from alerting.bicep so a PR
// closed between hourly polls does not alert, while a PR observed open past 24h
// fires until the 3h collection freshness window expires.
func TestImageBumperPROpenTooLongEvaluatesAgeAtLastSuccessfulPoll(t *testing.T) {
	bicepPath := filepath.Clean("../../../tooling/tenant-quota/alerting.bicep")
	data, err := os.ReadFile(bicepPath)
	if err != nil {
		t.Fatalf("read alerting.bicep: %v", err)
	}
	entries, err := bicepRules(string(data))
	if err != nil {
		t.Fatalf("parse alerting.bicep rules: %v", err)
	}

	var expr string
	for _, entry := range entries {
		if entry.Alert == "ImageBumperPROpenTooLong" {
			expr = entry.Input
			break
		}
	}
	if expr == "" {
		t.Fatal("ImageBumperPROpenTooLong rule not found in alerting.bicep")
	}

	engine := promqltest.NewTestEngine(t, false, 5*time.Minute, promqltest.DefaultMaxSamplesPerQuery)

	const (
		// Poll 1 at 23h50m (1430m), Poll 2 at 24h50m (1490m).
		poll1Series = "85800"
		poll2Series = "89400"
	)

	testCases := []struct {
		name string
		data string
		eval []string
	}{
		{
			name: "closed before 24h between hourly polls stays quiet",
			data: strings.Join([]string{
				// Poll 1 at 1430m sees PR #101 open at 23h50m; held across 59 1m scrapes until 1489m.
				// PR closes at 23h55m, so Poll 2 at 1490m drops the series and Prometheus records stale.
				`image_bumper_pr_created_timestamp_seconds{job="tenant-quota",instance="10.0.0.1:8080",pr_number="101",bundle="add-ons",html_url="https://github.com/Azure/ARO-HCP/pull/101"} _x1430 0x59 stale`,
				fmt.Sprintf(`image_bumper_prs_collection_last_success_timestamp_seconds{job="tenant-quota",instance="10.0.0.1:8080"} _x1430 %sx59 %sx19`, poll1Series, poll2Series),
			}, "\n"),
			eval: []string{
				fmt.Sprintf("eval range from 1430m to 1505m step 1m %s\n", expr),
			},
		},
		{
			name: "confirmed open past 24h alerts and resolves when stale",
			data: strings.Join([]string{
				// PR #101 created at 0m, seen open at 23h50m (1430m) and again at 24h50m (1490m).
				// PR #102 created at 200m (12000s), so at 24h50m its poll-observed age is <24h.
				// No further successful polls occur after 1490m, so freshness expires at 1670m (3h later).
				`image_bumper_pr_created_timestamp_seconds{job="tenant-quota",instance="10.0.0.1:8080",pr_number="101",bundle="add-ons",html_url="https://github.com/Azure/ARO-HCP/pull/101"} _x1430 0x240`,
				`image_bumper_pr_created_timestamp_seconds{job="tenant-quota",instance="10.0.0.1:8080",pr_number="102",bundle="control-plane",html_url="https://github.com/Azure/ARO-HCP/pull/102"} _x1430 12000x240`,
				fmt.Sprintf(`image_bumper_prs_collection_last_success_timestamp_seconds{job="tenant-quota",instance="10.0.0.1:8080"} _x1430 %sx59 %sx180`, poll1Series, poll2Series),
			}, "\n"),
			eval: []string{
				fmt.Sprintf("eval instant at 1456m %s\n", expr),
				fmt.Sprintf("eval instant at 1489m %s\n", expr),
				fmt.Sprintf("eval instant at 1490m %s\n{bundle=\"add-ons\", html_url=\"https://github.com/Azure/ARO-HCP/pull/101\", pr_number=\"101\"} 89400", expr),
				fmt.Sprintf("eval instant at 1505m %s\n{bundle=\"add-ons\", html_url=\"https://github.com/Azure/ARO-HCP/pull/101\", pr_number=\"101\"} 89400", expr),
				fmt.Sprintf("eval instant at 1670m %s\n", expr),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			script := "load 1m\n" + tc.data + "\n\n" + strings.Join(tc.eval, "\n\n") + "\n"
			promqltest.RunTest(t, script, engine)
		})
	}
}
