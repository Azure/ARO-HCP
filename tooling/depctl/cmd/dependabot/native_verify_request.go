// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/dependabot"
)

type rawNativeVerifyRequestOptions struct{ root, outputFile string }
type validatedNativeVerifyRequestOptions struct{ root, outputFile string }
type nativeVerifyRequestOptions struct {
	root, outputFile string
	output           io.Writer
}

// Builds the command used by the isolated request verifier.
func newNativeVerifyRequestCommand() *cobra.Command {
	var raw rawNativeVerifyRequestOptions
	cmd := &cobra.Command{
		Use:   "verify-request",
		Short: "Verify a native replacement request without write credentials",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			validated, err := raw.Validate()
			if err != nil {
				return cli.Invalid(err)
			}
			options, err := validated.Complete(cmd.OutOrStdout())
			if err != nil {
				return err
			}
			return options.Run(cmd.Context())
		},
	}
	cmd.Flags().StringVar(&raw.root, "repo", ".", "trusted repository containing the requested base")
	cmd.Flags().StringVar(&raw.outputFile, "output-file", "", "agent safe-output JSON beside its agent artifact directory")
	return cmd
}

// Validate requires both paths before the request can run.
func (o rawNativeVerifyRequestOptions) Validate() (validatedNativeVerifyRequestOptions, error) {
	if o.root == "" || o.outputFile == "" {
		return validatedNativeVerifyRequestOptions{}, errors.New("--repo and --output-file are required")
	}
	return validatedNativeVerifyRequestOptions(o), nil
}

// Complete resolves the repository location independently of the replay working directory.
func (o validatedNativeVerifyRequestOptions) Complete(out io.Writer) (nativeVerifyRequestOptions, error) {
	root, err := filepath.Abs(o.root)
	if err != nil {
		return nativeVerifyRequestOptions{}, fmt.Errorf("resolve verification repository: %w", err)
	}
	return nativeVerifyRequestOptions{root: root, outputFile: o.outputFile, output: out}, nil
}

// Run verifies the request and prints its digest for the publication step.
func (o nativeVerifyRequestOptions) Run(ctx context.Context) error {
	digest, err := dependabot.VerifyNativeRequest(ctx, o.root, o.outputFile)
	if err != nil {
		return fmt.Errorf("verify native replacement: %w", err)
	}
	if _, err := fmt.Fprintln(o.output, digest); err != nil {
		return fmt.Errorf("write verification digest: %w", err)
	}
	return nil
}
