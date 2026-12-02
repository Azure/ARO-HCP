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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

const (
	// DefaultEndpoint is the Azure Data Explorer dashboards service. It has no
	// public documentation or support: Microsoft has said it is not an official
	// API, so a break shows up as a failing deploy step.
	DefaultEndpoint = "https://dashboards.kusto.windows.net"
	// Audience is the Azure AD application of that service.
	Audience = "35e917a9-4d95-4062-9d97-5781291353b9"
)

// serverFields are the fields of the stored dashboard that survive an update.
// Everything else comes from the generated document. The server rewrites
// schema_version to its own (93) and drops $schema, so those are never sent.
var serverFields = []string{"id", "eTag", "schema_version", "createdBy", "createdAt", "embeddedApps"}

// Client talks to the dashboards service as the identity of Credential, which
// must have been shared on the dashboard as an editor.
type Client struct {
	Endpoint   string
	HTTPClient *http.Client
	Credential azcore.TokenCredential
}

// NewClient returns a client for the production service.
func NewClient(credential azcore.TokenCredential) *Client {
	return &Client{Endpoint: DefaultEndpoint, HTTPClient: &http.Client{Timeout: 2 * time.Minute}, Credential: credential}
}

// Deploy replaces the content of the existing dashboard id by doc: it reads the
// stored dashboard (for its eTag), merges, and writes it back. With dryRun it
// stops before the write. It returns the merged document that was (or would be)
// sent. The server rejects a write whose eTag is stale.
func (c *Client) Deploy(ctx context.Context, id string, doc map[string]any, dryRun bool) (map[string]any, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, fmt.Errorf("dashboard id %q is not a UUID", id)
	}
	token, err := c.Credential.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{Audience + "/.default"}})
	if err != nil {
		return nil, fmt.Errorf("get token for the dashboards service: %w", err)
	}
	url := c.Endpoint + "/dashboards/" + id

	var stored map[string]any
	if err := c.do(ctx, http.MethodGet, url, token.Token, nil, &stored); err != nil {
		return nil, err
	}
	merged, err := Merge(stored, doc)
	if err != nil {
		return nil, err
	}
	if dryRun {
		return merged, nil
	}
	body, err := Marshal(merged)
	if err != nil {
		return nil, err
	}
	if err := c.do(ctx, http.MethodPut, url, token.Token, body, nil); err != nil {
		return nil, err
	}
	return merged, nil
}

// Merge returns doc with the server-owned fields of the stored dashboard.
func Merge(stored, doc map[string]any) (map[string]any, error) {
	if etag, _ := stored["eTag"].(string); etag == "" {
		return nil, fmt.Errorf("stored dashboard has no eTag; refusing to overwrite it blindly")
	}
	if id, _ := stored["id"].(string); id == "" {
		return nil, fmt.Errorf("stored dashboard has no id")
	}
	merged := make(map[string]any, len(doc))
	for k, v := range doc {
		if k != "$schema" {
			merged[k] = v
		}
	}
	for _, k := range serverFields {
		if v, ok := stored[k]; ok {
			merged[k] = v
		}
	}
	return merged, nil
}

func (c *Client) do(ctx context.Context, method, url, token string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		excerpt, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &APIError{Method: method, URL: url, StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(excerpt))}
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: decode response: %w", method, url, err)
	}
	return nil
}

// APIError is a non-2xx answer of the dashboards service.
type APIError struct {
	Method     string
	URL        string
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	hint := ""
	switch e.StatusCode {
	case http.StatusUnauthorized:
		hint = "the token was not accepted for audience " + Audience
	case http.StatusForbidden:
		hint = "the identity is not an editor of the dashboard: share it once as type \"user\", permission \"editor\" (PUT <dashboard>/permissions/members)"
	case http.StatusNotFound:
		hint = "no such dashboard; check --dashboard-id (the server id from the dashboard URL, not the id inside the JSON file)"
	case http.StatusConflict, http.StatusPreconditionFailed:
		hint = "the dashboard changed since it was read (stale eTag); run again"
	}
	msg := fmt.Sprintf("%s %s: HTTP %d", e.Method, e.URL, e.StatusCode)
	if hint != "" {
		msg += ": " + hint
	}
	if e.Body != "" {
		msg += " (" + e.Body + ")"
	}
	return msg
}
