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
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"k8s.io/apimachinery/pkg/util/sets"
)

const (
	DefaultTimeout               = 30 * time.Second
	DefaultInterval              = 15 * time.Minute
	DefaultCacheTTL              = 24 * time.Hour
	DefaultScope                 = "https://graph.microsoft.com/.default"
	DefaultProwInterval          = 5 * time.Minute
	DefaultProwRetention         = 24 * time.Hour
	DefaultGitHubActionsBaseURL  = "https://api.github.com"
	DefaultGitHubActionsInterval = 45 * time.Minute
	// MaxGitHubActionsInterval caps polls so the fixed freshness window in the alert rules (2x the maximum interval) stays valid. Shorter intervals are always valid.
	MaxGitHubActionsInterval = 45 * time.Minute

	DefaultCIJobOutcomesGCSBucket         = "test-platform-results-public"
	DefaultCIJobOutcomesInterval          = 15 * time.Minute
	DefaultCIJobOutcomesDiscoveryInterval = 30 * time.Minute
	DefaultCIJobOutcomesCompletionDelay   = 15 * time.Minute
	// DefaultCIJobOutcomesWindow is the minimum lookback on startup and repair polls.
	DefaultCIJobOutcomesWindow           = 24 * time.Hour
	DefaultCIJobOutcomesRepairInterval   = 12 * time.Hour
	DefaultCIJobOutcomesOverlap          = 10 * time.Minute
	DefaultCIJobOutcomesWorkers          = 10
	DefaultCIJobOutcomesDiscoveryWorkers = 2
	DefaultCIJobOutcomesCacheSize        = 20000
	DefaultCIJobOutcomesCacheTTL         = 15 * time.Minute
	// DefaultCIFailurePatternsInterval is the newest-build poll interval.
	DefaultCIFailurePatternsInterval = 5 * time.Minute
	DefaultCIFailurePatternsWorkers  = 4

	DefaultCIRunRefsInterval = 5 * time.Minute
	DefaultCIRunRefsWorkers  = 4

	DefaultCIPullRequestsInterval      = 5 * time.Minute
	DefaultCIPullRequestsSweepInterval = time.Hour
	// DefaultCIPullRequestsLookback matches the 90-day retention of the Kusto tables.
	DefaultCIPullRequestsLookback = 90 * 24 * time.Hour
)

var gcsBucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
var keyVaultSecretNamePattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,127}$`)

type Config struct {
	ExitOnPanic   bool                `yaml:"exitOnPanic"`
	Interval      string              `yaml:"interval"`
	Timeout       string              `yaml:"timeout"`
	CacheTTL      string              `yaml:"cacheTTL,omitempty"`
	Tenants       []TenantConfig      `yaml:"tenants"`
	Prow          ProwConfig          `yaml:"prow,omitempty"`
	GitHubActions GitHubActionsConfig `yaml:"githubActions,omitempty"`

	CIJobOutcomes     CIJobOutcomesConfig     `yaml:"ciJobOutcomes,omitempty"`
	CIFailurePatterns CIFailurePatternsConfig `yaml:"ciFailurePatterns,omitempty"`
	CIRunRefs         CIRunRefsConfig         `yaml:"ciRunRefs,omitempty"`
	CIPullRequests    CIPullRequestsConfig    `yaml:"ciPullRequests,omitempty"`

	intervalDuration time.Duration
	timeoutDuration  time.Duration
	cacheTTLDuration time.Duration
}

// KustoTableConfig names a destination table and the ingestion mapping declared
// alongside it in the table's own .kql file. The two are separate because a
// mapping is a distinct Kusto object whose name is not derivable from the
// table's.
type KustoTableConfig struct {
	Table            string `yaml:"table"`
	IngestionMapping string `yaml:"ingestionMapping"`
}

// CIJobOutcomesConfig configures recording CI job outcomes in Kusto.
type CIJobOutcomesConfig struct {
	Enabled      bool   `yaml:"enabled"`
	ClusterURI   string `yaml:"clusterURI"`
	IngestionURI string `yaml:"ingestionURI"`
	Database     string `yaml:"database"`

	// Outcomes holds one row per run; TestNames is the test dimension;
	// TestResults joins the two with the per-test outcome and timings.
	Outcomes    KustoTableConfig `yaml:"outcomes"`
	TestNames   KustoTableConfig `yaml:"testNames"`
	TestResults KustoTableConfig `yaml:"testResults"`
	Discovered  KustoTableConfig `yaml:"discovered"`
	Processed   KustoTableConfig `yaml:"processed"`

	GCSBucket         string `yaml:"gcsBucket,omitempty"`
	JobFilter         string `yaml:"jobFilter"`
	Interval          string `yaml:"interval,omitempty"`
	DiscoveryInterval string `yaml:"discoveryInterval,omitempty"`
	CompletionDelay   string `yaml:"completionDelay,omitempty"`
	Window            string `yaml:"window,omitempty"`
	StartupSince      string `yaml:"startupSince,omitempty"`
	RepairInterval    string `yaml:"repairInterval,omitempty"`
	Overlap           string `yaml:"overlap,omitempty"`
	Workers           *int   `yaml:"workers,omitempty"`
	DiscoveryWorkers  *int   `yaml:"discoveryWorkers,omitempty"`
	// CacheSize and CacheTTL bound recent-submission caches.
	CacheSize *int   `yaml:"cacheSize,omitempty"`
	CacheTTL  string `yaml:"cacheTTL,omitempty"`

	intervalDuration          time.Duration
	discoveryIntervalDuration time.Duration
	completionDelayDuration   time.Duration
	windowDuration            time.Duration
	startupSince              time.Time
	repairIntervalDuration    time.Duration
	overlapDuration           time.Duration
	cacheTTLDuration          time.Duration
}

func (c *CIJobOutcomesConfig) GetInterval() time.Duration {
	return c.intervalDuration
}

func (c *CIJobOutcomesConfig) GetDiscoveryInterval() time.Duration {
	return c.discoveryIntervalDuration
}

func (c *CIJobOutcomesConfig) GetCompletionDelay() time.Duration {
	return c.completionDelayDuration
}

func (c *CIJobOutcomesConfig) GetWindow() time.Duration {
	return c.windowDuration
}

func (c *CIJobOutcomesConfig) GetStartupSince() time.Time {
	return c.startupSince
}

func (c *CIJobOutcomesConfig) GetRepairInterval() time.Duration {
	return c.repairIntervalDuration
}

func (c *CIJobOutcomesConfig) GetOverlap() time.Duration {
	return c.overlapDuration
}

func (c *CIJobOutcomesConfig) GetWorkers() int {
	if c.Workers == nil {
		return DefaultCIJobOutcomesWorkers
	}
	return *c.Workers
}

func (c *CIJobOutcomesConfig) GetCacheSize() int {
	if c.CacheSize == nil {
		return DefaultCIJobOutcomesCacheSize
	}
	return *c.CacheSize
}

func (c *CIJobOutcomesConfig) GetDiscoveryWorkers() int {
	if c.DiscoveryWorkers == nil {
		return DefaultCIJobOutcomesDiscoveryWorkers
	}
	return *c.DiscoveryWorkers
}

func (c *CIJobOutcomesConfig) GetCacheTTL() time.Duration {
	return c.cacheTTLDuration
}

func (c *CIJobOutcomesConfig) validate() error {
	if c.GCSBucket == "" {
		c.GCSBucket = DefaultCIJobOutcomesGCSBucket
	}
	if !gcsBucketPattern.MatchString(c.GCSBucket) {
		return fmt.Errorf("ciJobOutcomes.gcsBucket must be a bucket name, not a URL or path, got %q", c.GCSBucket)
	}
	c.startupSince = time.Time{}
	if c.StartupSince != "" {
		parsed, err := time.Parse(time.RFC3339, c.StartupSince)
		if err != nil {
			return fmt.Errorf("invalid ciJobOutcomes.startupSince %q: %w", c.StartupSince, err)
		}
		c.startupSince = parsed
	}
	if err := parseDuration(c.Interval, DefaultCIJobOutcomesInterval, &c.intervalDuration, "ciJobOutcomes.interval"); err != nil {
		return err
	}
	if err := parseDuration(c.DiscoveryInterval, DefaultCIJobOutcomesDiscoveryInterval, &c.discoveryIntervalDuration, "ciJobOutcomes.discoveryInterval"); err != nil {
		return err
	}
	if err := parseDuration(c.CompletionDelay, DefaultCIJobOutcomesCompletionDelay, &c.completionDelayDuration, "ciJobOutcomes.completionDelay"); err != nil {
		return err
	}
	if err := parseDuration(c.Window, DefaultCIJobOutcomesWindow, &c.windowDuration, "ciJobOutcomes.window"); err != nil {
		return err
	}
	if err := parseDuration(c.RepairInterval, DefaultCIJobOutcomesRepairInterval, &c.repairIntervalDuration, "ciJobOutcomes.repairInterval"); err != nil {
		return err
	}
	if err := parseDuration(c.Overlap, DefaultCIJobOutcomesOverlap, &c.overlapDuration, "ciJobOutcomes.overlap"); err != nil {
		return err
	}
	if err := parseDuration(c.CacheTTL, DefaultCIJobOutcomesCacheTTL, &c.cacheTTLDuration, "ciJobOutcomes.cacheTTL"); err != nil {
		return err
	}
	if c.GetWorkers() <= 0 {
		return fmt.Errorf("ciJobOutcomes.workers must be positive, got %d", c.GetWorkers())
	}
	if c.GetDiscoveryWorkers() <= 0 {
		return fmt.Errorf("ciJobOutcomes.discoveryWorkers must be positive, got %d", c.GetDiscoveryWorkers())
	}
	if c.GetCacheSize() <= 0 {
		return fmt.Errorf("ciJobOutcomes.cacheSize must be positive, got %d", c.GetCacheSize())
	}
	if !c.Enabled {
		return nil
	}

	required := map[string]string{
		"ciJobOutcomes.database":  c.Database,
		"ciJobOutcomes.jobFilter": c.JobFilter,
	}
	for prefix, table := range map[string]KustoTableConfig{
		"ciJobOutcomes.outcomes":    c.Outcomes,
		"ciJobOutcomes.testNames":   c.TestNames,
		"ciJobOutcomes.testResults": c.TestResults,
		"ciJobOutcomes.discovered":  c.Discovered,
		"ciJobOutcomes.processed":   c.Processed,
	} {
		required[prefix+".table"] = table.Table
		required[prefix+".ingestionMapping"] = table.IngestionMapping
	}
	for name, value := range required {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s is required", name)
		}
	}

	// Every endpoint is checked here rather than left to fail on first use: a
	// missing scheme is accepted by url.Parse and only surfaces as a connection
	// error once the collector is already running.
	for name, value := range map[string]string{
		"ciJobOutcomes.clusterURI":   c.ClusterURI,
		"ciJobOutcomes.ingestionURI": c.IngestionURI,
	} {
		if err := validateHTTPURL(value); err != nil {
			return fmt.Errorf("%s %w", name, err)
		}
	}
	return nil
}

type ProwConfig struct {
	Enabled     bool                 `yaml:"enabled"`
	BaseURL     string               `yaml:"baseURL"`
	Interval    string               `yaml:"interval,omitempty"`
	Retention   string               `yaml:"retention,omitempty"`
	Repository  ProwRepositoryConfig `yaml:"repository"`
	ExcludeJobs []string             `yaml:"excludeJobs,omitempty"`
	// TrackedJobs lists exact periodic or postsubmit job names whose latest
	// completed run is exported (presubmit artifacts live under a path the
	// reason client does not read). For periodic jobs that run stays exported
	// after it leaves the retention window; it drops out only if Prow
	// garbage-collects it while a newer run is still pending.
	TrackedJobs []string `yaml:"trackedJobs,omitempty"`
	// GCSBucket holds Prow run artifacts; when set, the latest failure of
	// each tracked job is classified from its junit step graph.
	GCSBucket string `yaml:"gcsBucket,omitempty"`

	intervalDuration  time.Duration
	retentionDuration time.Duration
}

type ProwRepositoryConfig struct {
	Org  string `yaml:"org"`
	Name string `yaml:"name"`
}

type TenantConfig struct {
	TenantID                       string               `yaml:"tenantId"`
	TenantName                     string               `yaml:"tenantName,omitempty"`
	ClientIDKeyVaultSecretName     string               `yaml:"clientIdKeyVaultSecretName"`
	ClientSecretKeyVaultSecretName string               `yaml:"clientSecretKeyVaultSecretName"`
	Scope                          string               `yaml:"scope,omitempty"`
	DirectoryQuota                 *bool                `yaml:"directoryQuota,omitempty"`
	Subscriptions                  []SubscriptionConfig `yaml:"subscriptions,omitempty"`
}

type SubscriptionConfig struct {
	Name    string   `yaml:"name"`
	Regions []string `yaml:"regions"`

	// SubscriptionID is resolved at runtime from the Name field using the
	// Azure subscriptions API. Not parsed from config YAML.
	SubscriptionID string `yaml:"-"`
}

func LoadFromFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file %s: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config file: %w", err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// LoadCIJobOutcomesFromFile validates only the selected collector, even when it
// is disabled in the service. Tenant credentials and other collectors are unused.
func LoadCIJobOutcomesFromFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file %s: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config file: %w", err)
	}
	cfg.CIJobOutcomes.Enabled = true
	if err := cfg.CIJobOutcomes.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) Validate() error {
	if err := parseDuration(c.Interval, DefaultInterval, &c.intervalDuration, "interval"); err != nil {
		return err
	}
	if err := parseDuration(c.Timeout, DefaultTimeout, &c.timeoutDuration, "timeout"); err != nil {
		return err
	}
	if err := parseDuration(c.CacheTTL, DefaultCacheTTL, &c.cacheTTLDuration, "cacheTTL"); err != nil {
		return err
	}
	if err := c.Prow.validate(); err != nil {
		return err
	}
	if err := c.GitHubActions.validate(); err != nil {
		return err
	}
	if err := c.CIJobOutcomes.validate(); err != nil {
		return err
	}
	if len(c.Tenants) == 0 {
		return fmt.Errorf("at least one tenant must be configured")
	}

	seen := make(map[string]bool)
	for i, t := range c.Tenants {
		if t.TenantID == "" {
			return fmt.Errorf("tenant[%d]: tenantId is required", i)
		}
		if err := t.ValidateCredentialReferences(); err != nil {
			return fmt.Errorf("tenant[%d]: %w", i, err)
		}
		if seen[t.TenantID] {
			return fmt.Errorf("tenant[%d]: duplicate tenantId %q", i, t.TenantID)
		}
		seen[t.TenantID] = true

		for j, s := range t.Subscriptions {
			if s.Name == "" {
				return fmt.Errorf("tenant[%d].subscriptions[%d]: name is required", i, j)
			}
			if len(s.Regions) == 0 {
				return fmt.Errorf("tenant[%d].subscriptions[%d]: at least one region is required", i, j)
			}
		}
	}

	if err := c.CIRunRefs.validate(); err != nil {
		return err
	}
	if err := c.CIPullRequests.validate(); err != nil {
		return err
	}
	return c.CIFailurePatterns.validate(c.CIJobOutcomes)
}

// validateHTTPURL reports whether value is a usable HTTP or HTTPS endpoint.
func validateHTTPURL(value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fmt.Errorf("is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("must be a valid HTTP or HTTPS URL, got %q", trimmed)
	}
	return nil
}

func (c *ProwConfig) validate() error {
	if err := parseDuration(c.Interval, DefaultProwInterval, &c.intervalDuration, "prow.interval"); err != nil {
		return err
	}
	if err := parseDuration(c.Retention, DefaultProwRetention, &c.retentionDuration, "prow.retention"); err != nil {
		return err
	}
	if !c.Enabled {
		return nil
	}

	parsedURL, err := url.Parse(strings.TrimSpace(c.BaseURL))
	if err != nil || parsedURL.Host == "" || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		return fmt.Errorf("prow.baseURL must be a valid HTTP or HTTPS URL")
	}
	if strings.TrimSpace(c.Repository.Org) == "" {
		return fmt.Errorf("prow.repository.org is required")
	}
	if strings.TrimSpace(c.Repository.Name) == "" {
		return fmt.Errorf("prow.repository.name is required")
	}

	excludedJobs := sets.New[string]()
	for i, jobName := range c.ExcludeJobs {
		normalized := strings.TrimSpace(jobName)
		if normalized == "" {
			return fmt.Errorf("prow.excludeJobs[%d] must not be empty", i)
		}
		excludedJobs.Insert(normalized)
	}
	c.ExcludeJobs = sets.List(excludedJobs)

	trackedJobs := sets.New[string]()
	for i, jobName := range c.TrackedJobs {
		normalized := strings.TrimSpace(jobName)
		if normalized == "" {
			return fmt.Errorf("prow.trackedJobs[%d] must not be empty", i)
		}
		if excludedJobs.Has(normalized) {
			return fmt.Errorf("prow.trackedJobs[%d] %q is also excluded", i, normalized)
		}
		trackedJobs.Insert(normalized)
	}
	c.TrackedJobs = sets.List(trackedJobs)

	if c.GCSBucket != "" && !gcsBucketPattern.MatchString(c.GCSBucket) {
		return fmt.Errorf("prow.gcsBucket must be a bucket name, not a URL or path, got %q", c.GCSBucket)
	}
	return nil
}

func parseDuration(raw string, defaultVal time.Duration, dst *time.Duration, name string) error {
	if raw == "" {
		*dst = defaultVal
		return nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("invalid %s %q: %w", name, raw, err)
	}
	if d <= 0 {
		return fmt.Errorf("%s must be positive, got %v", name, d)
	}
	*dst = d
	return nil
}

func (c *Config) GetInterval() time.Duration {
	return c.intervalDuration
}

func (c *Config) GetTimeout() time.Duration {
	return c.timeoutDuration
}

func (c *Config) GetCacheTTL() time.Duration {
	return c.cacheTTLDuration
}

func (c *ProwConfig) GetInterval() time.Duration {
	return c.intervalDuration
}

func (c *ProwConfig) GetRetention() time.Duration {
	return c.retentionDuration
}

// HasSubscriptions returns true if any tenant has subscription quota monitoring configured.
func (c *Config) HasSubscriptions() bool {
	for _, t := range c.Tenants {
		if len(t.Subscriptions) > 0 {
			return true
		}
	}
	return false
}

func (t *TenantConfig) GetScope() string {
	if t.Scope != "" {
		return t.Scope
	}
	return DefaultScope
}

func (t *TenantConfig) GetDisplayName() string {
	if t.TenantName != "" {
		return t.TenantName
	}
	return t.TenantID
}

// IsDirectoryQuotaEnabled returns true if directory quota collection is enabled.
// Defaults to true when not explicitly set, for backward compatibility.
func (t *TenantConfig) IsDirectoryQuotaEnabled() bool {
	if t.DirectoryQuota == nil {
		return true
	}
	return *t.DirectoryQuota
}

// CIFailurePatternsConfig configures the derived-results controller. Connection
// and raw table settings belong to CIJobOutcomes, independently of raw discovery.
type CIFailurePatternsConfig struct {
	Results   KustoTableConfig `yaml:"results"`
	Control   KustoTableConfig `yaml:"control"`
	Interval  string           `yaml:"interval,omitempty"`
	Workers   *int             `yaml:"workers,omitempty"`
	CacheSize *int             `yaml:"cacheSize,omitempty"`
	CacheTTL  string           `yaml:"cacheTTL,omitempty"`

	intervalDuration time.Duration
	cacheTTLDuration time.Duration
}

func (c *CIFailurePatternsConfig) GetInterval() time.Duration { return c.intervalDuration }
func (c *CIFailurePatternsConfig) GetCacheTTL() time.Duration { return c.cacheTTLDuration }

func (c *CIFailurePatternsConfig) GetWorkers() int {
	if c.Workers == nil {
		return DefaultCIFailurePatternsWorkers
	}
	return *c.Workers
}

func (c *CIFailurePatternsConfig) GetCacheSize() int {
	if c.CacheSize == nil {
		return DefaultCIJobOutcomesCacheSize
	}
	return *c.CacheSize
}

func (c *CIFailurePatternsConfig) validate(raw CIJobOutcomesConfig) error {
	if err := parseDuration(c.Interval, DefaultCIFailurePatternsInterval, &c.intervalDuration, "ciFailurePatterns.interval"); err != nil {
		return err
	}
	if err := parseDuration(c.CacheTTL, DefaultCIJobOutcomesCacheTTL, &c.cacheTTLDuration, "ciFailurePatterns.cacheTTL"); err != nil {
		return err
	}
	if c.GetWorkers() <= 0 {
		return fmt.Errorf("ciFailurePatterns.workers must be positive")
	}
	if c.GetCacheSize() <= 0 {
		return fmt.Errorf("ciFailurePatterns.cacheSize must be positive")
	}
	for name, value := range map[string]string{
		"ciJobOutcomes.database":                     raw.Database,
		"ciJobOutcomes.testNames.table":              raw.TestNames.Table,
		"ciJobOutcomes.testResults.table":            raw.TestResults.Table,
		"ciFailurePatterns.results.table":            c.Results.Table,
		"ciFailurePatterns.results.ingestionMapping": c.Results.IngestionMapping,
		"ciFailurePatterns.control.table":            c.Control.Table,
		"ciFailurePatterns.control.ingestionMapping": c.Control.IngestionMapping,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s is required", name)
		}
	}
	for name, value := range map[string]string{
		"ciJobOutcomes.clusterURI":   raw.ClusterURI,
		"ciJobOutcomes.ingestionURI": raw.IngestionURI,
	} {
		if err := validateHTTPURL(value); err != nil {
			return fmt.Errorf("%s %w", name, err)
		}
	}
	return nil
}

// CIRunRefsConfig configures recording which pull request commits each
// presubmit and batch run tested. Connection settings and the outcomes table
// belong to CIJobOutcomes.
type CIRunRefsConfig struct {
	Refs      KustoTableConfig `yaml:"refs"`
	Interval  string           `yaml:"interval,omitempty"`
	Workers   *int             `yaml:"workers,omitempty"`
	CacheSize *int             `yaml:"cacheSize,omitempty"`
	CacheTTL  string           `yaml:"cacheTTL,omitempty"`

	intervalDuration time.Duration
	cacheTTLDuration time.Duration
}

func (c *CIRunRefsConfig) GetInterval() time.Duration { return c.intervalDuration }
func (c *CIRunRefsConfig) GetCacheTTL() time.Duration { return c.cacheTTLDuration }

func (c *CIRunRefsConfig) GetWorkers() int {
	if c.Workers == nil {
		return DefaultCIRunRefsWorkers
	}
	return *c.Workers
}

func (c *CIRunRefsConfig) GetCacheSize() int {
	if c.CacheSize == nil {
		return DefaultCIJobOutcomesCacheSize
	}
	return *c.CacheSize
}

func (c *CIRunRefsConfig) validate() error {
	if err := parseDuration(c.Interval, DefaultCIRunRefsInterval, &c.intervalDuration, "ciRunRefs.interval"); err != nil {
		return err
	}
	if err := parseDuration(c.CacheTTL, DefaultCIJobOutcomesCacheTTL, &c.cacheTTLDuration, "ciRunRefs.cacheTTL"); err != nil {
		return err
	}
	if c.GetWorkers() <= 0 {
		return fmt.Errorf("ciRunRefs.workers must be positive, got %d", c.GetWorkers())
	}
	if c.GetCacheSize() <= 0 {
		return fmt.Errorf("ciRunRefs.cacheSize must be positive, got %d", c.GetCacheSize())
	}
	return requireSettings(map[string]string{
		"ciRunRefs.refs.table":            c.Refs.Table,
		"ciRunRefs.refs.ingestionMapping": c.Refs.IngestionMapping,
	})
}

// CIPullRequestsConfig configures recording GitHub pull request snapshots of
// one repository. Pull requests are read by listing the repository, newest
// update first, so the API volume does not grow with the number of pull requests.
type CIPullRequestsConfig struct {
	PullRequests KustoTableConfig     `yaml:"pullRequests"`
	Repository   ProwRepositoryConfig `yaml:"repository"`
	// Requests to the public GitHub API are unauthenticated unless the
	// GITHUB_TOKEN environment variable is set.
	// Interval is how often the most recently updated page is read; SweepInterval
	// is how often every page within Lookback is read.
	Interval      string `yaml:"interval,omitempty"`
	SweepInterval string `yaml:"sweepInterval,omitempty"`
	// Lookback bounds the sweep: paging stops at pull requests last updated before it.
	Lookback  string `yaml:"lookback,omitempty"`
	CacheSize *int   `yaml:"cacheSize,omitempty"`
	CacheTTL  string `yaml:"cacheTTL,omitempty"`

	intervalDuration      time.Duration
	sweepIntervalDuration time.Duration
	lookbackDuration      time.Duration
	cacheTTLDuration      time.Duration
}

func (c *CIPullRequestsConfig) GetInterval() time.Duration      { return c.intervalDuration }
func (c *CIPullRequestsConfig) GetSweepInterval() time.Duration { return c.sweepIntervalDuration }
func (c *CIPullRequestsConfig) GetLookback() time.Duration      { return c.lookbackDuration }
func (c *CIPullRequestsConfig) GetCacheTTL() time.Duration      { return c.cacheTTLDuration }

func (c *CIPullRequestsConfig) GetCacheSize() int {
	if c.CacheSize == nil {
		return DefaultCIJobOutcomesCacheSize
	}
	return *c.CacheSize
}

func (c *CIPullRequestsConfig) validate() error {
	if err := parseDuration(c.Interval, DefaultCIPullRequestsInterval, &c.intervalDuration, "ciPullRequests.interval"); err != nil {
		return err
	}
	if err := parseDuration(c.SweepInterval, DefaultCIPullRequestsSweepInterval, &c.sweepIntervalDuration, "ciPullRequests.sweepInterval"); err != nil {
		return err
	}
	if err := parseDuration(c.Lookback, DefaultCIPullRequestsLookback, &c.lookbackDuration, "ciPullRequests.lookback"); err != nil {
		return err
	}
	if err := parseDuration(c.CacheTTL, DefaultCIJobOutcomesCacheTTL, &c.cacheTTLDuration, "ciPullRequests.cacheTTL"); err != nil {
		return err
	}
	if c.GetCacheSize() <= 0 {
		return fmt.Errorf("ciPullRequests.cacheSize must be positive, got %d", c.GetCacheSize())
	}
	return requireSettings(map[string]string{
		"ciPullRequests.pullRequests.table":            c.PullRequests.Table,
		"ciPullRequests.pullRequests.ingestionMapping": c.PullRequests.IngestionMapping,
		"ciPullRequests.repository.org":                strings.TrimSpace(c.Repository.Org),
		"ciPullRequests.repository.name":               strings.TrimSpace(c.Repository.Name),
	})
}

// GitHubActionsConfig configures polling GitHub Actions workflow runs for
// workflows whose names match WorkflowNamePrefix.
type GitHubActionsConfig struct {
	Enabled                 bool                 `yaml:"enabled"`
	BaseURL                 string               `yaml:"baseURL,omitempty"`
	Interval                string               `yaml:"interval,omitempty"`
	Repository              ProwRepositoryConfig `yaml:"repository"`
	WorkflowNamePrefix      string               `yaml:"workflowNamePrefix,omitempty"`
	ExcludeWorkflows        []string             `yaml:"excludeWorkflows,omitempty"`
	TokenKeyVaultSecretName string               `yaml:"tokenKeyVaultSecretName,omitempty"`

	intervalDuration time.Duration
}

// GetInterval returns the validated GitHub Actions polling interval.
func (c *GitHubActionsConfig) GetInterval() time.Duration {
	return c.intervalDuration
}

// GetBaseURL returns the GitHub API base URL with any trailing slash removed.
func (c *GitHubActionsConfig) GetBaseURL() string {
	return strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
}

// validate normalizes and checks GitHub Actions collector configuration.
func (c *GitHubActionsConfig) validate() error {
	if err := parseDuration(c.Interval, DefaultGitHubActionsInterval, &c.intervalDuration, "githubActions.interval"); err != nil {
		return err
	}
	if c.intervalDuration > MaxGitHubActionsInterval {
		return fmt.Errorf("githubActions.interval must not exceed %s; the GitHub Actions alert rules use a fixed freshness window", MaxGitHubActionsInterval)
	}
	if strings.TrimSpace(c.TokenKeyVaultSecretName) != "" {
		c.TokenKeyVaultSecretName = strings.TrimSpace(c.TokenKeyVaultSecretName)
		if !keyVaultSecretNamePattern.MatchString(c.TokenKeyVaultSecretName) {
			return fmt.Errorf("githubActions.tokenKeyVaultSecretName must be a Key Vault secret name (1-127 letters, digits or hyphens)")
		}
	}
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.BaseURL) == "" {
		c.BaseURL = DefaultGitHubActionsBaseURL
	}
	if err := validateHTTPURL(c.BaseURL); err != nil {
		return fmt.Errorf("githubActions.baseURL %w", err)
	}
	if strings.TrimSpace(c.Repository.Org) == "" {
		return fmt.Errorf("githubActions.repository.org is required")
	}
	if strings.TrimSpace(c.Repository.Name) == "" {
		return fmt.Errorf("githubActions.repository.name is required")
	}
	if strings.TrimSpace(c.WorkflowNamePrefix) == "" {
		return fmt.Errorf("githubActions.workflowNamePrefix is required")
	}
	excluded := sets.New[string]()
	for i, name := range c.ExcludeWorkflows {
		normalized := strings.TrimSpace(name)
		if normalized == "" {
			return fmt.Errorf("githubActions.excludeWorkflows[%d] must not be empty", i)
		}
		excluded.Insert(normalized)
	}
	c.ExcludeWorkflows = sets.List(excluded)
	return nil
}

// requireSettings reports the first setting that is empty.
func requireSettings(settings map[string]string) error {
	for name, value := range settings {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s is required", name)
		}
	}
	return nil
}

func (t TenantConfig) ValidateCredentialReferences() error {
	for field, name := range map[string]string{
		"clientIdKeyVaultSecretName":     t.ClientIDKeyVaultSecretName,
		"clientSecretKeyVaultSecretName": t.ClientSecretKeyVaultSecretName,
	} {
		if name == "" {
			return fmt.Errorf("%s is required", field)
		}
		if !keyVaultSecretNamePattern.MatchString(name) {
			return fmt.Errorf("%s must be a Key Vault secret name (1-127 letters, digits or hyphens)", field)
		}
	}
	if strings.EqualFold(t.ClientIDKeyVaultSecretName, t.ClientSecretKeyVaultSecretName) {
		return fmt.Errorf("client ID and client secret references must differ")
	}
	return nil
}
