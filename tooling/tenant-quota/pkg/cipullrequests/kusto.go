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

package cipullrequests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Azure/azure-kusto-go/azkustodata"
	"github.com/Azure/azure-kusto-go/azkustodata/kql"
	"github.com/Azure/azure-kusto-go/azkustodata/query"
	"github.com/Azure/azure-kusto-go/azkustoingest"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/Azure/ARO-HCP/tooling/hcpctl/pkg/kusto"
	tenantkusto "github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/kusto"
)

const (
	maxReadRows  = 100000
	maxReadBytes = 64 << 20
)

func (c *Controller) initializeKusto(ctx context.Context) error {
	credential, err := azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{RequireAzureTokenCredentials: true})
	if err != nil {
		return fmt.Errorf("create Kusto credential: %w", err)
	}
	return c.initializeKustoWithCredential(ctx, credential)
}

// initializeKustoWithCredential verifies the table and mapping, then wires the
// seams to live clients. A nil credential is for local emulators.
func (c *Controller) initializeKustoWithCredential(ctx context.Context, credential azcore.TokenCredential) error {
	lifetime, cancel := context.WithCancel(ctx)
	httpClient := *c.client
	base := httpClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	httpClient.Transport = kusto.CompleteTransport{Base: tenantkusto.OwnerLifetimeTransport{Lifetime: lifetime, Base: base}, MaxResponseBytes: maxReadBytes}
	settings := c.config.CIPullRequests
	table := settings.PullRequests
	connection := azkustodata.NewConnectionStringBuilder(c.config.CIJobOutcomes.ClusterURI)
	if credential != nil {
		connection = connection.WithTokenCredential(credential)
	}
	client, err := azkustodata.New(connection, azkustodata.WithHttpClient(&httpClient))
	if err != nil {
		cancel()
		return fmt.Errorf("create query client: %w", err)
	}
	var ingestor *azkustoingest.Ingestion
	closeClients := func() {
		cancel()
		if ingestor != nil {
			if err := ingestor.Close(); err != nil {
				c.logger.Error("Close pull request ingestor", "error", err)
			}
		}
		if err := client.Close(); err != nil {
			c.logger.Error("Close query client", "error", err)
		}
	}
	ok := false
	defer func() {
		if !ok {
			closeClients()
		}
	}()
	if err := c.checkSchema(ctx, client, table.Table, pullRequestColumns); err != nil {
		return err
	}
	if err := c.checkMapping(ctx, client, pullRequestColumns); err != nil {
		return err
	}
	ingestionConnection := azkustodata.NewConnectionStringBuilder(c.config.CIJobOutcomes.IngestionURI)
	if credential != nil {
		ingestionConnection = ingestionConnection.WithTokenCredential(credential)
	}
	ingestor, err = azkustoingest.New(ingestionConnection, azkustoingest.WithHttpClient(&httpClient),
		azkustoingest.WithDefaultDatabase(c.config.CIJobOutcomes.Database), azkustoingest.WithDefaultTable(table.Table))
	if err != nil {
		return fmt.Errorf("create pull request ingestor: %w", err)
	}
	c.readNewest = func(ctx context.Context, numbers []int64) (map[int64]snapshotRow, error) {
		return c.loadNewest(ctx, client, numbers)
	}
	c.submit = func(ctx context.Context, payload *bytes.Buffer) error {
		ctx, cancel := context.WithTimeout(ctx, c.operationTimeout())
		defer cancel()
		if err := tenantkusto.IngestJSONLines(ctx, ingestor, table.IngestionMapping, payload); err != nil {
			return fmt.Errorf("queue pull request snapshots: %w", err)
		}
		return nil
	}
	c.closeClients = closeClients
	ok = true
	return nil
}

// loadNewest returns the newest visible snapshot of each listed pull request.
func (c *Controller) loadNewest(ctx context.Context, client *azkustodata.Client, numbers []int64) (map[int64]snapshotRow, error) {
	settings := c.config.CIPullRequests
	rows, err := c.query(ctx, client, newestQuery(settings.PullRequests.Table),
		map[string]any{"org": strings.ToLower(settings.Repository.Org), "repo": strings.ToLower(settings.Repository.Name), "numbers": numbers},
		map[string]string{"prNumber": "long", "observedAt": "datetime", "state": "string", "closedAt": "datetime", "mergedAt": "datetime", "baseRef": "string", "headSha": "string", "mergeCommitSha": "string"})
	if err != nil {
		return nil, err
	}
	newest := make(map[int64]snapshotRow, len(rows))
	for _, row := range rows {
		number, err := row.LongByName("prNumber")
		if err != nil || number == nil {
			return nil, fmt.Errorf("prNumber is missing: %v", err)
		}
		snap := snapshotRow{PRNumber: *number}
		observedAt, err := row.DateTimeByName("observedAt")
		if err != nil || observedAt == nil {
			return nil, fmt.Errorf("observedAt is missing: %v", err)
		}
		snap.ObservedAt = observedAt.UTC()
		for name, target := range map[string]*string{"state": &snap.State, "baseRef": &snap.BaseRef, "headSha": &snap.HeadSHA, "mergeCommitSha": &snap.MergeCommitSHA} {
			if *target, err = row.StringByName(name); err != nil {
				return nil, err
			}
		}
		closedAt, err := row.DateTimeByName("closedAt")
		if err != nil {
			return nil, fmt.Errorf("read closedAt: %w", err)
		}
		if closedAt != nil {
			utc := closedAt.UTC()
			snap.ClosedAt = &utc
		}
		mergedAt, err := row.DateTimeByName("mergedAt")
		if err != nil {
			return nil, fmt.Errorf("read mergedAt: %w", err)
		}
		if mergedAt != nil {
			utc := mergedAt.UTC()
			snap.MergedAt = &utc
		}
		newest[snap.PRNumber] = snap
	}
	return newest, nil
}

// query runs statement with payload bound as the dynamic parameter `request`.
func (c *Controller) query(ctx context.Context, client *azkustodata.Client, statement *kql.Builder, payload any, required map[string]string) ([]query.Row, error) {
	ctx, cancel := context.WithTimeout(ctx, c.operationTimeout())
	defer cancel()
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode query parameter: %w", err)
	}
	if len(encoded) > maxReadBytes {
		return nil, fmt.Errorf("query parameters exceed %d bytes", maxReadBytes)
	}
	params := kql.NewParameters().AddSerializedDynamic("request", encoded)
	dataset, err := kusto.CompleteQuery(ctx, client, c.config.CIJobOutcomes.Database, statement, azkustodata.QueryParameters(params))
	if err != nil {
		return nil, err
	}
	return primaryRows(dataset, required)
}

func primaryRows(dataset query.Dataset, required map[string]string) ([]query.Row, error) {
	table, err := kusto.PrimaryTable(dataset)
	if err != nil {
		return nil, err
	}
	columns := make(map[string]string, len(table.Columns()))
	for _, column := range table.Columns() {
		columns[column.Name()] = string(column.Type())
	}
	for name, kind := range required {
		if columns[name] != kind {
			return nil, fmt.Errorf("response requires %s:%s", name, kind)
		}
	}
	if len(table.Rows()) > maxReadRows {
		return nil, fmt.Errorf("query exceeds %d rows", maxReadRows)
	}
	return table.Rows(), nil
}

func (c *Controller) operationTimeout() time.Duration {
	if timeout := c.config.GetTimeout(); timeout > 0 {
		return timeout
	}
	return defaultOperationTimeout
}

func (c *Controller) checkSchema(ctx context.Context, client *azkustodata.Client, name string, required map[string]string) error {
	rows, err := c.query(ctx, client, kql.New("").AddTable(name).AddLiteral(" | getschema | project ColumnName, ColumnType"), map[string]any{}, nil)
	if err != nil {
		return fmt.Errorf("read %s schema: %w", name, err)
	}
	columns := map[string]string{}
	for _, row := range rows {
		column, err := row.StringByName("ColumnName")
		if err != nil {
			return err
		}
		kind, err := row.StringByName("ColumnType")
		if err != nil {
			return err
		}
		columns[column] = kind
	}
	for column, kind := range required {
		if columns[column] != kind {
			return fmt.Errorf("table %s requires %s:%s; deploy schema first", name, column, kind)
		}
	}
	return nil
}

func (c *Controller) checkMapping(ctx context.Context, client *azkustodata.Client, columns map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, c.operationTimeout())
	defer cancel()
	table := c.config.CIPullRequests.PullRequests
	statement := kql.New(".show table ").AddTable(table.Table).AddLiteral(" ingestion json mapping ").AddString(table.IngestionMapping)
	dataset, err := client.Mgmt(ctx, c.config.CIJobOutcomes.Database, statement, azkustodata.ServerTimeout(c.operationTimeout()))
	if err != nil {
		return fmt.Errorf("read %s mapping: %w", table.Table, err)
	}
	rows, err := primaryRows(dataset, nil)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return fmt.Errorf("expected one mapping %q, got %d; deploy schema first", table.IngestionMapping, len(rows))
	}
	mapping, err := rows[0].StringByName("Mapping")
	if err != nil {
		return err
	}
	return validateMapping(mapping, columns)
}

// validateMapping requires every column to be mapped exactly once from its own path and type.
func validateMapping(mapping string, columns map[string]string) error {
	entries, err := tenantkusto.ParseMapping(mapping)
	if err != nil {
		return fmt.Errorf("decode pull request mapping: %w", err)
	}
	found := map[string]bool{}
	for _, entry := range entries {
		kind, required := columns[entry.Column]
		if !required {
			continue
		}
		if found[entry.Column] {
			return fmt.Errorf("duplicate mapping for %s", entry.Column)
		}
		if !entry.Matches(entry.Column, kind) {
			return fmt.Errorf("invalid mapping for %s; deploy schema first", entry.Column)
		}
		found[entry.Column] = true
	}
	for column := range columns {
		if !found[column] {
			return fmt.Errorf("missing mapping for %s; deploy schema first", column)
		}
	}
	return nil
}
