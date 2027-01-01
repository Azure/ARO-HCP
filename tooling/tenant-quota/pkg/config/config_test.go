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

package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// minimalValidTenant returns a TenantConfig with all required fields set.
func minimalValidTenant() TenantConfig {
	return TenantConfig{
		TenantID:                       "tenant-id-1",
		ClientIDKeyVaultSecretName:     "sp-client-id",
		ClientSecretKeyVaultSecretName: "kv-secret",
	}
}

// minimalValidConfig returns a Config with all required fields and no optional ones.
// The failure-pattern controller always runs, so its Kusto inputs are required.
func minimalValidConfig() Config {
	return Config{
		Tenants: []TenantConfig{minimalValidTenant()},
		CIJobOutcomes: CIJobOutcomesConfig{
			ClusterURI: "http://localhost:8080", IngestionURI: "http://localhost:8081", Database: "local",
			TestNames:   KustoTableConfig{Table: "ciTestNames"},
			TestResults: KustoTableConfig{Table: "ciTestResults"},
		},
		CIFailurePatterns: CIFailurePatternsConfig{
			Results: KustoTableConfig{Table: "ciFailurePatterns", IngestionMapping: "ciFailurePatternsMapping"},
			Control: KustoTableConfig{Table: "ciFailurePatternControl", IngestionMapping: "ciFailurePatternControlMapping"},
		},
		CIRunRefs:      CIRunRefsConfig{Refs: KustoTableConfig{Table: "ciRunRefs", IngestionMapping: "ciRunRefsMapping"}},
		CIPullRequests: CIPullRequestsConfig{PullRequests: KustoTableConfig{Table: "ciPullRequests", IngestionMapping: "ciPullRequestsMapping"}, Repository: ProwRepositoryConfig{Org: "Azure", Name: "ARO-HCP"}},
	}
}

// failurePatternsYAML is the runtime YAML the always-on CI controllers need.
const failurePatternsYAML = `
ciJobOutcomes:
  clusterURI: "http://localhost:8080"
  ingestionURI: "http://localhost:8081"
  database: local
  testNames:
    table: ciTestNames
  testResults:
    table: ciTestResults
ciFailurePatterns:
  results:
    table: ciFailurePatterns
    ingestionMapping: ciFailurePatternsMapping
  control:
    table: ciFailurePatternControl
    ingestionMapping: ciFailurePatternControlMapping
ciRunRefs:
  refs:
    table: ciRunRefs
    ingestionMapping: ciRunRefsMapping
ciPullRequests:
  pullRequests:
    table: ciPullRequests
    ingestionMapping: ciPullRequestsMapping
  repository:
    org: Azure
    name: ARO-HCP
`

// writeYAML writes content to a temp file and returns the path.
func writeYAML(t *testing.T, content string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "config-*.yaml")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close temp file: %v", err)
	}
	return f.Name()
}

// boolPtr is a helper to get a pointer to a bool literal.
func boolPtr(b bool) *bool { return &b }

func TestConfigValidate(t *testing.T) {
	type testCase struct {
		name       string
		cfg        Config
		mutate     func(*Config)
		wantErrSub string
		assertions func(t *testing.T, cfg Config)
	}

	testCases := []testCase{
		{
			name: "defaults",
			cfg:  minimalValidConfig(),
			assertions: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.ExitOnPanic {
					t.Fatal("exitOnPanic must default to false")
				}
				if cfg.GetInterval() != DefaultInterval {
					t.Fatalf("interval: got %v, want %v", cfg.GetInterval(), DefaultInterval)
				}
				if cfg.GetTimeout() != DefaultTimeout {
					t.Fatalf("timeout: got %v, want %v", cfg.GetTimeout(), DefaultTimeout)
				}
				if cfg.GetCacheTTL() != DefaultCacheTTL {
					t.Fatalf("cacheTTL: got %v, want %v", cfg.GetCacheTTL(), DefaultCacheTTL)
				}
				if cfg.Prow.GetInterval() != DefaultProwInterval {
					t.Fatalf("prow interval: got %v, want %v", cfg.Prow.GetInterval(), DefaultProwInterval)
				}
				if cfg.Prow.GetRetention() != DefaultProwRetention {
					t.Fatalf("prow retention: got %v, want %v", cfg.Prow.GetRetention(), DefaultProwRetention)
				}
			},
		},
		{
			name: "explicit durations",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Interval = "5m"
				cfg.Timeout = "10s"
				cfg.CacheTTL = "1h"
			},
			assertions: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.GetInterval() != 5*time.Minute {
					t.Fatalf("interval: got %v, want 5m", cfg.GetInterval())
				}
				if cfg.GetTimeout() != 10*time.Second {
					t.Fatalf("timeout: got %v, want 10s", cfg.GetTimeout())
				}
				if cfg.GetCacheTTL() != time.Hour {
					t.Fatalf("cacheTTL: got %v, want 1h", cfg.GetCacheTTL())
				}
			},
		},
		{
			name:       "bad interval",
			cfg:        minimalValidConfig(),
			mutate:     func(cfg *Config) { cfg.Interval = "notaduration" },
			wantErrSub: "invalid interval",
		},
		{
			name:       "zero interval",
			cfg:        minimalValidConfig(),
			mutate:     func(cfg *Config) { cfg.Interval = "0s" },
			wantErrSub: "interval must be positive",
		},
		{
			name:       "negative interval",
			cfg:        minimalValidConfig(),
			mutate:     func(cfg *Config) { cfg.Interval = "-1m" },
			wantErrSub: "interval must be positive",
		},
		{
			name:       "bad timeout",
			cfg:        minimalValidConfig(),
			mutate:     func(cfg *Config) { cfg.Timeout = "xyz" },
			wantErrSub: "invalid timeout",
		},
		{
			name:       "bad cacheTTL",
			cfg:        minimalValidConfig(),
			mutate:     func(cfg *Config) { cfg.CacheTTL = "bad" },
			wantErrSub: "invalid cacheTTL",
		},
		{
			name: "valid prow config",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Prow = validProwConfig()
				cfg.Prow.Interval = "10m"
				cfg.Prow.Retention = "48h"
				cfg.Prow.ExcludeJobs = []string{" excluded-job "}
			},
			assertions: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.Prow.GetInterval() != 10*time.Minute {
					t.Fatalf("prow interval: got %v, want 10m", cfg.Prow.GetInterval())
				}
				if cfg.Prow.GetRetention() != 48*time.Hour {
					t.Fatalf("prow retention: got %v, want 48h", cfg.Prow.GetRetention())
				}
				if len(cfg.Prow.ExcludeJobs) != 1 || cfg.Prow.ExcludeJobs[0] != "excluded-job" {
					t.Fatalf("prow excludeJobs: got %v", cfg.Prow.ExcludeJobs)
				}
			},
		},
		{
			name: "prow disabled allows empty connection settings",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Prow = ProwConfig{Enabled: false}
			},
		},
		{
			name: "prow invalid base URL",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Prow = validProwConfig()
				cfg.Prow.BaseURL = "not-a-url"
			},
			wantErrSub: "prow.baseURL",
		},
		{
			name: "prow missing repository org",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Prow = validProwConfig()
				cfg.Prow.Repository.Org = ""
			},
			wantErrSub: "prow.repository.org is required",
		},
		{
			name: "prow missing repository name",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Prow = validProwConfig()
				cfg.Prow.Repository.Name = ""
			},
			wantErrSub: "prow.repository.name is required",
		},
		{
			name: "prow empty exclusion",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Prow = validProwConfig()
				cfg.Prow.ExcludeJobs = []string{""}
			},
			wantErrSub: "prow.excludeJobs[0] must not be empty",
		},
		{
			name: "prow duplicate exclusions are deduplicated",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Prow = validProwConfig()
				cfg.Prow.ExcludeJobs = []string{" job-b ", "job-a", "job-b"}
			},
			assertions: func(t *testing.T, cfg Config) {
				t.Helper()
				if !slices.Equal(cfg.Prow.ExcludeJobs, []string{"job-a", "job-b"}) {
					t.Fatalf("prow excludeJobs: got %v, want [job-a job-b]", cfg.Prow.ExcludeJobs)
				}
			},
		},
		{
			name: "prow empty tracked job",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Prow = validProwConfig()
				cfg.Prow.TrackedJobs = []string{" "}
			},
			wantErrSub: "prow.trackedJobs[0] must not be empty",
		},
		{
			name: "prow tracked job that is also excluded",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Prow = validProwConfig()
				cfg.Prow.ExcludeJobs = []string{"job-a"}
				cfg.Prow.TrackedJobs = []string{" job-a "}
			},
			wantErrSub: `prow.trackedJobs[0] "job-a" is also excluded`,
		},
		{
			name: "prow tracked jobs are trimmed and deduplicated",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Prow = validProwConfig()
				cfg.Prow.TrackedJobs = []string{" job-b ", "job-a", "job-b"}
			},
			assertions: func(t *testing.T, cfg Config) {
				t.Helper()
				if !slices.Equal(cfg.Prow.TrackedJobs, []string{"job-a", "job-b"}) {
					t.Fatalf("prow trackedJobs: got %v, want [job-a job-b]", cfg.Prow.TrackedJobs)
				}
			},
		},
		{
			name: "prow gcsBucket must be a bucket name",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Prow = validProwConfig()
				cfg.Prow.GCSBucket = "gs://test-platform-results-public"
			},
			wantErrSub: "prow.gcsBucket must be a bucket name",
		},
		{
			name:       "no tenants",
			cfg:        Config{},
			wantErrSub: "at least one tenant must be configured",
		},
		{
			name: "missing tenantId",
			cfg: Config{
				Tenants: []TenantConfig{
					{ClientIDKeyVaultSecretName: "sp", ClientSecretKeyVaultSecretName: "kv"},
				},
			},
			wantErrSub: "tenant[0]: tenantId is required",
		},
		{
			name: "missing clientIdKeyVaultSecretName",
			cfg: Config{
				Tenants: []TenantConfig{
					{TenantID: "tid", ClientSecretKeyVaultSecretName: "kv"},
				},
			},
			wantErrSub: "tenant[0]: clientIdKeyVaultSecretName is required",
		},
		{
			name: "missing clientSecretKeyVaultSecretName",
			cfg: Config{
				Tenants: []TenantConfig{
					{TenantID: "tid", ClientIDKeyVaultSecretName: "sp"},
				},
			},
			wantErrSub: "tenant[0]: clientSecretKeyVaultSecretName is required",
		},
		{
			name: "duplicate tenantId",
			cfg: Config{
				Tenants: []TenantConfig{
					minimalValidTenant(),
					minimalValidTenant(),
				},
			},
			wantErrSub: `tenant[1]: duplicate tenantId "tenant-id-1"`,
		},
		{
			name: "missing subscription name",
			cfg: Config{
				Tenants: []TenantConfig{
					func() TenantConfig {
						tenant := minimalValidTenant()
						tenant.Subscriptions = []SubscriptionConfig{{Regions: []string{"eastus"}}}
						return tenant
					}(),
				},
			},
			wantErrSub: "tenant[0].subscriptions[0]: name is required",
		},
		{
			name: "missing subscription regions",
			cfg: Config{
				Tenants: []TenantConfig{
					func() TenantConfig {
						tenant := minimalValidTenant()
						tenant.Subscriptions = []SubscriptionConfig{{Name: "sub"}}
						return tenant
					}(),
				},
			},
			wantErrSub: "tenant[0].subscriptions[0]: at least one region is required",
		},
		{
			name: "valid subscriptions",
			cfg:  minimalValidConfig(),
			mutate: func(cfg *Config) {
				cfg.Tenants[0].Subscriptions = []SubscriptionConfig{
					{Name: "prod", Regions: []string{"eastus", "westus"}},
				}
			},
		},
	}

	for _, tc := range testCases {

		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			if tc.mutate != nil {
				tc.mutate(&cfg)
			}

			err := cfg.Validate()
			if tc.wantErrSub != "" {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.assertions != nil {
				tc.assertions(t, cfg)
			}
		})
	}
}

func validProwConfig() ProwConfig {
	return ProwConfig{
		Enabled: true,
		BaseURL: "https://prow.ci.openshift.org",
		Repository: ProwRepositoryConfig{
			Org:  "Azure",
			Name: "ARO-HCP",
		},
	}
}

func TestLoadFromFile(t *testing.T) {
	type testCase struct {
		name       string
		setup      func(t *testing.T) string
		assertions func(t *testing.T, cfg *Config, err error)
	}

	testCases := []testCase{
		{
			name: "valid",
			setup: func(t *testing.T) string {
				t.Helper()
				return writeYAML(t, failurePatternsYAML+`
exitOnPanic: true
prow:
  enabled: true
  baseURL: "https://prow.ci.openshift.org"
  repository:
    org: "Azure"
    name: "ARO-HCP"
  excludeJobs:
    - "excluded-job"
tenants:
  - tenantId: "tid-1"
    clientIdKeyVaultSecretName: "sp-id"
    clientSecretKeyVaultSecretName: "kv-secret"
    subscriptions:
      - name: "prod"
        regions:
          - eastus
`)
			},
			assertions: func(t *testing.T, cfg *Config, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if cfg == nil {
					t.Fatal("expected config, got nil")
					return
				}
				if len(cfg.Tenants) != 1 {
					t.Fatalf("tenants: got %d, want 1", len(cfg.Tenants))
				}
				if cfg.Tenants[0].TenantID != "tid-1" {
					t.Fatalf("tenantId: got %q, want %q", cfg.Tenants[0].TenantID, "tid-1")
				}
				if len(cfg.Tenants[0].Subscriptions) != 1 {
					t.Fatalf("subscriptions: got %d, want 1", len(cfg.Tenants[0].Subscriptions))
				}
				if cfg.Tenants[0].Subscriptions[0].Name != "prod" {
					t.Fatalf("subscription name: got %q, want %q", cfg.Tenants[0].Subscriptions[0].Name, "prod")
				}
				if cfg.Tenants[0].Subscriptions[0].SubscriptionID != "" {
					t.Fatalf("subscriptionId: got %q, want empty runtime-resolved value", cfg.Tenants[0].Subscriptions[0].SubscriptionID)
				}
				if !cfg.Prow.Enabled || cfg.Prow.Repository.Name != "ARO-HCP" {
					t.Fatalf("prow config: got %#v", cfg.Prow)
				}
				if !cfg.ExitOnPanic {
					t.Fatal("exitOnPanic must accept an explicit true value")
				}
			},
		},
		{
			name: "not found",
			setup: func(t *testing.T) string {
				t.Helper()
				return filepath.Join(t.TempDir(), "nonexistent.yaml")
			},
			assertions: func(t *testing.T, _ *Config, err error) {
				t.Helper()
				if err == nil {
					t.Fatal("expected error for missing file")
				}
				if !strings.Contains(err.Error(), "read config file") {
					t.Fatalf("expected read error, got %v", err)
				}
			},
		},
		{
			name: "ignores legacy role assignment limit",
			setup: func(t *testing.T) string {
				t.Helper()
				return writeYAML(t, failurePatternsYAML+`
tenants:
  - tenantId: "tid-1"
    clientIdKeyVaultSecretName: "sp-id"
    clientSecretKeyVaultSecretName: "kv-secret"
    subscriptions:
      - name: "prod"
        roleAssignmentLimit: 8000
        regions:
          - eastus
`)
			},
			assertions: func(t *testing.T, cfg *Config, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(cfg.Tenants[0].Subscriptions) != 1 {
					t.Fatalf("subscriptions: got %d, want 1", len(cfg.Tenants[0].Subscriptions))
				}
			},
		},
		{
			name: "invalid yaml",
			setup: func(t *testing.T) string {
				t.Helper()
				return writeYAML(t, "{ this is: [not valid yaml")
			},
			assertions: func(t *testing.T, _ *Config, err error) {
				t.Helper()
				if err == nil {
					t.Fatal("expected error for invalid YAML")
				}
				if !strings.Contains(err.Error(), "parse config file") {
					t.Fatalf("expected parse error, got %v", err)
				}
			},
		},
		{
			name: "fails validation",
			setup: func(t *testing.T) string {
				t.Helper()
				return writeYAML(t, "tenants: []\n")
			},
			assertions: func(t *testing.T, _ *Config, err error) {
				t.Helper()
				if err == nil {
					t.Fatal("expected validation error for empty tenants")
				}
				if !strings.Contains(err.Error(), "at least one tenant must be configured") {
					t.Fatalf("expected validation error, got %v", err)
				}
			},
		},
	}

	for _, tc := range testCases {

		t.Run(tc.name, func(t *testing.T) {
			path := tc.setup(t)
			cfg, err := LoadFromFile(path)
			tc.assertions(t, cfg, err)
		})
	}
}

func TestConfigHasSubscriptions(t *testing.T) {
	withSubs := minimalValidTenant()
	withSubs.Subscriptions = []SubscriptionConfig{
		{Name: "s", Regions: []string{"eastus"}},
	}

	type testCase struct {
		name    string
		tenants []TenantConfig
		want    bool
	}

	testCases := []testCase{
		{name: "no tenants", tenants: nil, want: false},
		{name: "tenant without subs", tenants: []TenantConfig{minimalValidTenant()}, want: false},
		{name: "tenant with subs", tenants: []TenantConfig{withSubs}, want: true},
		{name: "mixed", tenants: []TenantConfig{minimalValidTenant(), withSubs}, want: true},
	}

	for _, tc := range testCases {

		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Tenants: tc.tenants}
			if got := cfg.HasSubscriptions(); got != tc.want {
				t.Fatalf("HasSubscriptions() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTenantConfigGetScope(t *testing.T) {
	type testCase struct {
		name   string
		tenant TenantConfig
		want   string
	}

	testCases := []testCase{
		{
			name:   "custom scope",
			tenant: TenantConfig{Scope: "https://custom.example.com/.default"},
			want:   "https://custom.example.com/.default",
		},
		{
			name:   "default scope",
			tenant: TenantConfig{},
			want:   DefaultScope,
		},
	}

	for _, tc := range testCases {

		t.Run(tc.name, func(t *testing.T) {
			if got := tc.tenant.GetScope(); got != tc.want {
				t.Fatalf("GetScope() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTenantConfigGetDisplayName(t *testing.T) {
	type testCase struct {
		name   string
		tenant TenantConfig
		want   string
	}

	testCases := []testCase{
		{
			name:   "with name",
			tenant: TenantConfig{TenantID: "tid", TenantName: "My Tenant"},
			want:   "My Tenant",
		},
		{
			name:   "falls back to id",
			tenant: TenantConfig{TenantID: "tid"},
			want:   "tid",
		},
	}

	for _, tc := range testCases {

		t.Run(tc.name, func(t *testing.T) {
			if got := tc.tenant.GetDisplayName(); got != tc.want {
				t.Fatalf("GetDisplayName() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTenantConfigIsDirectoryQuotaEnabled(t *testing.T) {
	type testCase struct {
		name   string
		tenant TenantConfig
		want   bool
	}

	testCases := []testCase{
		{
			name:   "nil defaults to true",
			tenant: TenantConfig{},
			want:   true,
		},
		{
			name:   "explicit true",
			tenant: TenantConfig{DirectoryQuota: boolPtr(true)},
			want:   true,
		},
		{
			name:   "explicit false",
			tenant: TenantConfig{DirectoryQuota: boolPtr(false)},
			want:   false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.tenant.IsDirectoryQuotaEnabled(); got != tc.want {
				t.Fatalf("IsDirectoryQuotaEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

// A missing scheme is accepted by url.Parse, so without an explicit check it
// only surfaces as a connection error once the collector is already running.
func TestCIJobOutcomesConfigValidatesEndpoints(t *testing.T) {
	valid := func() CIJobOutcomesConfig {
		return CIJobOutcomesConfig{
			Enabled:      true,
			ClusterURI:   "https://hcp-dev-us-2.eastus2.kusto.windows.net",
			IngestionURI: "https://ingest-hcp-dev-us-2.eastus2.kusto.windows.net",
			Database:     "ServiceLogs",
			Outcomes:     KustoTableConfig{Table: "ciJobOutcomes", IngestionMapping: "ciJobOutcomesMapping"},
			TestNames:    KustoTableConfig{Table: "ciTestNames", IngestionMapping: "ciTestNamesMapping"},
			TestResults:  KustoTableConfig{Table: "ciTestResults", IngestionMapping: "ciTestResultsMapping"},
			Discovered:   KustoTableConfig{Table: "ciDiscoveredJobs", IngestionMapping: "ciDiscoveredJobsMapping"},
			Processed:    KustoTableConfig{Table: "ciProcessedJobs", IngestionMapping: "ciProcessedJobsMapping"},
			JobFilter:    "e2e-parallel",
		}
	}

	fullySpecified := valid()
	if err := fullySpecified.validate(); err != nil {
		t.Fatalf("a fully specified config must validate, got %v", err)
	}

	for _, testCase := range []struct {
		name   string
		mutate func(*CIJobOutcomesConfig)
	}{
		{
			name:   "cluster URI without a scheme",
			mutate: func(c *CIJobOutcomesConfig) { c.ClusterURI = "hcp-dev-us-2.eastus2.kusto.windows.net" },
		},
		{
			name:   "ingestion URI without a scheme",
			mutate: func(c *CIJobOutcomesConfig) { c.IngestionURI = "ingest-hcp-dev-us-2.eastus2.kusto.windows.net" },
		},
		{
			name:   "empty cluster URI",
			mutate: func(c *CIJobOutcomesConfig) { c.ClusterURI = "" },
		},
		{
			name:   "missing discovered table",
			mutate: func(c *CIJobOutcomesConfig) { c.Discovered.Table = "" },
		},
		{
			name:   "missing discovered ingestion mapping",
			mutate: func(c *CIJobOutcomesConfig) { c.Discovered.IngestionMapping = "" },
		},
		{
			name:   "missing processed table",
			mutate: func(c *CIJobOutcomesConfig) { c.Processed.Table = "" },
		},
		{
			name:   "missing processed ingestion mapping",
			mutate: func(c *CIJobOutcomesConfig) { c.Processed.IngestionMapping = "" },
		},
		{
			name:   "missing test names table",
			mutate: func(c *CIJobOutcomesConfig) { c.TestNames.Table = "" },
		},
		{
			name:   "missing test results ingestion mapping",
			mutate: func(c *CIJobOutcomesConfig) { c.TestResults.IngestionMapping = "" },
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := valid()
			testCase.mutate(&cfg)
			if err := cfg.validate(); err == nil {
				t.Error("expected validation to fail, got nil")
			}
		})
	}

	// Nothing is reachable while disabled, so an unset config must not block startup.
	disabled := &CIJobOutcomesConfig{Enabled: false}
	if err := disabled.validate(); err != nil {
		t.Errorf("a disabled config must validate, got %v", err)
	}
}

func TestCIJobOutcomesExample(t *testing.T) {
	cfg, err := LoadCIJobOutcomesFromFile("../../ci-outcomes.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.CIJobOutcomes.Enabled {
		t.Error("collector-only loading must enable CI job outcomes")
	}
	for name, table := range map[string]KustoTableConfig{
		"ciJobOutcomes":    cfg.CIJobOutcomes.Outcomes,
		"ciTestNames":      cfg.CIJobOutcomes.TestNames,
		"ciTestResults":    cfg.CIJobOutcomes.TestResults,
		"ciDiscoveredJobs": cfg.CIJobOutcomes.Discovered,
		"ciProcessedJobs":  cfg.CIJobOutcomes.Processed,
	} {
		if table.Table != name || table.IngestionMapping != name+"Mapping" {
			t.Errorf("example table %s: got %+v", name, table)
		}
	}
	if cfg.CIJobOutcomes.GCSBucket != DefaultCIJobOutcomesGCSBucket || cfg.CIJobOutcomes.JobFilter != "e2e-parallel" {
		t.Errorf("unexpected example discovery source: bucket %q, job filter %q", cfg.CIJobOutcomes.GCSBucket, cfg.CIJobOutcomes.JobFilter)
	}
}

func TestCIJobOutcomesControllerSettings(t *testing.T) {
	for _, tc := range []struct {
		name             string
		yaml             string
		durations        []time.Duration
		workers          int
		discoveryWorkers int
		cacheSize        int
		gcsBucket        string
	}{
		{
			name:             "defaults",
			yaml:             "{}",
			durations:        []time.Duration{15 * time.Minute, 24 * time.Hour, 12 * time.Hour, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute, 15 * time.Minute},
			workers:          10,
			discoveryWorkers: 2,
			cacheSize:        20000,
			gcsBucket:        "test-platform-results-public",
		},
		{
			name:             "explicit settings",
			yaml:             "interval: 1m\nwindow: 48h\nrepairInterval: 6h\noverlap: 2h\nworkers: 3\ncacheSize: 100\ncacheTTL: 2m\ndiscoveryInterval: 5m\ncompletionDelay: 3m\ndiscoveryWorkers: 4\ngcsBucket: custom-results\n",
			durations:        []time.Duration{time.Minute, 48 * time.Hour, 6 * time.Hour, 2 * time.Hour, 2 * time.Minute, 5 * time.Minute, 3 * time.Minute},
			workers:          3,
			discoveryWorkers: 4,
			cacheSize:        100,
			gcsBucket:        "custom-results",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg CIJobOutcomesConfig
			if err := yaml.Unmarshal([]byte(tc.yaml), &cfg); err != nil {
				t.Fatal(err)
			}
			if err := cfg.validate(); err != nil {
				t.Fatal(err)
			}
			got := []time.Duration{cfg.GetInterval(), cfg.GetWindow(), cfg.GetRepairInterval(), cfg.GetOverlap(), cfg.GetCacheTTL(), cfg.GetDiscoveryInterval(), cfg.GetCompletionDelay()}
			if !slices.Equal(got, tc.durations) {
				t.Errorf("controller durations: got %v, want %v", got, tc.durations)
			}
			if cfg.GetWorkers() != tc.workers || cfg.GetCacheSize() != tc.cacheSize {
				t.Errorf("workers/cache size: got %d/%d, want %d/%d", cfg.GetWorkers(), cfg.GetCacheSize(), tc.workers, tc.cacheSize)
			}
			if cfg.GetDiscoveryWorkers() != tc.discoveryWorkers {
				t.Errorf("discovery workers: got %d, want %d", cfg.GetDiscoveryWorkers(), tc.discoveryWorkers)
			}
			if cfg.GCSBucket != tc.gcsBucket {
				t.Errorf("GCS bucket: got %q, want %q", cfg.GCSBucket, tc.gcsBucket)
			}
		})
	}
}

func TestCIJobOutcomesStartupSince(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want time.Time
	}{
		{yaml: "{}"},
		{yaml: `startupSince: ""`},
		{yaml: `startupSince: "2026-09-15T00:00:00Z"`, want: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)},
		{yaml: `startupSince: "2026-09-15T02:00:00+02:00"`, want: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)},
	} {
		t.Run(tc.yaml, func(t *testing.T) {
			var cfg CIJobOutcomesConfig
			if err := yaml.Unmarshal([]byte(tc.yaml), &cfg); err != nil {
				t.Fatal(err)
			}
			if err := cfg.validate(); err != nil {
				t.Fatal(err)
			}
			if !cfg.GetStartupSince().Equal(tc.want) {
				t.Errorf("startup since: got %v, want %v", cfg.GetStartupSince(), tc.want)
			}
			cfg.StartupSince = ""
			if err := cfg.validate(); err != nil {
				t.Fatal(err)
			}
			if !cfg.GetStartupSince().IsZero() {
				t.Error("clearing startupSince must clear the parsed timestamp")
			}
		})
	}
}

func TestCIJobOutcomesControllerSettingsValidation(t *testing.T) {
	for _, field := range []string{"interval", "discoveryInterval", "completionDelay", "window", "repairInterval", "overlap", "cacheTTL", "workers", "discoveryWorkers", "cacheSize", "startupSince", "gcsBucket"} {
		invalid := []string{"0s", "-1s", "invalid"}
		if field == "workers" || field == "discoveryWorkers" || field == "cacheSize" {
			invalid = []string{"0", "-1"}
		}
		if field == "startupSince" {
			invalid = []string{"invalid", "2026-09-15", "2026-09-15T00:00:00", "2026-09-31T00:00:00Z"}
		}
		if field == "gcsBucket" {
			invalid = []string{"gs://test-platform-results-public", "https://storage.googleapis.com/test-platform-results-public", "bucket/path", "bucket/", "bucket\\path", "' '", "' bucket'", "'bucket name'"}
		}
		for _, value := range invalid {
			t.Run(field+"/"+value, func(t *testing.T) {
				var cfg CIJobOutcomesConfig
				if err := yaml.Unmarshal([]byte(field+": "+value), &cfg); err != nil {
					t.Fatal(err)
				}
				if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "ciJobOutcomes."+field) {
					t.Fatalf("expected validation error for %s, got %v", field, err)
				}
			})
		}
	}
}

func TestFailurePatternsIndependentOfDiscovery(t *testing.T) {
	cfg := minimalValidConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	// Raw discovery remains disabled, without GCS filters, raw write mappings,
	// or discovered/processed ledgers. Only extraction's actual inputs matter.
	if cfg.CIJobOutcomes.Enabled {
		t.Fatal("validation enabled raw discovery")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"missing database", func(c *Config) { c.CIJobOutcomes.Database = "" }, "ciJobOutcomes.database"},
		{"missing input", func(c *Config) { c.CIJobOutcomes.TestNames.Table = "" }, "ciJobOutcomes.testNames.table"},
		{"missing results mapping", func(c *Config) { c.CIFailurePatterns.Results.IngestionMapping = "" }, "ciFailurePatterns.results.ingestionMapping"},
		{"missing control table", func(c *Config) { c.CIFailurePatterns.Control.Table = "" }, "ciFailurePatterns.control.table"},
		{"missing control mapping", func(c *Config) { c.CIFailurePatterns.Control.IngestionMapping = "" }, "ciFailurePatterns.control.ingestionMapping"},
		{"bad endpoint", func(c *Config) { c.CIJobOutcomes.ClusterURI = "localhost" }, "ciJobOutcomes.clusterURI"},
		{"zero workers", func(c *Config) { n := 0; c.CIFailurePatterns.Workers = &n }, "ciFailurePatterns.workers"},
		{"negative cache", func(c *Config) { n := -1; c.CIFailurePatterns.CacheSize = &n }, "ciFailurePatterns.cacheSize"},
		{"zero interval", func(c *Config) { c.CIFailurePatterns.Interval = "0s" }, "ciFailurePatterns.interval"},
		{"bad cache TTL", func(c *Config) { c.CIFailurePatterns.CacheTTL = "-1s" }, "ciFailurePatterns.cacheTTL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := cfg
			tc.mutate(&candidate)
			err := candidate.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v; want error containing %q", err, tc.want)
			}
		})
	}
}

func TestRunRefsAndPullRequestsRequireTheirOwnSettings(t *testing.T) {
	cfg := minimalValidConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.CIPullRequests.GetSweepInterval(); got != DefaultCIPullRequestsSweepInterval {
		t.Fatalf("sweep default = %v", got)
	}
	if got := cfg.CIPullRequests.GetLookback(); got != DefaultCIPullRequestsLookback {
		t.Fatalf("lookback default = %v", got)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"refs mapping", func(c *Config) { c.CIRunRefs.Refs.IngestionMapping = "" }, "ciRunRefs.refs.ingestionMapping"},
		{"refs table", func(c *Config) { c.CIRunRefs.Refs.Table = "" }, "ciRunRefs.refs.table"},
		{"pull request table", func(c *Config) { c.CIPullRequests.PullRequests.Table = "" }, "ciPullRequests.pullRequests.table"},
		{"repository org", func(c *Config) { c.CIPullRequests.Repository.Org = "" }, "ciPullRequests.repository.org"},
		{"repository name", func(c *Config) { c.CIPullRequests.Repository.Name = " " }, "ciPullRequests.repository.name"},
		{"bad lookback", func(c *Config) { c.CIPullRequests.Lookback = "0s" }, "ciPullRequests.lookback"},
		{"bad sweep interval", func(c *Config) { c.CIPullRequests.SweepInterval = "-1m" }, "ciPullRequests.sweepInterval"},
		{"zero workers", func(c *Config) { n := 0; c.CIRunRefs.Workers = &n }, "ciRunRefs.workers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := cfg
			tc.mutate(&candidate)
			err := candidate.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v; want error containing %q", err, tc.want)
			}
		})
	}
}

func validGitHubActionsConfig() GitHubActionsConfig {
	return GitHubActionsConfig{
		Enabled:            true,
		Repository:         ProwRepositoryConfig{Org: "Azure", Name: "ARO-HCP"},
		WorkflowNamePrefix: "Deps & Tools: ",
	}
}

func TestGitHubActionsConfigValidate(t *testing.T) {
	testCases := []struct {
		name       string
		mutate     func(*Config)
		wantErrSub string
		assertions func(*testing.T, Config)
	}{
		{
			name: "defaults when enabled",
			mutate: func(c *Config) {
				c.GitHubActions = validGitHubActionsConfig()
			},
			assertions: func(t *testing.T, c Config) {
				t.Helper()
				if c.GitHubActions.GetBaseURL() != DefaultGitHubActionsBaseURL {
					t.Fatalf("baseURL = %q, want %q", c.GitHubActions.GetBaseURL(), DefaultGitHubActionsBaseURL)
				}
				if c.GitHubActions.GetInterval() != DefaultGitHubActionsInterval {
					t.Fatalf("interval = %v, want %v", c.GitHubActions.GetInterval(), DefaultGitHubActionsInterval)
				}
				if c.GitHubActions.WorkflowNamePrefix != "Deps & Tools: " {
					t.Fatalf("workflowNamePrefix = %q, trailing space lost", c.GitHubActions.WorkflowNamePrefix)
				}
			},
		},
		{
			name: "exclusions normalized and deduplicated",
			mutate: func(c *Config) {
				c.GitHubActions = validGitHubActionsConfig()
				c.GitHubActions.ExcludeWorkflows = []string{" workflow-b ", "workflow-a", "workflow-b"}
				c.GitHubActions.TokenKeyVaultSecretName = " github-readonly-token "
			},
			assertions: func(t *testing.T, c Config) {
				t.Helper()
				if !slices.Equal(c.GitHubActions.ExcludeWorkflows, []string{"workflow-a", "workflow-b"}) {
					t.Fatalf("excludeWorkflows = %v, want [workflow-a workflow-b]", c.GitHubActions.ExcludeWorkflows)
				}
				if c.GitHubActions.TokenKeyVaultSecretName != "github-readonly-token" {
					t.Fatalf("tokenKeyVaultSecretName = %q", c.GitHubActions.TokenKeyVaultSecretName)
				}
			},
		},
		{
			name: "invalid interval",
			mutate: func(c *Config) {
				c.GitHubActions = validGitHubActionsConfig()
				c.GitHubActions.Interval = "0s"
			},
			wantErrSub: "githubActions.interval",
		},
		{
			name: "invalid baseURL",
			mutate: func(c *Config) {
				c.GitHubActions = validGitHubActionsConfig()
				c.GitHubActions.BaseURL = "api.github.com"
			},
			wantErrSub: "githubActions.baseURL",
		},
		{
			name: "missing repository org",
			mutate: func(c *Config) {
				c.GitHubActions = validGitHubActionsConfig()
				c.GitHubActions.Repository.Org = ""
			},
			wantErrSub: "githubActions.repository.org",
		},
		{
			name: "missing repository name",
			mutate: func(c *Config) {
				c.GitHubActions = validGitHubActionsConfig()
				c.GitHubActions.Repository.Name = " "
			},
			wantErrSub: "githubActions.repository.name",
		},
		{
			name: "missing workflowNamePrefix",
			mutate: func(c *Config) {
				c.GitHubActions = validGitHubActionsConfig()
				c.GitHubActions.WorkflowNamePrefix = "   "
			},
			wantErrSub: "githubActions.workflowNamePrefix",
		},
		{
			name: "empty exclusion",
			mutate: func(c *Config) {
				c.GitHubActions = validGitHubActionsConfig()
				c.GitHubActions.ExcludeWorkflows = []string{" "}
			},
			wantErrSub: "githubActions.excludeWorkflows[0]",
		},
		{
			name: "invalid token secret name",
			mutate: func(c *Config) {
				c.GitHubActions = validGitHubActionsConfig()
				c.GitHubActions.TokenKeyVaultSecretName = "bad/secret"
			},
			wantErrSub: "githubActions.tokenKeyVaultSecretName",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimalValidConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if tc.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("got %v; want error containing %q", err, tc.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate() unexpected error: %v", err)
			}
			if tc.assertions != nil {
				tc.assertions(t, cfg)
			}
		})
	}
}
