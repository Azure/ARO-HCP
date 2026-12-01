// Copyright 2025 Microsoft Corporation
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

package labels

import (
	"fmt"

	"github.com/onsi/ginkgo/v2"
)

// TODO makes these ginkgo.Labels produced by ginkgo.Label (notice the plural return) into strings and refactor the test usage.

var (
	// Positivity of test cases
	Positive = ginkgo.Label("Positivity:Positive")
	Negative = ginkgo.Label("Positivity:Negative")

	Slow = ginkgo.Label("Speed:Slow")
)

// Importance of test cases
var (
	Low      = ginkgo.Label("Importance:Low")
	Medium   = ginkgo.Label("Importance:Medium")
	High     = ginkgo.Label("Importance:High")
	Critical = ginkgo.Label("Importance:Critical")
)

// Usage of test cases
var (
	CoreInfraService   = ginkgo.Label("Core-Infra-Service")
	CreateCluster      = ginkgo.Label("Create-Cluster")
	SetupValidation    = ginkgo.Label("Setup-Validation")
	TeardownValidation = ginkgo.Label("Teardown-Validation")
	// UpgradeInPlace marks the end-to-end in-place Hypershift upgrade test. Selected
	// exclusively by the upgrade/in-place suite — not part of any happy-path or
	// api-compat suite.
	UpgradeInPlace = ginkgo.Label("Upgrade-In-Place")
	// HypershiftPresubmit marks ARO-HCP scenarios required by the HyperShift
	// presubmit. The hypershift-presubmit/parallel suite selects these tests.
	HypershiftPresubmit = ginkgo.Label("Hypershift-Presubmit")
	// HypershiftPresubmitOnly marks scenarios that belong only to the dedicated
	// HyperShift presubmit suite and must not run in integration, stage, prod,
	// dev-cd-check, or rp-api-compat-all suites.
	HypershiftPresubmitOnly = ginkgo.Label("Hypershift-Presubmit-Only")
)

var (
	DevelopmentOnly  = ginkgo.Label("Development-Only")
	IntegrationOnly  = ginkgo.Label("Integration-Only")
	StageAndProdOnly = ginkgo.Label("Stage-And-Prod-Only")
	// RolloutExcluded excludes the spec from rollout gating runs (Prow
	// postsubmit in non-dev environments). The spec runs in all other run
	// types: periodic, presubmit, and development.
	RolloutExcluded = ginkgo.Label("Rollout-Excluded")
	// RolloutGatingOnly excludes the spec from periodic, presubmit, and
	// development runs. The spec runs only in rollout gating runs (Prow
	// postsubmit in non-dev environments).
	RolloutGatingOnly = ginkgo.Label("Rollout-Gating-Only")
	// RequiresConfig marks a test as requiring templated configuration
	RequiresConfig = ginkgo.Label("RequiresConfig")
	// A test case is ARO-HCP-RP-API-Compatible if it doesn't use ARM API (eg.
	// ARM templates) to communicate with ARO HCP RP, so that it can run
	// against either ARO HCP RP or ARM endpoint.
	AroRpApiCompatible = ginkgo.Label("ARO-HCP-RP-API-Compatible")
	// AllowRetry marks a test as safe to auto-retry during an EV2 gating run
	// (INT, Stage or Prod) when it fails due to a known, actively tracked issue.
	// This is a temporary measure with a TTL: every use must have an owner and
	// a tracking issue, and the label must be removed once the underlying issue
	// is fixed. See AROSLSRE-1721.
	AllowRetry = ginkgo.Label("allow-retry")
)

// MIContainers declares how many managed identity containers a test needs.
// Every It() and DescribeTable() must include this label. The verify-mi-containers
// CI check and the runtime scheduler enforce this — unlabeled tests are rejected.
func MIContainers(n int) ginkgo.Labels {
	if n < 0 {
		panic(fmt.Sprintf("MIContainers: n must be >= 0, got %d", n))
	}
	return ginkgo.Label(fmt.Sprintf("MIContainers:%d", n))
}

// StartPriorityMax is the highest StartPriority value that a spec may declare.
const StartPriorityMax = 1000

// StartPriorityLabelPrefix is the label-name prefix for explicit suite start order.
const StartPriorityLabelPrefix = "StartPriority:"

// StartPriority returns a label that moves a spec ahead of lower priority specs in the
// suite queue. Higher values start earlier, matching the Kubernetes PriorityClass
// direction, and specs without the label start at 0 in registration order. The suite
// scheduler is non-preempting: a high priority spec that cannot start yet because its
// conflict group, taints or MI pool capacity block it does not delay the specs behind
// it. Use it only for specs whose measured duration puts them in the suite's first wave.
func StartPriority(priority int) ginkgo.Labels {
	if priority < 0 || priority > StartPriorityMax {
		panic(fmt.Sprintf("StartPriority: priority must be between 0 and %d, got %d", StartPriorityMax, priority))
	}
	return ginkgo.Label(fmt.Sprintf("%s%d", StartPriorityLabelPrefix, priority))
}

// ExpectFailureLabelPrefix is the label-name prefix for expect-failure tests.
const ExpectFailureLabelPrefix = "ExpectFailure:"

// ExpectFailure marks a test that reproduces a known bug and has been reported as a Jira ticket.
// JiraID must reference a tracking issue (e.g. "ARO-123").
// Produces ginkgo.Label("ExpectFailure:ARO-123"). Filtering matches on the
// ExpectFailureLabelPrefix, not the full value. Temporary by design: remove
// the label once the bug is fixed.
// Tests with this label are excluded from all other suites (integration, stage, prod, dev,
// rp-api-compat, hypershift-presubmit, upgrade/in-place) and collected in the dedicated
// `expect-failure` suite to track fixing progress without polluting normal CI
// results.
func ExpectFailure(jiraID string) ginkgo.Labels {
	if len(jiraID) == 0 {
		panic("ExpectFailure: jiraID must not be empty")
	}

	return ginkgo.Label(fmt.Sprintf("%s%s", ExpectFailureLabelPrefix, jiraID))
}

// Environments this test can be used in.
var (
	RequireNothing        = ginkgo.Label("PreLaunchSetup:None")
	RequireHappyPathInfra = ginkgo.Label("PreLaunchSetup:HappyPathInfra")
)
