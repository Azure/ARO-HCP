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

package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/component-updater/cmd"
	releasecmd "github.com/Azure/ARO-HCP/tooling/component-updater/cmd/release"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	rootCmd := &cobra.Command{
		Use:   "component-updater",
		Short: "Discovers compatible component versions and updates local ARO-HCP configuration",
		Long: `component-updater is a shared tool for configured ARO-HCP component version
bumps (providers registered per component; Istio mesh revision is wired today).
It proposes at most one safe increment per selected component. Check is
read-only. Update edits local configuration and always runs make
materialize to regenerate rendered configs and Helm fixtures; a failure
exits nonzero so automation never picks up a half-rendered change. Release
additionally publishes one component's bump as its own pull request through
the shared tooling/github publication library; a dry run stops after the
local commit. None of the commands deploy resources.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		CompletionOptions: cobra.CompletionOptions{
			HiddenDefaultCmd: true,
		},
	}

	releaseCommand, err := releasecmd.NewCommand()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	rootCmd.AddCommand(cmd.NewCheckCommand())
	rootCmd.AddCommand(releaseCommand)
	rootCmd.AddCommand(cmd.NewUpdateCommand())

	rootCmd.SetContext(ctx)
	if err := rootCmd.ExecuteContext(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
