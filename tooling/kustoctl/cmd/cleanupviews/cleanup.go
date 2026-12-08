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

package cleanupviews

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/kusto/armkusto/v2"
)

// These registrations are superseded by the consolidated hcpContainerLogsView-script.
// Keep this migration allowlist fixed; never delete tables, functions, or other scripts.
var obsoleteViewScripts = []string{
	"frontendLogsView-script",
	"backendLogsView-script",
	"kubeApplierLogsView-script",
	"clustersServiceLogsView-script",
	"fleetLogsView-script",
	"kubernetesEventsView-script",
	"cosmosResourceSnapshotsView-script",
	"kubernetesResourceSnapshotsView-script",
	"systemdLogsView-script",
	"azureVnetLogsView-script",
	"containerLogsView-script",
}

type options struct {
	subscriptionID string
	resourceGroup  string
	cluster        string
	database       string
	enabled        bool
	dryRun         bool
}

func NewCommand() *cobra.Command {
	opts := &options{}
	cmd := &cobra.Command{
		Use:   "cleanup-view-scripts",
		Short: "Delete superseded compatibility-view ARM script registrations",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return opts.run(cmd.Context())
		},
	}
	cmd.Flags().StringVar(&opts.subscriptionID, "subscription-id", "", "Subscription containing the Kusto cluster")
	cmd.Flags().StringVar(&opts.resourceGroup, "resource-group", "", "Resource group containing the Kusto cluster")
	cmd.Flags().StringVar(&opts.cluster, "cluster", "", "Kusto cluster name")
	cmd.Flags().StringVar(&opts.database, "database", "", "Consolidated logs database name")
	cmd.Flags().BoolVar(&opts.enabled, "enabled", true, "Clean up scripts only when the Kusto instance is managed")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Report planned deletions without accessing Azure")
	return cmd
}

func (o *options) validate() error {
	for _, field := range []struct{ name, value string }{
		{"subscription-id", o.subscriptionID},
		{"resource-group", o.resourceGroup},
		{"cluster", o.cluster},
		{"database", o.database},
	} {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("--%s is required", field.name)
		}
		if strings.ContainsAny(field.value, "/\\?#%") || field.value == "." || field.value == ".." {
			return fmt.Errorf("--%s must be a single resource-name segment", field.name)
		}
	}
	return nil
}

func (o *options) run(ctx context.Context) error {
	if !o.enabled {
		logr.FromContextOrDiscard(ctx).Info("Skipping view-script cleanup for an unmanaged Kusto instance")
		return nil
	}
	if err := o.validate(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	var client *armkusto.ScriptsClient
	if !o.dryRun {
		credential, err := azidentity.NewDefaultAzureCredential(nil)
		if err != nil {
			return fmt.Errorf("create Azure credential: %w", err)
		}
		client, err = armkusto.NewScriptsClient(o.subscriptionID, credential, nil)
		if err != nil {
			return fmt.Errorf("create Kusto scripts client: %w", err)
		}
	}
	return cleanup(ctx, o, client)
}

func cleanup(ctx context.Context, opts *options, client *armkusto.ScriptsClient) error {
	logger := logr.FromContextOrDiscard(ctx)
	scope := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Kusto/clusters/%s/databases/%s/scripts",
		opts.subscriptionID, opts.resourceGroup, opts.cluster, opts.database)

	// Kusto forbids concurrent script mutations on the same cluster.
	for _, name := range obsoleteViewScripts {
		if err := ctx.Err(); err != nil {
			return err
		}
		resourceID := scope + "/" + name
		if opts.dryRun {
			logger.Info("Would delete superseded view-script registration", "resourceID", resourceID)
			continue
		}

		logger.Info("Deleting superseded view-script registration", "resourceID", resourceID)
		poller, err := client.BeginDelete(ctx, opts.resourceGroup, opts.cluster, opts.database, name, nil)
		if err != nil {
			var responseError *azcore.ResponseError
			if errors.As(err, &responseError) && responseError.StatusCode == http.StatusNotFound {
				logger.Info("View-script registration is already absent", "resourceID", resourceID)
				continue
			}
			return fmt.Errorf("delete view-script registration %q: %w", resourceID, err)
		}
		if _, err := poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: 5 * time.Second}); err != nil {
			return fmt.Errorf("wait for deletion of view-script registration %q: %w", resourceID, err)
		}
		logger.Info("Deleted superseded view-script registration", "resourceID", resourceID)
	}
	return nil
}
