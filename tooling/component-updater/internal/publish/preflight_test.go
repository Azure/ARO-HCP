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
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPreflightTokenIdentity covers the user-token path: the credential's
// login must equal the actor.
func TestPreflightTokenIdentity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"login": "aro-hcp-robot[bot]"}`)
	}))
	defer server.Close()
	previous := githubAPIBaseURL
	githubAPIBaseURL = server.URL
	defer func() { githubAPIBaseURL = previous }()

	token := func(context.Context) (string, error) { return "token", nil }
	if err := Preflight(context.Background(), token, "", "", "aro-hcp-robot[bot]"); err != nil {
		t.Fatalf("Preflight() error = %v, want the matching identity accepted", err)
	}
	err := Preflight(context.Background(), token, "", "", "someone-else")
	if err == nil || !strings.Contains(err.Error(), `authenticates as "aro-hcp-robot[bot]"`) {
		t.Fatalf("Preflight() error = %v, want both identities named", err)
	}
}

// TestPreflightAppIdentity covers the App path: the App's slug must equal the
// actor, and the call must carry an App assertion rather than an
// installation token.
func TestPreflightAppIdentity(t *testing.T) {
	var authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app" {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		authorization = r.Header.Get("Authorization")
		fmt.Fprint(w, `{"slug": "aro-hcp-robot"}`)
	}))
	defer server.Close()
	previous := githubAPIBaseURL
	githubAPIBaseURL = server.URL
	defer func() { githubAPIBaseURL = previous }()

	appIDPath, keyPath := writeAppCredentials(t)
	token := func(context.Context) (string, error) { return "installation-token", nil }
	if err := Preflight(context.Background(), token, appIDPath, keyPath, "aro-hcp-robot[bot]"); err != nil {
		t.Fatalf("Preflight() error = %v, want the App identity accepted", err)
	}
	if authorization == "" || strings.Contains(authorization, "installation-token") {
		t.Fatalf("Authorization = %q, want an App assertion", authorization)
	}
	err := Preflight(context.Background(), token, appIDPath, keyPath, "someone-else")
	if err == nil || !strings.Contains(err.Error(), `publishes as "aro-hcp-robot[bot]"`) {
		t.Fatalf("Preflight() error = %v, want the App identity named", err)
	}
}

// TestPreflightSurfacesAPIErrorBodies covers the diagnosis path: a refused
// call quotes a bounded slice of the response.
func TestPreflightSurfacesAPIErrorBodies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
	}))
	defer server.Close()
	previous := githubAPIBaseURL
	githubAPIBaseURL = server.URL
	defer func() { githubAPIBaseURL = previous }()

	token := func(context.Context) (string, error) { return "token", nil }
	err := Preflight(context.Background(), token, "", "", "aro-hcp-robot[bot]")
	if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "bad credentials") {
		t.Fatalf("Preflight() error = %v, want the API error body", err)
	}
}

// TestPreflightPropagatesTokenErrors covers a failing credential source.
func TestPreflightPropagatesTokenErrors(t *testing.T) {
	token := func(context.Context) (string, error) { return "", errors.New("no token") }
	if err := Preflight(context.Background(), token, "", "", "aro-hcp-robot[bot]"); err == nil || !strings.Contains(err.Error(), "no token") {
		t.Fatalf("Preflight() error = %v, want the token error", err)
	}
}

// writeAppCredentials creates a temporary App ID file and RSA key.
func writeAppCredentials(t *testing.T) (string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	directory := t.TempDir()
	appIDPath := filepath.Join(directory, "app-id")
	if err := os.WriteFile(appIDPath, []byte("123456"), 0o600); err != nil {
		t.Fatalf("write App ID: %v", err)
	}
	keyPath := filepath.Join(directory, "app-key")
	encoded := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(keyPath, encoded, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return appIDPath, keyPath
}
