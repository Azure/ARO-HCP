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

package cmd

import (
	"context"
	"log/slog"
	"os"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"

	"k8s.io/klog/v2"
)

func NewRootCmd() (*cobra.Command, error) {
	cmd := &cobra.Command{
		Use:   "hcp-recovery",
		Short: "",
		Long:  ``,
		// Every process this binary starts logs JSON, and a failure to parse flags is as
		// much a post-mortem as a failure to reach etcd. Cobra would print that one as
		// plain text, twice, and follow it with usage; main.go logs the returned error
		// through the same handler as everything else instead. `--help` is unaffected.
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	subcommands := []func() (*cobra.Command, error){
		NewControllerCommand,
		NewDistributeSnapshotCommand,
		NewCheckEtcdHealthCommand,
	}

	for _, newCmd := range subcommands {
		subCmd, err := newCmd()
		if err != nil {
			return nil, err
		}
		cmd.AddCommand(subCmd)
	}
	return cmd, nil
}

func NewControllerCommand() (*cobra.Command, error) {
	opts := DefaultControllerOptions()
	cmd := &cobra.Command{
		Use:   "controller",
		Short: "Start the hcp-recovery controller",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runController(cmd.Context(), opts)
		},
	}
	opts.BindFlags(cmd)
	return cmd, nil
}

// SetupLogging installs a logr.Logger backed by slog's JSON handler, both on the context
// and as klog's logger so k8s client-go output goes through the same handler. Every
// hcp-recovery process uses it, including the one-shot worker pods: their logs are the
// fallback termination message and the only post-mortem evidence for a failed recovery,
// so they have to be parseable by the same pipeline as the controller's.
//
// main calls it before cobra runs, so that even a flag-parsing error is JSON; each
// subcommand then calls it again with the verbosity its flags asked for, before it does
// anything that can log or fail.
//
// slog.Level(verbosity * -1) converts the verbosity to an slog.Level: 0 = INFO, higher
// values = more verbose.
func SetupLogging(ctx context.Context, verbosity int) context.Context {
	handlerOptions := &slog.HandlerOptions{Level: slog.Level(verbosity * -1), AddSource: true}
	logger := logr.FromSlogHandler(slog.NewJSONHandler(os.Stdout, handlerOptions))
	klog.SetLogger(logger)
	return logr.NewContext(ctx, logger)
}

func runController(ctx context.Context, opts *RawControllerOptions) error {
	ctx = SetupLogging(ctx, opts.LogVerbosity)

	validated, err := opts.Validate()
	if err != nil {
		return err
	}
	completed, err := validated.Complete()
	if err != nil {
		return err
	}
	return completed.Run(ctx)
}
