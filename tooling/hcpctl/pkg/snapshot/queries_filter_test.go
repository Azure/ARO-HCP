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
	"io/fs"
	"strings"
	"testing"
)

// Azure reports subscription IDs in mixed case, and the ids this tool is given
// are lower-cased before they reach a template. A case-sensitive comparison
// against a column holding an upper-case GUID therefore matches nothing and
// yields a silently empty snapshot rather than an error. The neighbouring
// resourceGroup and resourceID filters are already case-insensitive.
func TestSubscriptionFiltersAreCaseInsensitive(t *testing.T) {
	err := fs.WalkDir(queriesFS, "queries", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".kql") {
			return err
		}
		body, err := queriesFS.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(body), "subscriptionID ==") {
			t.Errorf("%s: filter subscription IDs with =~, not ==", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir() error = %v", err)
	}
}
