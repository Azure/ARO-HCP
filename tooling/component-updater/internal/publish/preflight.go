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

package publish

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Preflight verifies the credential's login equals the actor before any
// work runs, so a wrong credential cannot orphan a proposal under a name
// nobody watches. A dry run never reaches here: it never reads a credential.
// App installation tokens cannot serve the user-token-only /user endpoint,
// so App credentials verify the App itself: GET /app with the App JWT.
func Preflight(ctx context.Context, token TokenSource, appIDPath, appKeyPath, actor string) error {
	if appIDPath != "" {
		return preflightApp(ctx, appIDPath, appKeyPath, actor)
	}
	value, err := token(ctx)
	if err != nil {
		return err
	}
	client := &http.Client{Transport: &tokenTransport{token: value}}
	var response struct {
		Login string `json:"login"`
	}
	if err := preflightRequest(ctx, client, githubAPIBaseURL+"/user", &response); err != nil {
		return err
	}
	if response.Login != actor {
		return fmt.Errorf("the credential authenticates as %q, not %q; pass --actor %q or fix the credential", response.Login, actor, response.Login)
	}
	return nil
}

// preflightApp verifies the App identity with a short-lived App assertion.
func preflightApp(ctx context.Context, appIDPath, appKeyPath, actor string) error {
	appID, err := os.ReadFile(appIDPath)
	if err != nil {
		return fmt.Errorf("read the GitHub App ID: %w", err)
	}
	key, err := readPrivateKey(appKeyPath)
	if err != nil {
		return err
	}
	assertion, err := appJWT(strings.TrimSpace(string(appID)), key, time.Now())
	if err != nil {
		return err
	}
	var response struct {
		Slug string `json:"slug"`
	}
	if err := preflightRequest(ctx, http.DefaultClient, githubAPIBaseURL+"/app", &response, assertion); err != nil {
		return err
	}
	if bot := response.Slug + "[bot]"; bot != actor {
		return fmt.Errorf("the GitHub App publishes as %q, not %q; pass --actor %q or fix the credential", bot, actor, bot)
	}
	return nil
}

// preflightRequest performs one authenticated call and decodes its JSON body,
// quoting a bounded slice of an error response for diagnosis. A non-empty
// assertion is sent as the App bearer; otherwise the client's transport
// carries the credential.
func preflightRequest(ctx context.Context, client *http.Client, url string, target any, assertion ...string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("build the preflight request: %w", err)
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	if len(assertion) > 0 && assertion[0] != "" {
		request.Header.Set("Authorization", "Bearer "+assertion[0])
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("call %s: %w", url, err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	if err != nil {
		return fmt.Errorf("read the response from %s: %w", url, err)
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("call %s returned %d: %s", url, response.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("decode the response from %s: %w", url, err)
	}
	return nil
}
