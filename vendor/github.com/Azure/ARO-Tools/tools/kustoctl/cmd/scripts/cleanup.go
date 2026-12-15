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

package scripts

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/Azure/ARO-Tools/tools/cmdutils"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/kusto/armkusto/v2"
)

type RawCleanupOptions struct {
	SubscriptionID string
	ResourceGroup  string
	ClusterName    string
	DatabaseName   string
	Scripts        []string
	Timeout        time.Duration
	Enabled        bool
	DryRun         bool
}

func DefaultCleanupOptions() *RawCleanupOptions {
	return &RawCleanupOptions{Timeout: 10 * time.Minute, Enabled: true}
}

func (o *RawCleanupOptions) validate() error {
	fields := []struct{ name, value string }{
		{"subscription-id", o.SubscriptionID},
		{"resource-group", o.ResourceGroup},
		{"cluster", o.ClusterName},
		{"database", o.DatabaseName},
	}
	if len(o.Scripts) == 0 {
		return fmt.Errorf("at least one --script is required")
	}
	seen := make(map[string]bool, len(o.Scripts))
	for _, name := range o.Scripts {
		if seen[name] {
			return fmt.Errorf("duplicate --script %q", name)
		}
		seen[name] = true
		fields = append(fields, struct{ name, value string }{"script", name})
	}
	for _, field := range fields {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("--%s is required", field.name)
		}
		if strings.ContainsAny(field.value, "/\\?#%*") || field.value == "." || field.value == ".." {
			return fmt.Errorf("--%s must be a single resource-name segment", field.name)
		}
	}
	if o.Timeout <= 0 {
		return fmt.Errorf("timeout must be positive")
	}
	return nil
}

func (o *RawCleanupOptions) Run(ctx context.Context) error {
	if !o.Enabled {
		logr.FromContextOrDiscard(ctx).Info("Skipping disabled script cleanup")
		return nil
	}
	if err := o.validate(); err != nil {
		return fmt.Errorf("validation failed: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	var client *armkusto.ScriptsClient
	if !o.DryRun {
		credential, err := cmdutils.GetAzureTokenCredentials()
		if err != nil {
			return fmt.Errorf("create Azure credential: %w", err)
		}
		client, err = armkusto.NewScriptsClient(o.SubscriptionID, credential, nil)
		if err != nil {
			return fmt.Errorf("create Kusto scripts client: %w", err)
		}
	}
	return o.execute(ctx, client)
}

func (o *RawCleanupOptions) execute(ctx context.Context, client *armkusto.ScriptsClient) error {
	logger := logr.FromContextOrDiscard(ctx)
	scope := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Kusto/clusters/%s/databases/%s/scripts",
		o.SubscriptionID, o.ResourceGroup, o.ClusterName, o.DatabaseName)

	// Kusto forbids concurrent script mutations on the same cluster.
	for _, name := range o.Scripts {
		if err := ctx.Err(); err != nil {
			return err
		}
		resourceID := scope + "/" + name
		if o.DryRun {
			logger.Info("Would delete script registration", "resourceID", resourceID)
			continue
		}

		logger.Info("Deleting script registration", "resourceID", resourceID)
		poller, err := client.BeginDelete(ctx, o.ResourceGroup, o.ClusterName, o.DatabaseName, name, nil)
		if err != nil {
			return fmt.Errorf("delete script registration %q: %w", resourceID, err)
		}
		if _, err := poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: 5 * time.Second}); err != nil {
			return fmt.Errorf("wait for deletion of script registration %q: %w", resourceID, err)
		}
		logger.Info("Deleted script registration", "resourceID", resourceID)
	}
	return nil
}
