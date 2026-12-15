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

package cirunrefs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/Azure/azure-kusto-go/azkustodata"
	"github.com/Azure/azure-kusto-go/azkustodata/kql"
	"github.com/Azure/azure-kusto-go/azkustodata/query"
	"github.com/Azure/azure-kusto-go/azkustoingest"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/Azure/ARO-HCP/tooling/hcpctl/pkg/kusto"
	"github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/config"
	tenantkusto "github.com/Azure/ARO-HCP/tooling/tenant-quota/pkg/kusto"
)

const (
	maxReadRows  = 100000
	maxReadBytes = 64 << 20
)

// outcomeColumns is the part of ciJobOutcomes this controller reads.
var outcomeColumns = map[string]string{"buildId": "string", "prowUrl": "string", "family": "string", "finishedAt": "datetime"}

func (c *Controller) initializeKusto(ctx context.Context) error {
	credential, err := azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{RequireAzureTokenCredentials: true})
	if err != nil {
		return fmt.Errorf("create Kusto credential: %w", err)
	}
	return c.initializeKustoWithCredential(ctx, credential)
}

// initializeKustoWithCredential verifies the tables and mapping, then wires the
// seams to live clients. A nil credential is for local emulators.
func (c *Controller) initializeKustoWithCredential(ctx context.Context, credential azcore.TokenCredential) error {
	lifetime, cancel := context.WithCancel(ctx)
	httpClient := *c.client
	base := httpClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	httpClient.Transport = kusto.CompleteTransport{Base: tenantkusto.OwnerLifetimeTransport{Lifetime: lifetime, Base: base}, MaxResponseBytes: maxReadBytes}
	settings := c.config.CIJobOutcomes
	refs := c.config.CIRunRefs.Refs
	connection := azkustodata.NewConnectionStringBuilder(settings.ClusterURI)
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
				c.logger.Error("Close run refs ingestor", "error", err)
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
	for _, table := range []struct {
		name    string
		columns map[string]string
	}{
		{settings.Outcomes.Table, outcomeColumns},
		{refs.Table, refsColumns},
	} {
		if err := c.checkSchema(ctx, client, table.name, table.columns); err != nil {
			return err
		}
	}
	if err := c.checkMapping(ctx, client, refs, refsColumns); err != nil {
		return err
	}
	ingestionConnection := azkustodata.NewConnectionStringBuilder(settings.IngestionURI)
	if credential != nil {
		ingestionConnection = ingestionConnection.WithTokenCredential(credential)
	}
	ingestor, err = azkustoingest.New(ingestionConnection, azkustoingest.WithHttpClient(&httpClient),
		azkustoingest.WithDefaultDatabase(settings.Database), azkustoingest.WithDefaultTable(refs.Table))
	if err != nil {
		return fmt.Errorf("create run refs ingestor: %w", err)
	}
	c.readBuildIDs = func(ctx context.Context, before string, limit int) ([]string, error) {
		return c.loadBuildIDs(ctx, client, before, limit)
	}
	c.readRunOutcome = func(ctx context.Context, build string) (runOutcome, bool, error) {
		return c.loadRunOutcome(ctx, client, build)
	}
	c.refsVisible = func(ctx context.Context, build string) (bool, error) {
		rows, err := c.query(ctx, client, visibleQuery(refs.Table), map[string]any{"buildId": build}, map[string]string{"buildId": "string"})
		return len(rows) > 0, err
	}
	c.submit = func(ctx context.Context, payload *bytes.Buffer) error {
		ctx, cancel := context.WithTimeout(ctx, c.operationTimeout())
		defer cancel()
		if err := tenantkusto.IngestJSONLines(ctx, ingestor, refs.IngestionMapping, payload); err != nil {
			return fmt.Errorf("queue run refs: %w", err)
		}
		return nil
	}
	c.closeClients = closeClients
	ok = true
	return nil
}

// loadBuildIDs returns at most limit builds without refs rows strictly older
// than before (all when empty), newest first.
func (c *Controller) loadBuildIDs(ctx context.Context, client *azkustodata.Client, before string, limit int) ([]string, error) {
	rows, err := c.query(ctx, client, discoveryQuery(c.config.CIJobOutcomes, c.config.CIRunRefs.Refs.Table, limit), map[string]any{"before": before}, map[string]string{"buildId": "string"})
	if err != nil {
		return nil, err
	}
	if len(rows) > limit {
		return nil, fmt.Errorf("build page exceeds %d rows", limit)
	}
	builds := make([]string, 0, len(rows))
	previous := before
	for index, row := range rows {
		build, err := row.StringByName("buildId")
		if err != nil {
			return nil, fmt.Errorf("build row %d: %w", index, err)
		}
		if build == "" || (previous != "" && build >= previous) {
			return nil, fmt.Errorf("build row %d is empty or not strictly before the previous ID", index)
		}
		builds = append(builds, build)
		previous = build
	}
	return builds, nil
}

func (c *Controller) loadRunOutcome(ctx context.Context, client *azkustodata.Client, build string) (runOutcome, bool, error) {
	rows, err := c.query(ctx, client, outcomeQuery(c.config.CIJobOutcomes), map[string]any{"buildId": build}, map[string]string{"prowUrl": "string", "family": "string", "finishedAt": "datetime"})
	if err != nil || len(rows) == 0 {
		return runOutcome{}, false, err
	}
	url, err := rows[0].StringByName("prowUrl")
	if err != nil {
		return runOutcome{}, false, err
	}
	family, err := rows[0].StringByName("family")
	if err != nil {
		return runOutcome{}, false, err
	}
	finishedAt, err := rows[0].DateTimeByName("finishedAt")
	if err != nil {
		return runOutcome{}, false, err
	}
	outcome := runOutcome{ProwURL: url, Family: family}
	if finishedAt != nil {
		outcome.FinishedAt = finishedAt.UTC()
	}
	return outcome, true, nil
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

func (c *Controller) checkMapping(ctx context.Context, client *azkustodata.Client, table config.KustoTableConfig, columns map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, c.operationTimeout())
	defer cancel()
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
		return fmt.Errorf("decode run refs mapping: %w", err)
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
