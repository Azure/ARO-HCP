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

// Package kustotest runs integration tests against a disposable local Kusto
// emulator (Kustainer). Tests using it skip unless KUSTO_TEST_ENDPOINT is set:
//
//	podman run -d -p 18089:8080 -e ACCEPT_EULA=Y mcr.microsoft.com/azuredataexplorer/kustainer-linux:latest
//	KUSTO_TEST_ENDPOINT=http://127.0.0.1:18089 go test ./pkg/cirunrefs ./pkg/cipullrequests -run Integration -v
//
// It refuses non-loopback endpoints and gives each test its own database. The
// emulator has no managed ingestion queue, so tests replace a controller's
// submit seam with DB.Ingest, which uses `.ingest inline`.
package kustotest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-kusto-go/azkustodata"
	"github.com/Azure/azure-kusto-go/azkustodata/kql"
	"github.com/Azure/azure-kusto-go/azkustodata/query"

	"github.com/Azure/ARO-HCP/tooling/hcpctl/pkg/kusto"
)

// DB is a disposable database on the emulator.
type DB struct {
	Endpoint string
	Name     string
	client   *azkustodata.Client
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// New creates a database and runs the named table scripts from
// dev-infrastructure/modules/logs/kusto/tables in it.
func New(t *testing.T, scripts ...string) *DB {
	t.Helper()
	endpoint := os.Getenv("KUSTO_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("set KUSTO_TEST_ENDPOINT to a disposable local Kusto emulator")
	}
	u, err := url.Parse(endpoint)
	require.NoError(t, err)
	require.Equal(t, "http", u.Scheme)
	require.Contains(t, []string{"localhost", "127.0.0.1", "::1"}, u.Hostname())
	require.Nil(t, u.User)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	t.Cleanup(transport.CloseIdleConnections)
	httpClient := &http.Client{Timeout: 30 * time.Second, Transport: kusto.CompleteTransport{Base: roundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "http" || r.URL.Host != u.Host {
			return nil, fmt.Errorf("refusing request outside local emulator: %s", r.URL)
		}
		return transport.RoundTrip(r)
	})}}
	client, err := azkustodata.New(azkustodata.NewConnectionStringBuilder(endpoint), azkustodata.WithHttpClient(httpClient))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	db := &DB{Endpoint: endpoint, Name: fmt.Sprintf("facts_integration_%d", time.Now().UnixNano()), client: client}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	_, err = client.Mgmt(ctx, "", (&kql.Builder{}).AddUnsafe(fmt.Sprintf(`.create database %s persist (@"/kustodata/dbs/%s/md", @"/kustodata/dbs/%s/data")`, db.Name, db.Name, db.Name)))
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := client.Mgmt(ctx, "", (&kql.Builder{}).AddUnsafe(".drop database "+db.Name))
		require.NoError(t, err)
	})
	for _, script := range scripts {
		content, err := os.ReadFile(filepath.Join(repoRoot(t), "dev-infrastructure/modules/logs/kusto/tables", script))
		require.NoError(t, err)
		dataset, err := client.Mgmt(ctx, db.Name, (&kql.Builder{}).AddUnsafe(".execute database script <|\n"+string(content)))
		require.NoError(t, err)
		for _, table := range dataset.Tables() {
			for _, row := range table.Rows() {
				result, err := row.StringByName("Result")
				require.NoError(t, err)
				require.Equal(t, "Completed", result, "%s: %s", script, row.String())
			}
		}
	}
	return db
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "dev-infrastructure/modules/logs/kusto")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent, "repository root not found")
		dir = parent
	}
}

// Ingest stores JSON-lines rows through the table's ingestion mapping, as the
// production ingestor would once the queue delivers them.
func (db *DB) Ingest(ctx context.Context, table, mapping string, payload *bytes.Buffer) error {
	statement := kql.New(".ingest inline into table ").AddTable(table).AddLiteral(" with (format='multijson', ingestionMappingReference=").AddString(mapping).AddLiteral(") <| ").AddUnsafe(payload.String())
	_, err := db.client.Mgmt(ctx, db.Name, statement)
	return err
}

// IngestRows encodes rows as JSON lines and ingests them.
func (db *DB) IngestRows(ctx context.Context, t *testing.T, table, mapping string, rows ...any) {
	t.Helper()
	var payload bytes.Buffer
	for _, row := range rows {
		require.NoError(t, json.NewEncoder(&payload).Encode(row))
	}
	require.NoError(t, db.Ingest(ctx, table, mapping, &payload))
}

// Rows runs a read-only query.
func (db *DB) Rows(ctx context.Context, t *testing.T, statement string) []query.Row {
	t.Helper()
	dataset, err := kusto.CompleteQuery(ctx, db.client, db.Name, (&kql.Builder{}).AddUnsafe(statement))
	require.NoError(t, err)
	table, err := kusto.PrimaryTable(dataset)
	require.NoError(t, err)
	return table.Rows()
}
