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

package publish

import (
	"slices"
	"testing"
)

func TestApplicableRequiredChecks(t *testing.T) {
	const policy = `presubmits:
  Azure/ARO-HCP:
  - context: ci/prow/verify
    always_run: true
  - context: ci/prow/alert-gate
    always_run: true
    optional: true
  - context: ci/prow/images
    skip_if_only_changed: '^docs/'
  - context: ci/prow/e2e-parallel-inplace-upgrade
    branches: ['^main$']
    annotations:
      pipeline_skip_if_only_changed: '^docs/'
  - context: ci/prow/manual
  - context: ci/prow/test-other-branch
    always_run: true
    branches: ['^release$']
  - context: ci/prow/test-disabled-on-main
    always_run: true
    skip_branches: ['^main$']
  - context: ci/prow/check-schema
    annotations:
      pipeline_run_if_changed: '\.schema\.json$'
`
	for _, test := range []struct {
		name  string
		files []string
		want  []string
	}{
		{name: "image change requires inplace upgrade but not optional alert gate", files: []string{"config/config.yaml"}, want: []string{pipelineGate, "ci/prow/verify", "ci/prow/images", "ci/prow/e2e-parallel-inplace-upgrade"}},
		{name: "docs do not require image jobs", files: []string{"docs/readme.md"}, want: []string{pipelineGate, "ci/prow/verify"}},
		{name: "mixed change runs matching jobs", files: []string{"docs/config.md", "config/config.schema.json"}, want: []string{pipelineGate, "ci/prow/verify", "ci/prow/images", "ci/prow/e2e-parallel-inplace-upgrade", "ci/prow/check-schema"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			checks, err := applicableRequiredChecks([]byte(policy), "Azure/ARO-HCP", "main", test.files)
			if err != nil || !slices.Equal(checks, test.want) {
				t.Fatalf("required checks = %v, err = %v; want %v", checks, err, test.want)
			}
		})
	}
}
