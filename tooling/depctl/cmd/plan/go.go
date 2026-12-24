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

package plan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/mod/module"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/model"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

type rawGoOptions struct {
	repo, module string
}

type validatedGoOptions struct {
	*rawGoOptions
}

type completedGoOptions struct {
	repo     *repository.Repo
	resolver *discovery.CLiResolver
	module   string
	out      io.Writer
}

// Build the read-only Go planner independently of tool proposal generation.
func newGoCommand() *cobra.Command {
	raw := &rawGoOptions{}
	cmd := &cobra.Command{
		Use:   "go",
		Short: "Find stable Go module updates across committed manifests",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			validated, err := raw.Validate()
			if err != nil {
				return err
			}
			completed, err := validated.Complete(cmd.OutOrStdout())
			if err != nil {
				return err
			}
			defer os.RemoveAll(completed.resolver.Directory)
			return completed.Run(cmd.Context())
		},
	}
	cmd.Flags().StringVar(&raw.repo, "repo", ".", "repository working tree")
	cmd.Flags().StringVar(&raw.module, "module", "", "limit discovery to one module path")
	return cmd
}

// Validate checks user input before opening the repository or looking up versions.
func (o *rawGoOptions) Validate() (*validatedGoOptions, error) {
	if strings.TrimSpace(o.repo) == "" {
		return nil, cli.Invalid(errors.New("--repo must name a working tree"))
	}
	if o.module != "" {
		if err := module.CheckPath(o.module); err != nil {
			return nil, cli.Invalid(fmt.Errorf("invalid --module: %w", err))
		}
	}
	return &validatedGoOptions{o}, nil
}

// Complete isolates upstream lookups from uncommitted changes in the checkout.
func (o *validatedGoOptions) Complete(out io.Writer) (*completedGoOptions, error) {
	repo, err := repository.Open(o.repo)
	if err != nil {
		return nil, cli.Invalid(fmt.Errorf("open repository: %w", err))
	}
	dir, err := os.MkdirTemp("", "depctl-go-plan-*")
	if err != nil {
		return nil, fmt.Errorf("create Go lookup directory: %w", err)
	}
	// Stop Go from finding a parent go.mod even when TMPDIR is inside a module.
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module depctl.local/lookup\n"), 0600); err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("initialize Go lookup module: %w", err)
	}
	return &completedGoOptions{repo: repo, resolver: &discovery.CLiResolver{Directory: dir}, module: o.module, out: out}, nil
}

// Run emits usable targets even when another module lookup failed.
func (o *completedGoOptions) Run(ctx context.Context) error {
	plan, err := discovery.PlanGoUpdates(ctx, o.repo, o.resolver, o.module)
	if err != nil {
		return fmt.Errorf("plan Go updates: %w", err)
	}
	if err := cli.WriteJSON(o.out, plan); err != nil {
		return fmt.Errorf("write Go update plan: %w", err)
	}
	for _, row := range plan.Modules {
		if row.Status == model.VersionError {
			return cli.Incomplete("Go module lookup failed for %s: %s", row.Module, row.Reason)
		}
	}
	return nil
}
