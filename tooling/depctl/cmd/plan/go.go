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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/mod/module"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/dependabot"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/model"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/schema"
)

type rawDiscoveryOptions struct {
	repo, ecosystem, module, alerts string
}

type validatedDiscoveryOptions struct {
	*rawDiscoveryOptions
	fixes map[string][]discovery.Fix
}

type completedDiscoveryOptions struct {
	fixes             map[string][]discovery.Fix
	repo              *repository.Repo
	ecosystem, module string
	out               io.Writer
}

// Build a read-only planner for one ecosystem.
func newDiscoveryCommand(ecosystem string) *cobra.Command {
	raw := &rawDiscoveryOptions{ecosystem: ecosystem}
	cmd := &cobra.Command{
		Use:   ecosystem,
		Short: "Find eligible " + ecosystem + " updates from committed pins",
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
			return completed.Run(cmd.Context())
		},
	}
	cmd.Flags().StringVar(&raw.repo, "repo", ".", "repository working tree")
	if ecosystem != "docker" {
		cmd.Flags().StringVar(&raw.alerts, "alerts", "", "open Dependabot alerts in remediation inventory format")
	}
	if ecosystem == "go" {
		cmd.Flags().StringVar(&raw.module, "module", "", "limit discovery to one module path")
	}
	return cmd
}

// Validate checks user input before opening the repository or looking up versions.
func (o *rawDiscoveryOptions) Validate() (*validatedDiscoveryOptions, error) {
	if strings.TrimSpace(o.repo) == "" {
		return nil, cli.Invalid(errors.New("--repo must name a working tree"))
	}
	if o.module != "" {
		if err := module.CheckPath(o.module); err != nil {
			return nil, cli.Invalid(fmt.Errorf("invalid --module: %w", err))
		}
	}
	v := &validatedDiscoveryOptions{rawDiscoveryOptions: o}
	if o.alerts == "" {
		return v, nil
	}
	data, err := os.ReadFile(o.alerts)
	if err != nil {
		return nil, cli.Invalid(fmt.Errorf("read alerts: %w", err))
	}
	var alerts []struct {
		dependabot.SecurityAlert
		Patched string `json:"first_patched"`
		Range   string `json:"vulnerable_range"`
	}
	if err := json.Unmarshal(data, &alerts); err != nil {
		return nil, cli.Invalid(fmt.Errorf("decode alerts: %w", err))
	}
	if alerts == nil {
		return nil, cli.Invalid(errors.New("expected an array of open alerts"))
	}
	v.fixes = make(map[string][]discovery.Fix)
	for _, a := range alerts {
		if a.Number <= 0 || a.Package == "" || a.Ecosystem == "" || !filepath.IsLocal(a.Manifest) {
			return nil, cli.Invalid(fmt.Errorf("incomplete alert #%d", a.Number))
		}
		if a.Ecosystem != o.ecosystem {
			continue
		}
		if a.Ecosystem == "npm" && a.Manifest == "api/package.json" {
			a.Manifest = "api/package-lock.json"
		}
		v.fixes[a.Package] = append(v.fixes[a.Package], discovery.Fix{Number: a.Number, Manifest: a.Manifest, Version: a.Patched, Range: a.Range})
	}
	return v, nil
}

// Complete opens the validated checkout and binds the output stream.
func (o *validatedDiscoveryOptions) Complete(out io.Writer) (*completedDiscoveryOptions, error) {
	repo, err := repository.Open(o.repo)
	if err != nil {
		return nil, cli.Invalid(fmt.Errorf("open repository: %w", err))
	}
	return &completedDiscoveryOptions{repo: repo, ecosystem: o.ecosystem, module: o.module, out: out, fixes: o.fixes}, nil
}

// Run emits usable targets before reporting any partial lookup failure.
func (o *completedDiscoveryOptions) Run(ctx context.Context) error {
	resolve := o.planRegistry
	if o.ecosystem == "go" {
		resolve = o.planGo
	}
	plan, err := resolve(ctx)
	if err != nil {
		return fmt.Errorf("plan %s updates: %w", o.ecosystem, err)
	}
	if err := cli.WriteJSON(o.out, plan); err != nil {
		return fmt.Errorf("write update plan: %w", err)
	}
	for _, row := range plan.Updates {
		if row.Status == model.VersionError {
			return cli.Incomplete("%s lookup failed for %s: %s", o.ecosystem, row.Package, row.Reason)
		}
	}
	return nil
}

// Isolate Go lookups from uncommitted changes.
func (o *completedDiscoveryOptions) planGo(ctx context.Context) (discovery.UpdatePlan, error) {
	dir, err := os.MkdirTemp("", "depctl-go-plan-*")
	if err != nil {
		return discovery.UpdatePlan{}, fmt.Errorf("create Go lookup directory: %w", err)
	}
	defer os.RemoveAll(dir)
	// Stop Go from finding a parent go.mod even when TMPDIR is inside a module.
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module depctl.local/lookup\n"), 0600); err != nil {
		return discovery.UpdatePlan{}, fmt.Errorf("initialize Go lookup module: %w", err)
	}
	return discovery.PlanGoUpdates(ctx, o.repo, &discovery.CLiResolver{Directory: dir}, o.module, o.fixes)
}

// Read the registry pins and release policy at the same revision.
func (o *completedDiscoveryOptions) planRegistry(ctx context.Context) (discovery.UpdatePlan, error) {
	base, err := o.repo.Head(ctx)
	if err != nil {
		return discovery.UpdatePlan{}, fmt.Errorf("resolve registry plan base: %w", err)
	}
	days, err := repository.MinimumReleaseAgeDays(ctx, o.repo, base)
	if err != nil {
		return discovery.UpdatePlan{}, fmt.Errorf("read minimum release age: %w", err)
	}
	resolve := dependabot.PlanNPM
	if o.ecosystem == "docker" {
		resolve = dependabot.PlanDocker
	}
	updates, err := resolve(ctx, o.repo, base, time.Now(), days)
	if err != nil {
		return discovery.UpdatePlan{}, fmt.Errorf("resolve registry pins: %w", err)
	}
	for i, row := range updates {
		if fix, ok := discovery.SecurityUpdate(row, o.fixes[row.Package], "v"); ok {
			updates[i] = fix
		}
	}
	plan := discovery.UpdatePlan{
		Envelope:  schema.Envelope{SchemaVersion: schema.Version, Kind: "UpdatePlan"},
		BaseSHA:   base,
		Ecosystem: o.ecosystem,
		Updates:   updates,
	}
	return plan, nil
}
