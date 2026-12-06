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

package prow

import (
	"testing"

	github "github.com/Azure/ARO-HCP/tooling/github"
)

// TestTargetMatchesRunPreservesStatusCase covers older persisted status contexts.
func TestTargetMatchesRunPreservesStatusCase(t *testing.T) {
	targets := map[string]bool{"CI/PROW/E2E\x00bucket/job": true}
	if !targetMatchesRun(targets, runIdentity{name: "ci/prow/e2e", job: "bucket/job", status: true}) {
		t.Fatal("status target did not match case-insensitively")
	}
	if targetMatchesRun(targets, runIdentity{name: "ci/prow/e2e", job: "bucket/job"}) {
		t.Fatal("check-run target folded case")
	}
}

// TestLegacyPriorTargetsKeepsCheckNamesExact covers legacy recovery reconstruction.
func TestLegacyPriorTargetsKeepsCheckNamesExact(t *testing.T) {
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const failure = "https://prow.ci.openshift.org/view/gs/test-platform-results/pr-logs/pull/Azure_ARO-HCP/42/e2e/100"
	c := &Client{config: Config{RequiredChecks: []string{"ci/prow/e2e"}}}
	body := "Failure: " + failure
	checkSnapshot := github.Snapshot{
		Pull:   github.PullRequest{HeadSHA: head},
		Checks: []github.Check{{ID: 1, Name: "CI/PROW/E2E", HeadSHA: head, DetailsURL: failure}},
	}
	targets, err := c.priorTargets(checkSnapshot, body, "")
	if err != nil || len(targets) != 0 {
		t.Fatalf("check targets=%v err=%v", targets, err)
	}
	statusSnapshot := github.Snapshot{
		Pull:     github.PullRequest{HeadSHA: head},
		Statuses: []github.Status{{ID: 1, Context: "CI/PROW/E2E", TargetURL: failure}},
	}
	targets, err = c.priorTargets(statusSnapshot, body, "")
	if err != nil || len(targets) != 1 {
		t.Fatalf("status targets=%v err=%v", targets, err)
	}
}

// TestStatusTargetDoesNotMatchCheckRun covers provenance in new target keys.
func TestStatusTargetDoesNotMatchCheckRun(t *testing.T) {
	targets := map[string]bool{targetKey("status", "ci/prow/e2e", "bucket/job"): true}
	if targetMatchesRun(targets, runIdentity{name: "ci/prow/e2e", job: "bucket/job"}) {
		t.Fatal("a status target matched a check run")
	}
	if !targetMatchesRun(targets, runIdentity{name: "ci/prow/e2e", job: "bucket/job", status: true}) {
		t.Fatal("a status target did not match its status run")
	}
}

// TestTypedStatusTargetDoesNotMatchPrefixedCheck covers a check named like the key.
func TestTypedStatusTargetDoesNotMatchPrefixedCheck(t *testing.T) {
	targets := map[string]bool{targetKey("status", "ci/prow/e2e", "bucket/job"): true}
	if targetMatchesRun(targets, runIdentity{name: "status:ci/prow/e2e", job: "bucket/job"}) {
		t.Fatal("a typed status target matched a prefixed check run")
	}
}

// TestLegacyColonContextStillMatches covers legacy contexts containing a colon.
func TestLegacyColonContextStillMatches(t *testing.T) {
	targets := map[string]bool{"CI:PROW/E2E\x00bucket/job": true}
	if !targetMatchesRun(targets, runIdentity{name: "ci:prow/e2e", job: "bucket/job", status: true}) {
		t.Fatal("a colon-bearing legacy status target did not match")
	}
}

// TestV1MetadataKeepsLiteralPrefixedContext covers typed-prefix collisions.
func TestV1MetadataKeepsLiteralPrefixedContext(t *testing.T) {
	metadata := recoveryMetadata{Version: 1, Head: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Targets: []recoveryTarget{{Context: "status:ci/prow/e2e", Bucket: "bucket", Job: "job"}}}
	targets, _ := metadata.observation()
	if !targetMatchesRun(targets, runIdentity{name: "status:ci/prow/e2e", job: "bucket/job", status: true}) {
		t.Fatal("v1 literal status context did not match")
	}
	if targetMatchesRun(targets, runIdentity{name: "status:ci/prow/e2e", job: "bucket/job"}) {
		t.Fatal("v1 literal context matched a check run")
	}
}
