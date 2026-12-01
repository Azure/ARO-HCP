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

package cleanupcoverage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Azure/ARO-HCP/test/cmd/aro-hcp-tests/slot-manager/catalog"
)

func TestCheck(t *testing.T) {
	tests := []struct {
		name             string
		catalog          *catalog.Catalog
		jobs             map[string][]cleanupJob
		wantManaged      int
		wantSkipped      []string
		wantProblemParts [][]string
	}{
		{
			name:    "covered subscription passes",
			catalog: testCatalog("stg", testPool("sub-a", "")),
			jobs: map[string][]cleanupJob{
				"sub-a": {{name: "delete-expired-stage-01-resource-groups", secretProfile: "stg-rh"}},
			},
			wantManaged: 1,
		},
		{
			name:        "missing job fails",
			catalog:     testCatalog("stg", testPool("sub-a", "")),
			jobs:        map[string][]cleanupJob{},
			wantManaged: 1,
			wantProblemParts: [][]string{
				{`environment "stg"`, `subscription "sub-a"`, "has no delete-expired resource-groups job"},
			},
		},
		{
			name:    "wrong profile fails",
			catalog: testCatalog("stg", testPool("sub-a", "")),
			jobs: map[string][]cleanupJob{
				"sub-a": {{name: "delete-expired-stage-01-resource-groups", secretProfile: "prod-rh"}},
			},
			wantManaged: 1,
			wantProblemParts: [][]string{
				{`subscription "sub-a"`, `uses VAULT_SECRET_PROFILE "prod-rh"`, `expected "stg-rh"`},
			},
		},
		{
			name:        "unmanaged subscription is skipped",
			catalog:     testCatalog("dev", testPool("external-sub", catalog.IdentityProvisioningUnmanaged)),
			jobs:        map[string][]cleanupJob{},
			wantSkipped: []string{"dev/external-sub"},
		},
		{
			name: "unknown environment fails",
			catalog: &catalog.Catalog{Environments: map[string]catalog.Environment{
				"qa": {Pools: []catalog.Pool{testPool("sub-a", "")}},
			}},
			jobs: map[string][]cleanupJob{},
			wantProblemParts: [][]string{
				{`environment "qa" has no cleanup profile mapping`},
			},
		},
		{
			name: "subscription reached through two pools counts once",
			catalog: testCatalog("dev",
				testPool("sub-a", ""),
				testPool("sub-a", ""),
			),
			jobs: map[string][]cleanupJob{
				"sub-a": {{name: "delete-expired-dev-ci-shard4-resource-groups", secretProfile: "dev"}},
			},
			wantManaged: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := check(tc.catalog, tc.jobs)

			if result.Managed != tc.wantManaged {
				t.Errorf("managed subscriptions = %d, want %d", result.Managed, tc.wantManaged)
			}
			if !slices.Equal(result.Skipped, tc.wantSkipped) {
				t.Errorf("skipped = %v, want %v", result.Skipped, tc.wantSkipped)
			}
			if len(result.Problems) != len(tc.wantProblemParts) {
				t.Fatalf("problems = %q, want %d problem(s)", result.Problems, len(tc.wantProblemParts))
			}
			for i, parts := range tc.wantProblemParts {
				for _, part := range parts {
					if !strings.Contains(result.Problems[i], part) {
						t.Errorf("problem %d = %q, want it to contain %q", i, result.Problems[i], part)
					}
				}
			}
		})
	}
}

func TestParseCleanupJobs(t *testing.T) {
	raw := []byte(`
tests:
- as: delete-expired-stage-01-resource-groups
  steps:
    env:
      CUSTOMER_SUBSCRIPTION: ARO HCP E2E Hosted Clusters - Stage - 01 (MCA Sponsorship)
      VAULT_SECRET_PROFILE: stg-rh
- as: delete-expired-dev-ci-shard5-resource-groups
  steps:
    env:
      CUSTOMER_SUBSCRIPTION: ARO HCP E2E Hosted Clusters - Dev - 05 (MCA Sponsorship)
- as: delete-expired-prod-resource-groups
  steps:
    env:
      VAULT_SECRET_PROFILE: prod
- as: delete-expired-dev-ci-certificates
  steps:
    env:
      VAULT_SECRET_PROFILE: dev
`)

	jobs, err := parseCleanupJobs(raw)
	if err != nil {
		t.Fatalf("parseCleanupJobs returned error: %v", err)
	}

	if len(jobs) != 2 {
		t.Fatalf("indexed subscriptions = %d, want 2: %v", len(jobs), jobs)
	}
	if got := jobs["ARO HCP E2E Hosted Clusters - Stage - 01 (MCA Sponsorship)"][0].secretProfile; got != "stg-rh" {
		t.Errorf("stage profile = %q, want %q", got, "stg-rh")
	}
	if got := jobs["ARO HCP E2E Hosted Clusters - Dev - 05 (MCA Sponsorship)"][0].secretProfile; got != "dev" {
		t.Errorf("dev profile default = %q, want %q", got, "dev")
	}
}

func TestLoadReleaseConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "periodic-cleanup.yaml")
	if err := os.WriteFile(path, []byte("tests: []\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	fromFile, err := loadReleaseConfig(context.Background(), path, time.Second)
	if err != nil {
		t.Fatalf("loadReleaseConfig(file) returned error: %v", err)
	}
	if string(fromFile) != "tests: []\n" {
		t.Errorf("file contents = %q", fromFile)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("tests: []\n"))
	}))
	defer server.Close()

	fromURL, err := loadReleaseConfig(context.Background(), server.URL+"/config.yaml", time.Second)
	if err != nil {
		t.Fatalf("loadReleaseConfig(url) returned error: %v", err)
	}
	if string(fromURL) != "tests: []\n" {
		t.Errorf("url contents = %q", fromURL)
	}

	if _, err := loadReleaseConfig(context.Background(), server.URL+"/missing", time.Second); err == nil {
		t.Fatal("loadReleaseConfig(404) returned nil error")
	}
}

func testCatalog(environment string, pools ...catalog.Pool) *catalog.Catalog {
	return &catalog.Catalog{Environments: map[string]catalog.Environment{
		environment: {Pools: pools},
	}}
}

func testPool(subscription, provisioning string) catalog.Pool {
	pool := catalog.Pool{Subscriptions: catalog.PoolSubscriptions{E2E: subscription}}
	if provisioning != "" {
		pool.SlotAssets = catalog.SlotAssets{
			E2EIdentities: &catalog.E2EIdentitiesAsset{Provisioning: provisioning},
		}
	}
	return pool
}
