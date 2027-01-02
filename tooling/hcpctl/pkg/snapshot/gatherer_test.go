// Copyright 2027 Microsoft Corporation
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
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
)

const snapshotClusterID = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/ClusterA"

func gatherWithRows(t *testing.T, dir, method, requestID, resourceID string, cosmosRows []resultRow) (*Manifest, error) {
	t.Helper()
	g := &Gatherer{executeKQLOnce: func(_ context.Context, query, _ string, _ time.Duration) ([]resultRow, error) {
		switch {
		case strings.Contains(query, "client_request_id = tostring(log.client_request_id),"):
			return []resultRow{{
				columns: []string{"method", "client_request_id", "path", "cluster_resource_id"},
				values:  []string{method, requestID, resourceID, snapshotClusterID},
			}}, nil
		case strings.Contains(query, "distinct resourceID=tolower(resourceID)"):
			return cosmosRows, nil
		default:
			return nil, nil
		}
	}}
	ctx := logr.NewContext(t.Context(), logr.Discard())
	manifest, _, err := g.Gather(ctx, GatherInput{
		ClusterURI:               "https://example.invalid",
		ServiceDatabase:          "service",
		HCPDatabase:              "hcp",
		MonitoringEventsDatabase: "monitoring",
		ResourceGroup:            "rg",
		TimeWindow:               TimeWindow{Start: time.Unix(1, 0), End: time.Unix(2, 0)},
		Concurrency:              2,
	}, dir)
	return manifest, err
}

func TestGatherRejectsInvalidPathComponents(t *testing.T) {
	for _, tc := range []struct {
		name, method, requestID, resourceID, field string
		cosmosRows                                 []resultRow
	}{
		{"request separator", "PUT", "one/two", snapshotClusterID, "client_request_id", nil},
		{"unknown resource", "PUT", `one\two`, "", "client_request_id", nil},
		{"dot request ID", "PUT", "..", snapshotClusterID, "client_request_id", nil},
		{"missing request ID", "PUT", "", snapshotClusterID, "client_request_id", nil},
		{"drive prefix", "PUT", "C:request", snapshotClusterID, "client_request_id", nil},
		{"control character", "PUT", "req\nID", snapshotClusterID, "client_request_id", nil},
		{"method", "PUT/.", "id", snapshotClusterID, "method", nil},
		{"resource name", "PATCH", "id", snapshotClusterID + "/nodePools/..", "resource_name", nil},
		{"resource type", "DELETE", "id", snapshotClusterID + "/./child", "resource_type", nil},
		{"Cosmos type", "PUT", "id", snapshotClusterID, "resource_type", []resultRow{{values: []string{snapshotClusterID, "provider/../type"}}}},
		{"Cosmos name", "PUT", "id", snapshotClusterID, "resource_name", []resultRow{{values: []string{snapshotClusterID + "/nodePools/.", "provider/type"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			manifest, err := gatherWithRows(t, dir, tc.method, tc.requestID, tc.resourceID, tc.cosmosRows)
			if err == nil || !strings.Contains(err.Error(), tc.field) || manifest != nil {
				t.Fatalf("expected %s rejection without a manifest, got manifest=%v, err=%v", tc.field, manifest, err)
			}
			for _, path := range []string{"discovery/resources", "test_phase", "manifest.json"} {
				if _, err := os.Stat(filepath.Join(dir, path)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected no %s after rejected input, got %v", path, err)
				}
			}
		})
	}
}

func TestGatherUsesValidatedPathsForOutputAndManifest(t *testing.T) {
	dir := t.TempDir()
	manifest, err := gatherWithRows(t, dir, "PUT", "Req-123", snapshotClusterID+"/nodePools/PoolA", nil)
	if err != nil {
		t.Fatal(err)
	}
	resource := manifest.Phases[0].Resources[0]
	wantResource := filepath.Join("resources", "microsoft.redhatopenshift_hcpopenshiftclusters_nodepools", "poola")
	wantRequest := filepath.Join(wantResource, "requests", "PUT-Req-123")
	if resource.Dir != wantResource || resource.Requests[0].Dir != wantRequest {
		t.Fatalf("unexpected resource or request directory: %+v", resource)
	}
	for _, path := range []string{
		filepath.Join("discovery", wantRequest, "frontend", "asyncOperationId.md"),
		filepath.Join("test_phase", wantRequest, "logs", "frontend", "requestLogs.md"),
		filepath.Join("test_phase", "manifest.json"),
		"manifest.json",
	} {
		if _, err := os.Stat(filepath.Join(dir, path)); err != nil {
			t.Error(err)
		}
	}
}

func TestGatherRejectsOutputSymlink(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "test_phase")); err != nil {
		t.Skipf("cannot create directory symlink: %v", err)
	}
	if _, err := gatherWithRows(t, dir, "PUT", "Req-123", snapshotClusterID, nil); !errors.Is(err, errQueryOutput) {
		t.Fatalf("expected a query output error from the worker pool, got %v", err)
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected untouched directory outside the snapshot, got entries=%v, err=%v", entries, err)
	}
}
