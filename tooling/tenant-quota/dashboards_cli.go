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
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/Azure/ARO-HCP/tooling/tenant-quota/dashboards"
	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/adxdashboard"
)

const dashboardsUsage = `Usage: tenant-quota-collector dashboards COMMAND [OPTIONS]

Commands:
  render [--out PATH]                         write the CI Health dashboard JSON (stdout by default)
  deploy --dashboard-id ID [--dry-run]        replace the content of an existing dashboard

deploy authenticates with the ambient Azure login (AZURE_TOKEN_CREDENTIALS must be set),
which must be an editor of the dashboard. --dry-run reads the dashboard, merges, prints the
document that would be sent to stdout and writes nothing.`

type rawDashboardsOptions struct {
	Command     string
	Out         string
	DashboardID string
	DryRun      bool
}

type validatedDashboardsOptions struct{ rawDashboardsOptions }

type completedDashboardsOptions struct {
	validatedDashboardsOptions
	Spec   *adxdashboard.Spec
	Client *adxdashboard.Client // deploy only
}

// parseDashboards turns arguments into validated options. flag.ErrHelp means help was printed.
func parseDashboards(args []string, stderr io.Writer) (*validatedDashboardsOptions, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("%s", dashboardsUsage)
	}
	raw := rawDashboardsOptions{Command: args[0]}
	flags := flag.NewFlagSet("dashboards "+raw.Command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	switch raw.Command {
	case "render":
		flags.StringVar(&raw.Out, "out", "", "write to this file instead of stdout")
	case "deploy":
		flags.StringVar(&raw.DashboardID, "dashboard-id", "", "server id of the dashboard (UUID in its URL; required)")
		flags.BoolVar(&raw.DryRun, "dry-run", false, "read and merge only; print the merged document to stdout")
	case "--help", "-h", "-help":
		_, err := fmt.Fprintln(stderr, dashboardsUsage)
		return nil, errors.Join(err, flag.ErrHelp)
	default:
		return nil, fmt.Errorf("unknown dashboards command %q\n\n%s", raw.Command, dashboardsUsage)
	}
	if err := flags.Parse(args[1:]); err != nil {
		return nil, err
	}
	if flags.NArg() != 0 {
		return nil, errors.New("positional arguments are not supported")
	}
	if raw.Command == "deploy" && raw.DashboardID == "" {
		return nil, errors.New("--dashboard-id is required")
	}
	return &validatedDashboardsOptions{raw}, nil
}

func (o *validatedDashboardsOptions) complete() (*completedDashboardsOptions, error) {
	spec, err := adxdashboard.Load(dashboards.CIHealth())
	if err != nil {
		return nil, fmt.Errorf("load CI Health dashboard: %w", err)
	}
	completed := &completedDashboardsOptions{validatedDashboardsOptions: *o, Spec: spec}
	if o.Command == "deploy" {
		credential, err := azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{RequireAzureTokenCredentials: true})
		if err != nil {
			return nil, fmt.Errorf("create Azure credential: %w", err)
		}
		completed.Client = adxdashboard.NewClient(credential)
	}
	return completed, nil
}

func (o *completedDashboardsOptions) run(ctx context.Context, stdout io.Writer, logger *slog.Logger) error {
	doc, err := o.Spec.Document()
	if err != nil {
		return err
	}
	if o.Command == "deploy" {
		merged, err := o.Client.Deploy(ctx, o.DashboardID, doc, o.DryRun)
		if err != nil {
			return err
		}
		logger.Info("Dashboard update", "dashboardId", o.DashboardID, "dryRun", o.DryRun, "tiles", len(doc["tiles"].([]any)))
		if !o.DryRun {
			return nil
		}
		doc = merged
	}
	out, err := adxdashboard.Marshal(doc)
	if err != nil {
		return err
	}
	if o.Out != "" {
		return os.WriteFile(o.Out, out, 0o644)
	}
	_, err = stdout.Write(out)
	return err
}

func runDashboards(ctx context.Context, args []string, stdout, stderr io.Writer, logger *slog.Logger) error {
	options, err := parseDashboards(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	completed, err := options.complete()
	if err != nil {
		return err
	}
	return completed.run(ctx, stdout, logger)
}
