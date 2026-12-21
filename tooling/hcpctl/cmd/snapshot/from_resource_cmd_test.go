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

package snapshot

import (
	"strings"
	"testing"

	snapshotpkg "github.com/Azure/ARO-HCP/tooling/hcpctl/pkg/snapshot"
)

const testClusterResourceID = "/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/resourceGroups/my-rg/providers/Microsoft.RedHatOpenshift/hcpOpenShiftClusters/my-cluster"

func testFromResourceOptions() *RawFromResourceOptions {
	opts := defaultFromResourceOptions()
	opts.Kusto = "hcp-dev-us-2"
	opts.Region = "eastus2"
	opts.ResourceGroup = "my-rg"
	opts.StartTime = "2026-09-24T11:00:00Z"
	opts.EndTime = "2026-09-24T14:30:00Z"
	return opts
}

func TestFromResourceDefaultsToIdentitySeed(t *testing.T) {
	validated, err := testFromResourceOptions().validate()
	if err != nil {
		t.Fatalf("validate() error = %v", err)
	}
	if validated.seedMode != snapshotpkg.SeedModeIdentity {
		t.Errorf("seedMode = %q, want %q", validated.seedMode, snapshotpkg.SeedModeIdentity)
	}
	if validated.clusterResourceID != "" || validated.subscription != "" {
		t.Errorf("a resource-group-only run must not pin a cluster or subscription, got %q / %q", validated.clusterResourceID, validated.subscription)
	}
}

func TestFromResourceClusterResourceIDSuppliesScope(t *testing.T) {
	opts := testFromResourceOptions()
	opts.ResourceGroup = ""
	opts.ClusterResourceID = strings.Replace(testClusterResourceID, "/providers/", "//providers/", 1) + "/"

	validated, err := opts.validate()
	if err != nil {
		t.Fatalf("validate() error = %v", err)
	}
	if validated.resourceGroup != "my-rg" {
		t.Errorf("resourceGroup = %q, want the group parsed from the cluster id", validated.resourceGroup)
	}
	if validated.subscription != "1d3378d3-5a3f-4712-85a1-2485495dfc4b" {
		t.Errorf("subscription = %q, want the subscription parsed from the cluster id", validated.subscription)
	}
	// Cosmos filters on these values are case-sensitive, so the seed is lowercased.
	if validated.clusterResourceID != strings.ToLower(testClusterResourceID) {
		t.Errorf("clusterResourceID = %q, want a canonical lowercase ID", validated.clusterResourceID)
	}
}

func TestFromResourceValidateErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate  func(*RawFromResourceOptions)
		wantErr string
	}{
		"no scope": {
			mutate:  func(o *RawFromResourceOptions) { o.ResourceGroup = "" },
			wantErr: "one of --resource-group or --cluster-resource-id is required",
		},
		"unknown seed mode": {
			mutate:  func(o *RawFromResourceOptions) { o.Seed = "cluster" },
			wantErr: `invalid --seed "cluster"`,
		},
		"non-GUID subscription": {
			mutate:  func(o *RawFromResourceOptions) { o.Subscription = "not-a-guid" },
			wantErr: "must be a GUID",
		},
		"resource group with a trailing period": {
			mutate:  func(o *RawFromResourceOptions) { o.ResourceGroup = "my-rg." },
			wantErr: "must not end with a period",
		},
		"resource group with a quote": {
			mutate:  func(o *RawFromResourceOptions) { o.ResourceGroup = "my-rg' | take 1 //" },
			wantErr: "invalid resource group",
		},
		"cluster id with a quote": {
			mutate: func(o *RawFromResourceOptions) {
				o.ResourceGroup = ""
				o.ClusterResourceID = testClusterResourceID + "' | take 1 //"
			},
			wantErr: "not valid in an ARM resource ID",
		},
		"cluster id that is not a resource": {
			mutate: func(o *RawFromResourceOptions) {
				o.ResourceGroup = ""
				o.ClusterResourceID = "my-cluster"
			},
			wantErr: "invalid --cluster-resource-id",
		},
		"cluster id of the wrong resource type": {
			mutate: func(o *RawFromResourceOptions) {
				o.ResourceGroup = ""
				o.ClusterResourceID = testClusterResourceID + "/nodePools/np1"
			},
			wantErr: "expected 'Microsoft.RedHatOpenShift/hcpOpenShiftClusters'",
		},
		"resource group scoped id": {
			mutate: func(o *RawFromResourceOptions) {
				o.ResourceGroup = ""
				o.ClusterResourceID = "/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/resourceGroups/my-rg"
			},
			wantErr: "invalid --cluster-resource-id",
		},
		"database name with a quote": {
			mutate:  func(o *RawFromResourceOptions) { o.ServiceDatabase = "ServiceLogs') | take 1 //" },
			wantErr: "invalid --service-database",
		},
		"negative concurrency": {
			mutate:  func(o *RawFromResourceOptions) { o.Concurrency = -1 },
			wantErr: "must not be negative",
		},
		"end before start": {
			mutate:  func(o *RawFromResourceOptions) { o.EndTime = "2026-09-24T10:00:00Z" },
			wantErr: "--start-time must be before --end-time",
		},
	} {
		t.Run(name, func(t *testing.T) {
			opts := testFromResourceOptions()
			tc.mutate(opts)
			_, err := opts.validate()
			if err == nil {
				t.Fatalf("validate() error = nil, want %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("validate() error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestFromResourceRequestSeedIsSelectable(t *testing.T) {
	opts := testFromResourceOptions()
	opts.Seed = string(snapshotpkg.SeedModeRequest)

	validated, err := opts.validate()
	if err != nil {
		t.Fatalf("validate() error = %v", err)
	}
	if validated.seedMode != snapshotpkg.SeedModeRequest {
		t.Errorf("seedMode = %q, want %q", validated.seedMode, snapshotpkg.SeedModeRequest)
	}
}

func TestFromResourceScopeFlagsAreMutuallyExclusive(t *testing.T) {
	cmd, err := newFromResourceCommand()
	if err != nil {
		t.Fatalf("newFromResourceCommand() error = %v", err)
	}
	cmd.SetArgs([]string{
		"--kusto", "hcp-dev-us-2", "--region", "eastus2",
		"--start-time", "2026-09-24T11:00:00Z", "--end-time", "2026-09-24T14:30:00Z",
		"--cluster-resource-id", testClusterResourceID,
		"--resource-group", "my-rg",
	})
	cmd.SetOut(nil)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "none of the others can be") {
		t.Errorf("Execute() error = %v, want a mutual-exclusion error", err)
	}
}
