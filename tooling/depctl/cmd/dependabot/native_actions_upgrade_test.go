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

package dependabot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeActionsUpgradeValidate(t *testing.T) {
	root := t.TempDir()
	compiler := filepath.Join(root, "compiler")
	if err := os.WriteFile(compiler, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		options rawNativeActionsUpgradeOptions
		want    string
	}{
		{
			name:    "repository is required",
			options: rawNativeActionsUpgradeOptions{},
			want:    "--repository",
		},
		{
			name:    "family must be a repository",
			options: rawNativeActionsUpgradeOptions{repository: "Azure/ARO-HCP", families: []string{"checkout"}},
			want:    "--family",
		},
		{
			name:    "upgrade requires a work directory",
			options: rawNativeActionsUpgradeOptions{repository: "Azure/ARO-HCP", compiler: compiler},
			want:    "--work-dir",
		},
		{
			name:    "upgrade requires a compiler",
			options: rawNativeActionsUpgradeOptions{repository: "Azure/ARO-HCP", workDir: root},
			want:    "--compiler",
		},
		{
			name:    "compiler must be executable",
			options: rawNativeActionsUpgradeOptions{repository: "Azure/ARO-HCP", workDir: root, compiler: filepath.Join(root, "missing")},
			want:    "executable",
		},
		{
			name:    "dry run resolves without consumers",
			options: rawNativeActionsUpgradeOptions{repository: "Azure/ARO-HCP", root: root, dryRun: true},
		},
		{
			name:    "upgrade accepts executable consumers",
			options: rawNativeActionsUpgradeOptions{repository: "Azure/ARO-HCP", root: root, workDir: root, compiler: compiler},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := test.options.Validate()
			switch {
			case test.want == "" && err != nil:
				t.Fatalf("unexpected rejection: %v", err)
			case test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)):
				t.Fatalf("wanted %q, got %v", test.want, err)
			}
		})
	}
}
