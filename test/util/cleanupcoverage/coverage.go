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

// Package cleanupcoverage verifies that every managed E2E slot subscription has
// a periodic expired-resource-group cleanup job in openshift/release.
package cleanupcoverage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Azure/ARO-HCP/test/cmd/aro-hcp-tests/slot-manager/catalog"
)

const (
	// DefaultReleaseConfig is the ARO-HCP periodic cleanup configuration on
	// openshift/release main.
	DefaultReleaseConfig = "https://raw.githubusercontent.com/openshift/release/main/ci-operator/config/Azure/ARO-HCP/Azure-ARO-HCP-main__periodic-cleanup.yaml"

	defaultTimeout = 30 * time.Second
	maxConfigBytes = 4 << 20
)

// environmentProfiles is the cluster profile each environment's cleanup job
// must use. An environment missing here fails the check, so a new environment
// cannot skip coverage silently.
var environmentProfiles = map[string]string{
	"dev":    "dev",
	"dev-xs": "dev",
	"int":    "int-rh",
	"stg":    "stg-rh",
	"prod":   "prod-rh",
}

// Options are the inputs of a cleanup coverage check.
type Options struct {
	SlotsPath     string
	ReleaseConfig string
	Timeout       time.Duration
}

// DefaultOptions returns the options a local or CI invocation starts from.
func DefaultOptions() Options {
	return Options{
		SlotsPath:     catalog.DefaultCatalogRelPath,
		ReleaseConfig: DefaultReleaseConfig,
		Timeout:       defaultTimeout,
	}
}

// Validate rejects inputs that cannot produce a meaningful result.
func (o Options) Validate() (Options, error) {
	if strings.TrimSpace(o.SlotsPath) == "" {
		return Options{}, errors.New("--slots must not be empty")
	}
	if strings.TrimSpace(o.ReleaseConfig) == "" {
		return Options{}, errors.New("--release-config must not be empty")
	}
	if o.Timeout <= 0 {
		return Options{}, fmt.Errorf("--timeout must be positive, got %s", o.Timeout)
	}
	return o, nil
}

// CompletedOptions holds the loaded inputs ready to compare.
type CompletedOptions struct {
	catalog *catalog.Catalog
	jobs    map[string][]cleanupJob
	source  string
}

// Complete loads the slot catalog and the cleanup configuration.
func (o Options) Complete(ctx context.Context) (CompletedOptions, error) {
	cat, err := catalog.LoadCatalog(o.SlotsPath)
	if err != nil {
		return CompletedOptions{}, fmt.Errorf("load slot catalog %q: %w", o.SlotsPath, err)
	}

	raw, err := loadReleaseConfig(ctx, o.ReleaseConfig, o.Timeout)
	if err != nil {
		return CompletedOptions{}, err
	}

	jobs, err := parseCleanupJobs(raw)
	if err != nil {
		return CompletedOptions{}, fmt.Errorf("parse cleanup config %q: %w", o.ReleaseConfig, err)
	}

	return CompletedOptions{catalog: cat, jobs: jobs, source: o.ReleaseConfig}, nil
}

// Run reports the comparison, listing every subscription that lacks a cleanup
// job with the expected cluster profile.
func (c CompletedOptions) Run(out io.Writer) error {
	result := check(c.catalog, c.jobs)

	for _, skipped := range result.Skipped {
		fmt.Fprintf(out, "skipped unmanaged subscription: %s\n", skipped)
	}

	if len(result.Problems) > 0 {
		return fmt.Errorf("cleanup coverage check failed against %s:\n  %s", c.source, strings.Join(result.Problems, "\n  "))
	}

	fmt.Fprintf(out, "cleanup coverage OK: %d managed subscriptions across %d environments (%d unmanaged subscriptions skipped)\n",
		result.Managed, result.Environments, len(result.Skipped))

	return nil
}

// Result is the outcome of comparing the slot catalog with the cleanup jobs.
type Result struct {
	Environments int
	Managed      int
	Skipped      []string
	Problems     []string
}

// cleanupJob is one expired-resource-group cleanup job from the release config.
type cleanupJob struct {
	name          string
	secretProfile string
}

// releaseConfig is the subset of the ci-operator periodic configuration the
// check reads.
type releaseConfig struct {
	Tests []struct {
		As    string `yaml:"as"`
		Steps struct {
			Env map[string]string `yaml:"env"`
		} `yaml:"steps"`
	} `yaml:"tests"`
}

// parseCleanupJobs indexes expired-resource-group cleanup jobs by the
// subscription display name they target. Jobs that rely on their profile's
// default subscription are not addressable by name and are ignored.
func parseCleanupJobs(raw []byte) (map[string][]cleanupJob, error) {
	var cfg releaseConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}

	jobs := map[string][]cleanupJob{}
	for _, test := range cfg.Tests {
		if !strings.HasPrefix(test.As, "delete-expired-") || !strings.Contains(test.As, "resource-groups") {
			continue
		}

		subscription := strings.TrimSpace(test.Steps.Env["CUSTOMER_SUBSCRIPTION"])
		if subscription == "" {
			continue
		}

		profile := strings.TrimSpace(test.Steps.Env["VAULT_SECRET_PROFILE"])
		if profile == "" {
			profile = "dev"
		}

		jobs[subscription] = append(jobs[subscription], cleanupJob{name: test.As, secretProfile: profile})
	}

	return jobs, nil
}

// check returns every managed slot subscription whose cleanup job is missing or
// uses the wrong cluster profile.
func check(cat *catalog.Catalog, jobs map[string][]cleanupJob) Result {
	result := Result{Environments: len(cat.Environments)}

	environments := make([]string, 0, len(cat.Environments))
	for environment := range cat.Environments {
		environments = append(environments, environment)
	}
	sort.Strings(environments)

	for _, environment := range environments {
		profile, ok := environmentProfiles[environment]
		if !ok {
			result.Problems = append(result.Problems,
				fmt.Sprintf("environment %q has no cleanup profile mapping; add it to environmentProfiles", environment))
			continue
		}

		managed, unmanaged := subscriptions(cat.Environments[environment])
		for _, subscription := range unmanaged {
			result.Skipped = append(result.Skipped, fmt.Sprintf("%s/%s", environment, subscription))
		}

		for _, subscription := range managed {
			result.Managed++
			candidates := jobs[subscription]
			if len(candidates) == 0 {
				result.Problems = append(result.Problems,
					fmt.Sprintf("environment %q subscription %q has no delete-expired resource-groups job (expected VAULT_SECRET_PROFILE %q)", environment, subscription, profile))
				continue
			}
			if containsProfile(candidates, profile) {
				continue
			}
			result.Problems = append(result.Problems,
				fmt.Sprintf("environment %q subscription %q cleanup job uses VAULT_SECRET_PROFILE %q, expected %q", environment, subscription, profiles(candidates), profile))
		}
	}

	sort.Strings(result.Skipped)

	return result
}

// subscriptions returns the managed and unmanaged subscription names of an
// environment. A subscription reached through several pools counts once.
func subscriptions(environment catalog.Environment) ([]string, []string) {
	managed := map[string]bool{}
	for _, pool := range environment.Pools {
		subscription := strings.TrimSpace(pool.Subscriptions.E2E)
		if subscription == "" {
			continue
		}
		managed[subscription] = managed[subscription] || !pool.IsUnmanaged()
	}

	var managedNames, unmanagedNames []string
	for subscription, isManaged := range managed {
		if isManaged {
			managedNames = append(managedNames, subscription)
			continue
		}
		unmanagedNames = append(unmanagedNames, subscription)
	}
	sort.Strings(managedNames)
	sort.Strings(unmanagedNames)

	return managedNames, unmanagedNames
}

// containsProfile reports whether any candidate job uses the given profile.
func containsProfile(jobs []cleanupJob, profile string) bool {
	for _, job := range jobs {
		if job.secretProfile == profile {
			return true
		}
	}
	return false
}

// profiles returns the distinct profiles of the candidate jobs, sorted.
func profiles(jobs []cleanupJob) string {
	seen := map[string]bool{}
	var names []string
	for _, job := range jobs {
		if seen[job.secretProfile] {
			continue
		}
		seen[job.secretProfile] = true
		names = append(names, job.secretProfile)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// loadReleaseConfig reads the cleanup configuration from a local path or URL.
func loadReleaseConfig(ctx context.Context, source string, timeout time.Duration) ([]byte, error) {
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		return fetchReleaseConfig(ctx, source, timeout)
	}

	data, err := os.ReadFile(source)
	if err != nil {
		return nil, fmt.Errorf("read cleanup config %q: %w", source, err)
	}
	return data, nil
}

// fetchReleaseConfig downloads the cleanup configuration.
func fetchReleaseConfig(ctx context.Context, url string, timeout time.Duration) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build cleanup config request %q: %w", url, err)
	}

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch cleanup config %q: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch cleanup config %q: unexpected status %s", url, resp.Status)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxConfigBytes))
	if err != nil {
		return nil, fmt.Errorf("read cleanup config %q: %w", url, err)
	}
	return data, nil
}
