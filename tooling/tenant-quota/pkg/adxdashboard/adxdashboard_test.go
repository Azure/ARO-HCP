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

package adxdashboard

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

const miniSpec = `{
  "title": "Mini", "dataFloor": "2026-01-01", "timeRangeDays": 7,
  "dataSource": {"name": "ds", "clusterUri": "https://c.example", "database": "db"},
  "baseQueries": [{"name": "_pool"}, {"name": "_runs"}],
  "pages": [{"id": "one", "title": "One"}, {"id": "two", "title": "Two"}]
}`

const miniParams = `[
  {"variableName": "_startTime", "kind": "timerange-start", "pages": ["one"], "harnessDefault": "ago(7d)"},
  {"variableName": "_endTime", "kind": "timerange-end", "pages": ["one"], "harnessDefault": "now()"},
  {"variableName": "_env", "kind": "string-multi-fixed", "pages": ["one", "two"], "values": ["dev", "int"], "harnessDefault": "dynamic(null)"},
  {"variableName": "_job", "kind": "string-multi-query", "pages": ["one"], "query": "_pool | distinct jobName", "column": "jobName", "harnessDefault": "dynamic(null)"},
  {"variableName": "_stat", "kind": "string-single-fixed", "pages": ["two"], "values": ["P50", "P90"], "harnessDefault": "\"P50\""},
  {"variableName": "_pick", "kind": "string-freetext", "pages": ["two"], "harnessDefault": "\"\""}
]`

func miniFS() fstest.MapFS {
	return fstest.MapFS{
		"spec.json":        {Data: []byte(miniSpec)},
		"params.json":      {Data: []byte(miniParams)},
		"notice.md":        {Data: []byte("Data starts {{DATA_FLOOR}}.")},
		"base/_pool.kql":   {Data: []byte("jobs | where startedAt >= {{DATA_FLOOR}} and startedAt < _endTime\n")},
		"base/_runs.kql":   {Data: []byte("_pool | where isempty(_env) or env in (_env)\n")},
		"kql/one/info.md":  {Data: []byte("About one")},
		"kql/two/info.md":  {Data: []byte("About two")},
		"kql/one/runs.kql": {Data: []byte("_runs | count")},
		"kql/two/note.kql": {Data: []byte("print 1")},
		"kql/one/manifest.json": {Data: []byte(`{"tiles": [
		  {"id": "runs", "title": "Runs", "visualType": "table", "layout": {"x": 0, "y": 6, "width": 12, "height": 6}, "visualOptions": {},
		   "crossFilter": [{"column": "Select", "parameter": "_pick"}],
		   "drillthrough": [{"toPage": "two", "pairs": [{"column": "Select", "parameter": "_pick"}]}]}
		]}`)},
		"kql/two/manifest.json": {Data: []byte(`{"tiles": [
		  {"id": "note", "title": "Note", "visualType": "table", "hideTitle": true, "layout": {"x": 0, "y": 6, "width": 12, "height": 6}, "visualOptions": {}}
		]}`)},
	}
}

func TestDocument(t *testing.T) {
	spec, err := Load(miniFS())
	require.NoError(t, err)
	doc, err := spec.Document()
	require.NoError(t, err)

	queries := map[string]map[string]any{}
	for _, q := range doc["queries"].([]any) {
		queries[q.(map[string]any)["text"].(string)] = q.(map[string]any)
	}
	// _runs uses _env directly and _pool through a base query, which uses _endTime: all three are listed.
	require.Equal(t, []string{"_endTime", "_env", "_pool"}, queries["_pool | where isempty(_env) or env in (_env)"]["usedVariables"])
	require.Equal(t, []string{"_endTime", "_env", "_pool", "_runs"}, queries["_runs | count"]["usedVariables"], "base queries are listed transitively")
	require.Contains(t, queries, "jobs | where startedAt >= 2026-01-01 and startedAt < _endTime", "data floor is substituted")

	params := map[string]map[string]any{}
	for _, p := range doc["parameters"].([]any) {
		m := p.(map[string]any)
		name, _ := m["variableName"].(string)
		if name == "" {
			name = m["beginVariableName"].(string)
		}
		params[name] = m
	}
	require.Len(t, params, 5, "the range end is paired with its start")
	require.Equal(t, map[string]any{"kind": "dynamic", "count": 7, "unit": "days"}, params["_startTime"]["defaultValue"])
	for _, name := range []string{"_env", "_job"} {
		require.Equal(t, true, params[name]["includeAllOption"], name)
		require.Equal(t, true, params[name]["allIsNull"], name)
		require.Equal(t, map[string]any{"kind": "all"}, params[name]["defaultValue"], name)
	}
	require.Equal(t, map[string]any{"kind": "value", "value": "P50"}, params["_stat"]["defaultValue"])

	var runs, note map[string]any
	for _, tile := range doc["tiles"].([]any) {
		switch tile.(map[string]any)["title"] {
		case "Runs":
			runs = tile.(map[string]any)
		case "Note":
			note = tile.(map[string]any)
		}
	}
	require.Equal(t, "column", runs["visualOptions"].(map[string]any)["crossFilter"].([]any)[0].(map[string]any)["interaction"])
	require.Equal(t, true, note["hideTitle"])

	again, err := Load(miniFS())
	require.NoError(t, err)
	second, err := again.Document()
	require.NoError(t, err)
	a, _ := Marshal(doc)
	b, _ := Marshal(second)
	require.Equal(t, string(a), string(b), "ids and order are deterministic")
}

func TestLoadRejects(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(fstest.MapFS)
		want string
	}{
		"unknown manifest key": {func(f fstest.MapFS) {
			f["kql/two/manifest.json"] = &fstest.MapFile{Data: []byte(`{"tiles": [], "page": "two"}`)}
		}, `unknown field "page"`},
		"missing kql": {func(f fstest.MapFS) { delete(f, "kql/one/runs.kql") }, "runs.kql"},
		"unknown parameter kind": {func(f fstest.MapFS) {
			f["params.json"] = &fstest.MapFile{Data: []byte(`[{"variableName": "_x", "kind": "bogus", "pages": ["one"]}]`)}
		}, `unknown kind "bogus"`},
		"unknown page in parameter": {func(f fstest.MapFS) {
			f["params.json"] = &fstest.MapFile{Data: []byte(`[{"variableName": "_startTime", "kind": "timerange-start", "pages": ["three"]}, {"variableName": "_endTime", "kind": "timerange-end", "pages": []}]`)}
		}, `unknown page "three"`},
		"unknown drillthrough page": {func(f fstest.MapFS) {
			f["kql/one/manifest.json"] = &fstest.MapFile{Data: []byte(`{"tiles": [{"id": "runs", "title": "R", "visualType": "table", "layout": {}, "visualOptions": {}, "drillthrough": [{"toPage": "nope", "pairs": []}]}]}`)}
		}, `unknown page "nope"`},
		"unknown cross filter parameter": {func(f fstest.MapFS) {
			f["kql/one/manifest.json"] = &fstest.MapFile{Data: []byte(`{"tiles": [{"id": "runs", "title": "R", "visualType": "table", "layout": {}, "visualOptions": {}, "crossFilter": [{"column": "c", "parameter": "_nope"}]}]}`)}
		}, `unknown parameter "_nope"`},
		"duplicate tile": {func(f fstest.MapFS) {
			f["kql/one/manifest.json"] = &fstest.MapFile{Data: []byte(`{"tiles": [{"id": "runs", "title": "R", "visualType": "table", "layout": {}}, {"id": "runs", "title": "R", "visualType": "table", "layout": {}}]}`)}
		}, `duplicate tile "runs"`},
		"unresolved placeholder": {func(f fstest.MapFS) { f["base/_pool.kql"] = &fstest.MapFile{Data: []byte("x {{FROM}}")} }, "unresolved placeholder"},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := miniFS()
			tc.edit(fsys)
			_, err := Load(fsys)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestValidateRejectsInvalidDocument(t *testing.T) {
	spec, err := Load(miniFS())
	require.NoError(t, err)
	doc := spec.build()
	doc["parameters"].([]any)[1].(map[string]any)["variableName"] = "__bad"
	require.ErrorContains(t, Validate(doc), "schema 52")
}

type fakeCredential struct{}

func (fakeCredential) GetToken(_ context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	if len(opts.Scopes) != 1 || opts.Scopes[0] != Audience+"/.default" {
		return azcore.AccessToken{}, errors.New("unexpected scope")
	}
	return azcore.AccessToken{Token: "tok", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

const dashboardID = "49688873-9554-4c68-816b-08a54574fb50"

type fakeService struct {
	stored   map[string]any
	puts     []map[string]any
	putCode  int
	getCalls int
}

func (f *fakeService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/dashboards/"+dashboardID || r.Header.Get("Authorization") != "Bearer tok" {
		http.Error(w, "unexpected request", http.StatusTeapot)
		return
	}
	switch r.Method {
	case http.MethodGet:
		f.getCalls++
		_ = json.NewEncoder(w).Encode(f.stored)
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		var doc map[string]any
		_ = json.Unmarshal(body, &doc)
		f.puts = append(f.puts, doc)
		if f.putCode != 0 {
			http.Error(w, "nope", f.putCode)
		}
	}
}

func TestDeploy(t *testing.T) {
	spec, err := Load(miniFS())
	require.NoError(t, err)
	doc, err := spec.Document()
	require.NoError(t, err)

	newService := func() (*fakeService, *Client) {
		svc := &fakeService{stored: map[string]any{
			"id": dashboardID, "eTag": "etag-1", "schema_version": 93, "createdBy": "me", "createdAt": 1.0, "embeddedApps": []any{},
			"isDashboardEditor": true, "title": "old", "tiles": []any{},
		}}
		server := httptest.NewServer(svc)
		t.Cleanup(server.Close)
		return svc, &Client{Endpoint: server.URL, HTTPClient: server.Client(), Credential: fakeCredential{}}
	}

	t.Run("update keeps server fields and replaces content", func(t *testing.T) {
		svc, client := newService()
		_, err := client.Deploy(t.Context(), dashboardID, doc, false)
		require.NoError(t, err)
		require.Len(t, svc.puts, 1)
		put := svc.puts[0]
		require.Equal(t, dashboardID, put["id"], "the server id replaces the generated id")
		require.Equal(t, "etag-1", put["eTag"])
		require.EqualValues(t, 93, put["schema_version"])
		require.Equal(t, "Mini", put["title"])
		require.Len(t, put["tiles"], 4)
		require.NotContains(t, put, "$schema")
		require.NotContains(t, put, "isDashboardEditor", "read-only server fields are not sent")
	})

	t.Run("dry run does not write", func(t *testing.T) {
		svc, client := newService()
		merged, err := client.Deploy(t.Context(), dashboardID, doc, true)
		require.NoError(t, err)
		require.Equal(t, "etag-1", merged["eTag"])
		require.Equal(t, 1, svc.getCalls)
		require.Empty(t, svc.puts)
	})

	t.Run("rejected write", func(t *testing.T) {
		for code, hint := range map[int]string{
			http.StatusForbidden:          "not an editor",
			http.StatusConflict:           "stale eTag",
			http.StatusPreconditionFailed: "stale eTag",
		} {
			svc, client := newService()
			svc.putCode = code
			_, err := client.Deploy(t.Context(), dashboardID, doc, false)
			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, code, apiErr.StatusCode)
			require.ErrorContains(t, err, hint)
		}
	})

	t.Run("stored dashboard without eTag is not overwritten", func(t *testing.T) {
		svc, client := newService()
		delete(svc.stored, "eTag")
		_, err := client.Deploy(t.Context(), dashboardID, doc, false)
		require.ErrorContains(t, err, "no eTag")
		require.Empty(t, svc.puts)
	})

	t.Run("id must be a UUID", func(t *testing.T) {
		_, client := newService()
		_, err := client.Deploy(t.Context(), "../permissions", doc, false)
		require.ErrorContains(t, err, "not a UUID")
	})

	t.Run("unknown dashboard", func(t *testing.T) {
		_, client := newService()
		_, err := client.Deploy(t.Context(), "11111111-1111-1111-1111-111111111111", doc, false)
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
	})
}
