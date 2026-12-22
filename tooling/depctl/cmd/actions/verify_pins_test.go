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

package actions

import (
	"strings"
	"testing"
)

// TestVerifyPinsValidatesBaseBeforeGit checks that bad bases are rejected even with no Git on PATH.
func TestVerifyPinsValidatesBaseBeforeGit(t *testing.T) {
	tests := []struct {
		name, prowBase, want string
		args                 []string
	}{
		{name: "bad Prow SHA", prowBase: "main", want: "PULL_BASE_SHA must be a full commit SHA"},
		{name: "explicit range", args: []string{"--base=HEAD~2..HEAD"}, want: "--base must be a single Git revision"},
		{name: "explicit option", args: []string{"--base=--help"}, want: "--base must be a single Git revision"},
		{name: "explicit empty", args: []string{"--base="}, want: "--base must be a single Git revision"},
		{name: "explicit over Prow", args: []string{"--base=HEAD~1"}, prowBase: "main", want: "resolve committed HEAD"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			t.Setenv("PULL_BASE_SHA", tc.prowBase)
			command := newVerifyPinsCommand()
			command.SilenceErrors = true
			command.SilenceUsage = true
			command.SetArgs(append([]string{}, tc.args...))
			if err := command.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}
