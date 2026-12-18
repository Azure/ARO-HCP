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

package main

import (
	"io"
	"testing"

	"github.com/spf13/cobra"
)

// testTree builds a root -> group -> leaf command tree shaped like hcpctl's,
// with a leaf that takes both a flag and a positional argument.
func testTree() (*cobra.Command, *bool) {
	leafRan := false

	root := &cobra.Command{Use: "hcpctl", SilenceUsage: true, SilenceErrors: true, TraverseChildren: true}
	root.PersistentFlags().IntP("verbosity", "v", 0, "")

	group := &cobra.Command{Use: "snapshot"}
	leaf := &cobra.Command{
		Use:  "from-resource",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			leafRan = true
			return nil
		},
	}
	leaf.Flags().String("resource-group", "", "")

	group.AddCommand(leaf)
	root.AddCommand(group)
	rejectUnknownSubcommands(root)

	return root, &leafRan
}

func execute(t *testing.T, args ...string) (error, bool) {
	t.Helper()
	root, leafRan := testTree()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs(args)
	return root.Execute(), *leafRan
}

func TestRejectUnknownSubcommands(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			// The regression: the unknown flag used to mask the unknown command.
			name:    "unknown subcommand followed by a flag",
			args:    []string{"snapshot", "from-cluster", "--cluster-resource-id", "/subscriptions/x"},
			wantErr: `unknown command "from-cluster" for "hcpctl snapshot"`,
		},
		{
			// This used to print the help and exit 0.
			name:    "unknown subcommand on its own",
			args:    []string{"snapshot", "from-cluster"},
			wantErr: `unknown command "from-cluster" for "hcpctl snapshot"`,
		},
		{
			name:    "near miss suggests the real subcommand",
			args:    []string{"snapshot", "from-resourc"},
			wantErr: `unknown command "from-resourc" for "hcpctl snapshot", did you mean "from-resource"?`,
		},
		{
			name:    "unknown subcommand of the root command",
			args:    []string{"snapshto"},
			wantErr: `unknown command "snapshto" for "hcpctl"`,
		},
		{
			// Leaf commands keep cobra's flag error: the flag really is the problem.
			name:    "unknown flag on a leaf command",
			args:    []string{"snapshot", "from-resource", "--bogus"},
			wantErr: "unknown flag: --bogus",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err, leafRan := execute(t, tc.args...)
			if err == nil {
				t.Fatalf("expected an error, got none")
			}
			if err.Error() != tc.wantErr {
				t.Errorf("error = %q, want %q", err, tc.wantErr)
			}
			if leafRan {
				t.Errorf("leaf command ran despite the error")
			}
		})
	}
}

func TestRejectUnknownSubcommandsKeepsValidInvocations(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        []string
		wantLeafRan bool
	}{
		{name: "leaf with a flag", args: []string{"snapshot", "from-resource", "--resource-group", "rg"}, wantLeafRan: true},
		{name: "leaf with a positional argument", args: []string{"snapshot", "from-resource", "data-dir"}, wantLeafRan: true},
		{name: "leaf with an inherited flag", args: []string{"snapshot", "from-resource", "-v", "2"}, wantLeafRan: true},
		// A bare group command still prints its help and succeeds.
		{name: "group command alone", args: []string{"snapshot"}, wantLeafRan: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err, leafRan := execute(t, tc.args...)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if leafRan != tc.wantLeafRan {
				t.Errorf("leaf ran = %v, want %v", leafRan, tc.wantLeafRan)
			}
		})
	}
}
