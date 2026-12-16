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
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/dusted-go/logging/prettylog"
	"github.com/go-logr/logr"
	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/hcpctl/cmd/ci"
	datadumptogit "github.com/Azure/ARO-HCP/tooling/hcpctl/cmd/datadump-to-git"
	"github.com/Azure/ARO-HCP/tooling/hcpctl/cmd/hcp"
	"github.com/Azure/ARO-HCP/tooling/hcpctl/cmd/kubelogin"
	"github.com/Azure/ARO-HCP/tooling/hcpctl/cmd/mc"
	mustgather "github.com/Azure/ARO-HCP/tooling/hcpctl/cmd/must-gather"
	ocadminspectcmd "github.com/Azure/ARO-HCP/tooling/hcpctl/cmd/oc-adm-inspect"
	"github.com/Azure/ARO-HCP/tooling/hcpctl/cmd/sc"
	"github.com/Azure/ARO-HCP/tooling/hcpctl/cmd/snapshot"
	"github.com/Azure/ARO-HCP/tooling/hcpctl/cmd/version"
)

// Command group IDs
const (
	mainGroupID   = "main"
	helperGroupID = "helper"
)

func main() {
	logger := createLogger(0)

	if os.Getenv("AZURE_TOKEN_CREDENTIALS") == "" {
		if err := os.Setenv("AZURE_TOKEN_CREDENTIALS", "dev"); err != nil {
			logger.Error(err, "failed to set default AZURE_TOKEN_CREDENTIALS")
			os.Exit(1)
		}
	}

	// Create a root context with the logger and signal handling
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var logVerbosity int

	cmd := &cobra.Command{
		Use:   "hcpctl",
		Short: "ARO-HCP operations CLI",
		Long: `hcpctl provides operational tools for ARO-HCP management.

This tool includes commands for accessing ARO-HCP infrastructure components
and hosted control plane services for operational and emergency scenarios.`,
		SilenceUsage:     true,
		SilenceErrors:    true,
		TraverseChildren: true,
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			ctx = logr.NewContext(ctx, createLogger(logVerbosity))
			cmd.SetContext(ctx)
		},
		CompletionOptions: cobra.CompletionOptions{
			HiddenDefaultCmd: true,
		},
	}

	cmd.PersistentFlags().IntVarP(&logVerbosity, "verbosity", "v", 0, "set the verbosity level")

	// Define command groups
	cmd.AddGroup(&cobra.Group{
		ID:    mainGroupID,
		Title: "Main Commands:",
	})
	cmd.AddGroup(&cobra.Group{
		ID:    helperGroupID,
		Title: "Helper Commands:",
	})

	// Add main subcommands
	mainCommands := []func(string) (*cobra.Command, error){
		mc.NewCommand,
		sc.NewCommand,
		hcp.NewCommand,
		mustgather.NewCommand,
		ocadminspectcmd.NewCommand,
		datadumptogit.NewCommand,
		snapshot.NewCommand,
	}
	for _, newCmd := range mainCommands {
		c, err := newCmd(mainGroupID)
		if err != nil {
			logger.Error(err, "failed to create command")
			os.Exit(1)
		}
		cmd.AddCommand(c)
	}

	// Add helper subcommands
	helperCommands := []func(string) (*cobra.Command, error){
		ci.NewCommand,
		kubelogin.NewCommand,
		version.NewCommand,
	}
	for _, newCmd := range helperCommands {
		c, err := newCmd(helperGroupID)
		if err != nil {
			logger.Error(err, "failed to create command")
			os.Exit(1)
		}
		cmd.AddCommand(c)
	}

	cmd.SetHelpCommand(&cobra.Command{Hidden: true})

	rejectUnknownSubcommands(cmd)

	if err := cmd.ExecuteContext(ctx); err != nil {
		logger.Error(err, "command failed")
		os.Exit(1)
	}
}

// rejectUnknownSubcommands makes a mistyped subcommand report itself as one,
// for every command in the tree that groups other commands.
//
// Cobra's default behaviour on a command with children is unhelpful in two
// ways. It accepts arbitrary positional arguments, so a command with no Run
// prints its help and exits 0 — silently swallowing `hcpctl snapshot
// from-cluster`. And it parses flags before validating those arguments, so
// `hcpctl snapshot from-cluster --cluster-resource-id ...` fails with
// `unknown flag: --cluster-resource-id`, naming the flag rather than the
// mistyped command. Cobra's built-in "unknown command" handling only covers
// the root command.
//
// Group commands therefore get an Args check and a RunE — the latter is needed
// because cobra skips argument validation entirely on a command that is not
// runnable — and the root gets a flag error handler that reports a stray
// positional argument in preference to the flag that failed to parse.
func rejectUnknownSubcommands(root *cobra.Command) {
	root.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		// pflag keeps the positional arguments it collected before the
		// failure, so the mistyped subcommand is available here.
		if args := c.Flags().Args(); c.HasSubCommands() && len(args) > 0 {
			return unknownSubcommandError(c, args[0])
		}
		return err
	})

	var visit func(*cobra.Command)
	visit = func(c *cobra.Command) {
		for _, child := range c.Commands() {
			visit(child)
		}
		// Leave leaf commands, and any command with its own argument handling
		// or behaviour, exactly as they are.
		if !c.HasSubCommands() || c.Args != nil || c.Runnable() {
			return
		}
		c.Args = func(c *cobra.Command, args []string) error {
			if len(args) > 0 {
				return unknownSubcommandError(c, args[0])
			}
			return nil
		}
		c.RunE = func(c *cobra.Command, args []string) error {
			return c.Help()
		}
	}
	visit(root)
}

// unknownSubcommandError names the mistyped subcommand and, where cobra can
// find close matches, suggests the commands that were probably meant.
func unknownSubcommandError(cmd *cobra.Command, arg string) error {
	err := fmt.Errorf("unknown command %q for %q", arg, cmd.CommandPath())
	if suggestions := cmd.SuggestionsFor(arg); len(suggestions) > 0 {
		return fmt.Errorf("%w, did you mean %q?", err, strings.Join(suggestions, "\" or \""))
	}
	return err
}

func createLogger(verbosity int) logr.Logger {
	prettyHandler := prettylog.New(&slog.HandlerOptions{
		Level:       slog.Level(verbosity * -1),
		AddSource:   false,
		ReplaceAttr: nil,
	}, prettylog.WithDestinationWriter(os.Stderr), prettylog.WithColor(), prettylog.WithOutputEmptyAttrs())
	return logr.FromSlogHandler(prettyHandler)
}
