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

package dashboards

import (
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/adxdashboard"
)

func loadCIHealth(t *testing.T) *adxdashboard.Spec {
	t.Helper()
	spec, err := adxdashboard.Load(CIHealth())
	require.NoError(t, err)
	return spec
}

func TestCIHealthRendersValidDocument(t *testing.T) {
	doc, err := loadCIHealth(t).Document()
	require.NoError(t, err)
	// The dashboard was ported with these sizes; a change here is deliberate or a lost tile.
	for key, want := range map[string]int{"pages": 6, "tiles": 48, "queries": 62, "parameters": 22, "baseQueries": 16} {
		require.Len(t, doc[key], want, key)
	}
}

// out/dashboard.json is what a human imports; it must be what the generator produces now.
func TestCommittedDashboardIsCurrent(t *testing.T) {
	doc, err := loadCIHealth(t).Document()
	require.NoError(t, err)
	want, err := adxdashboard.Marshal(doc)
	require.NoError(t, err)
	got, err := os.ReadFile("ci-health/out/dashboard.json")
	require.NoError(t, err)
	require.Equal(t, string(want), string(got), "regenerate with: tenant-quota-collector dashboards render --out dashboards/ci-health/out/dashboard.json")
}

// A .kql or .md file nothing reads is a tile or query that silently stopped shipping.
func TestNoOrphanAssets(t *testing.T) {
	read := loadCIHealth(t).Files
	require.NoError(t, fs.WalkDir(CIHealth(), ".", func(name string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			require.True(t, slices.Contains(read, name), "%s is not referenced by the dashboard definition", name)
		}
		return err
	}))
	// checks/ is not embedded: it holds the DEV-only queries run by TestDevTiles.
	entries, err := os.ReadDir("ci-health/checks")
	require.NoError(t, err)
	for _, e := range entries {
		require.True(t, strings.HasSuffix(e.Name(), ".kql"), e.Name())
	}
}
