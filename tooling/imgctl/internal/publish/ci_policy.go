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
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// This readiness context is set by the pipeline controller, not by a presubmit.
	pipelineGate    = "ci/pipeline-gate"
	presubmitsURL   = "https://raw.githubusercontent.com/openshift/release/main/ci-operator/jobs/Azure/ARO-HCP/Azure-ARO-HCP-main-presubmits.yaml"
	presubmitsLimit = 2 << 20
)

// presubmit describes the generated Prow rules needed to select applicable jobs.
type presubmit struct {
	Context           string            `yaml:"context"`
	Optional          bool              `yaml:"optional"`
	AlwaysRun         bool              `yaml:"always_run"`
	Branches          []string          `yaml:"branches"`
	SkipBranches      []string          `yaml:"skip_branches"`
	RunIfChanged      string            `yaml:"run_if_changed"`
	SkipIfOnlyChanged string            `yaml:"skip_if_only_changed"`
	Annotations       map[string]string `yaml:"annotations"`
}

// readRequiredChecks reads the repository's public Prow policy without installation credentials.
func readRequiredChecks(ctx context.Context, repository, branch string, files []string) ([]string, error) {
	if repository != "Azure/ARO-HCP" || branch != "main" {
		return nil, fmt.Errorf("no Prow policy for %s:%s", repository, branch)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, presubmitsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("prepare Prow policy request: %w", err)
	}
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("fetch Prow policy: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch Prow policy: HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, presubmitsLimit+1))
	if err != nil {
		return nil, fmt.Errorf("read Prow policy: %w", err)
	}
	if len(data) > presubmitsLimit {
		return nil, fmt.Errorf("read Prow policy: response exceeds %d bytes", presubmitsLimit)
	}
	return applicableRequiredChecks(data, repository, branch, files)
}

// applicableRequiredChecks includes matching first-stage and pipeline jobs and excludes optional jobs.
func applicableRequiredChecks(data []byte, repository, branch string, files []string) ([]string, error) {
	var policy struct {
		Presubmits map[string][]presubmit `yaml:"presubmits"`
	}
	if err := yaml.Unmarshal(data, &policy); err != nil {
		return nil, fmt.Errorf("decode Prow policy: %w", err)
	}
	jobs := policy.Presubmits[repository]
	if len(jobs) == 0 || len(files) == 0 {
		return nil, fmt.Errorf("cannot select required Prow jobs without policy for %s and changed files", repository)
	}
	checks := []string{pipelineGate}
	for _, job := range jobs {
		if job.Optional {
			continue
		}
		matches, err := job.applies(branch, files)
		if err != nil {
			return nil, fmt.Errorf("evaluate Prow job %q: %w", job.Context, err)
		}
		if matches && job.Context == "" {
			return nil, fmt.Errorf("applicable Prow presubmit has no context")
		}
		if matches && !slices.Contains(checks, job.Context) {
			checks = append(checks, job.Context)
		}
	}
	if len(checks) == 1 {
		return nil, fmt.Errorf("no applicable required Prow presubmits for %s:%s", repository, branch)
	}
	return checks, nil
}

// applies matches the branch and the configured paths. Trigger-only jobs that
// the pipeline does not select are not required for this image proposal.
func (job presubmit) applies(branch string, files []string) (bool, error) {
	if job.AlwaysRun && len(job.Branches) == 0 && len(job.SkipBranches) == 0 {
		return true, nil
	}
	matchesBranch, err := matchesAnyPattern(job.Branches, branch)
	if err != nil || len(job.Branches) != 0 && !matchesBranch {
		return false, err
	}
	skippedBranch, err := matchesAnyPattern(job.SkipBranches, branch)
	if err != nil || skippedBranch {
		return false, err
	}
	if job.AlwaysRun {
		return true, nil
	}
	for _, filter := range [][2]string{
		{job.RunIfChanged, job.SkipIfOnlyChanged},
		{job.Annotations["pipeline_run_if_changed"], job.Annotations["pipeline_skip_if_only_changed"]},
	} {
		for index, expression := range filter {
			if expression == "" {
				continue
			}
			pattern, err := regexp.Compile(expression)
			if err != nil {
				return false, err
			}
			if slices.ContainsFunc(files, func(file string) bool { return pattern.MatchString(file) == (index == 0) }) {
				return true, nil
			}
		}
	}
	return false, nil
}

// matchesAnyPattern evaluates Prow's branch regexes against the PR base ref.
func matchesAnyPattern(patterns []string, value string) (bool, error) {
	for _, expression := range patterns {
		matches, err := regexp.MatchString(expression, value)
		if err != nil || matches {
			return matches, err
		}
	}
	return false, nil
}
