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

package pipeline

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"sigs.k8s.io/yaml"

	"github.com/Azure/ARO-Tools/pipelines/types"
)

// The regional/infra step deploys region.bicep, whose rp-cosmos-account module provisions the
// RP's Cosmos DB account. When Azure's Cosmos control plane gives up creating the account, ARM
// reports a terminal DeploymentFailed with a nested RequestTimeout inside an otherwise-200
// response (ARO-30635): no transport-level retry policy can act on it, so the step-level
// automatedRetry — which re-submits the whole deployment — is the only recovery. These tests
// lock the retry tokens in dev-infrastructure/region-pipeline.yaml to the error rendering seen
// in CI, so the tokens cannot silently stop matching (matching is a case-sensitive
// strings.Contains, so even a change in ARM's error casing would break the retry). The fixtures
// mirror captured errors with every identifier replaced by a synthetic value and every service
// host replaced by a reserved example host, per this repository's review policy; the nesting,
// codes and messages that the retry decision depends on are preserved exactly.

// regionPipelinePath points at the real region pipeline. Its Go template markers all sit
// inside quoted strings, so the raw file parses as plain YAML.
const regionPipelinePath = "../../../../dev-infrastructure/region-pipeline.yaml"

// regionInfraStep loads the real regional/infra step from the region pipeline.
func regionInfraStep(t *testing.T) types.Step {
	t.Helper()
	data, err := os.ReadFile(regionPipelinePath)
	require.NoError(t, err, "failed to read %s", regionPipelinePath)
	var pipeline types.Pipeline
	require.NoError(t, yaml.Unmarshal(data, &pipeline), "%s must parse as plain YAML", regionPipelinePath)
	for _, rg := range pipeline.ResourceGroups {
		if rg.ResourceGroupMeta == nil || rg.Name != "regional" {
			continue
		}
		for _, step := range rg.Steps {
			if step.StepName() == "infra" {
				return step
			}
		}
	}
	t.Fatalf("step regional/infra not found in %s", regionPipelinePath)
	return nil
}

func TestRegionInfraAutomatedRetryConfig(t *testing.T) {
	retry := regionInfraStep(t).AutomatedRetries()
	require.NotNil(t, retry, "regional/infra must configure automatedRetry")
	assert.Equal(t, 4, retry.MaximumRetryCount, "regional/infra maximumRetryCount")
	assert.Equal(t, "2m", retry.DurationBetweenRetries, "regional/infra durationBetweenRetries")
	assert.Contains(t, retry.ErrorContainsAny, "RequestTimeout",
		"regional/infra must retry on a nested RequestTimeout (ARO-30635)")
	assert.Contains(t, retry.ErrorContainsAny, "exceeded maximum alloted time",
		"regional/infra must retry on the Cosmos account-creation timeout message (ARO-30635)")
}

func TestShouldRetryErrorRegionInfraARO30635(t *testing.T) {
	step := regionInfraStep(t)
	testCases := []struct {
		name        string
		fixture     string
		shouldRetry bool
	}{
		{
			// pull-ci-Azure-ARO-HCP-main-e2e-parallel build 2118429933473632256 (PR 7937):
			// Cosmos DB account creation timed out server-side after ~6.5 minutes and ARM
			// wrapped the RequestTimeout in a terminal DeploymentFailed. None of the 16
			// known occurrences (2026-10-29 to 2026-11-12) retried, which is the gap
			// ARO-30635 tracks. The fixture mirrors that error with synthetic identifiers
			// and example hosts; the Cosmos backend diagnostics span is elided.
			name:        "nested Cosmos RequestTimeout retries",
			fixture:     "aro30635-cosmos-requesttimeout.txt",
			shouldRetry: true,
		},
		{
			// Build 2119920908901552128: a deployment failed validation (Rules.Count out
			// of range). Permanent — re-submitting the same template cannot succeed.
			// Mirrored with synthetic identifiers and example hosts.
			name:        "stack BadRequest does not retry",
			fixture:     "aro30635-stack-badrequest-rulescount.txt",
			shouldRetry: false,
		},
		{
			// Build 2126044788829458432: the stack was still in a non-terminal state when
			// the PUT landed. An orchestration conflict, not a transient resource failure.
			// Mirrored with synthetic identifiers and example hosts.
			name:        "stack 409 non-terminal state does not retry",
			fixture:     "aro30635-stack-conflict-409-nonterminal.txt",
			shouldRetry: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			errText, err := os.ReadFile(filepath.Join("testdata", tc.fixture))
			require.NoError(t, err, "failed to read fixture %s", tc.fixture)
			assert.Equal(t, tc.shouldRetry, shouldRetryError(step, errors.New(string(errText))),
				"fixture %s vs regional/infra errorContainsAny", tc.fixture)
		})
	}
}
