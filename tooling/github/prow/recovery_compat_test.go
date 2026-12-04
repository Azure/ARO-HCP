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

import "testing"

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
