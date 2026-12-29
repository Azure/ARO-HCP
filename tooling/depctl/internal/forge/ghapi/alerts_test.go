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

package ghapi

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	gh "github.com/google/go-github/v69/github"
)

// newTestAlerts points an alert client at a test server.
func newTestAlerts(t *testing.T, handler http.HandlerFunc) *Alerts {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := gh.NewClient(server.Client())
	base, err := url.Parse(server.URL + "/")
	if err != nil {
		t.Fatalf("parsing server URL: %v", err)
	}
	client.BaseURL = base
	return &Alerts{client: client, owner: "owner", repo: "repo"}
}

// TestOpenAlertsReadsEveryPage keeps the sweep from acting on a partial listing.
func TestOpenAlertsReadsEveryPage(t *testing.T) {
	cases := []struct {
		name     string
		handler  http.HandlerFunc
		expected map[int]string
		fails    bool
	}{
		{
			name: "merges the second page",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "2" {
					fmt.Fprint(w, `[{"number":800,"dependency":{"manifest_path":"gone/go.mod"}}]`)
					return
				}
				w.Header().Set("Link", fmt.Sprintf(`<http://%s/repos/owner/repo/dependabot/alerts?page=2>; rel="next"`, r.Host))
				fmt.Fprint(w, `[{"number":792,"dependency":{"manifest_path":"tooling/imgctl/go.mod"}}]`)
			},
			expected: map[int]string{792: "tooling/imgctl/go.mod", 800: "gone/go.mod"},
		},
		{
			name: "fails on a second page error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "2" {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Link", fmt.Sprintf(`<http://%s/repos/owner/repo/dependabot/alerts?page=2>; rel="next"`, r.Host))
				fmt.Fprint(w, `[{"number":792,"dependency":{"manifest_path":"tooling/imgctl/go.mod"}}]`)
			},
			fails: true,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			alerts, err := newTestAlerts(t, test.handler).OpenAlerts(context.Background())
			if (err != nil) != test.fails {
				t.Fatalf("error = %v, fails = %t", err, test.fails)
			}
			if test.fails {
				if alerts != nil {
					t.Fatalf("alerts = %v, want nil on failure", alerts)
				}
				return
			}
			if len(alerts) != len(test.expected) {
				t.Fatalf("alerts = %v, want %v", alerts, test.expected)
			}
			for number, path := range test.expected {
				if alerts[number] != path {
					t.Fatalf("alert %d = %q, want %q", number, alerts[number], path)
				}
			}
		})
	}
}

// TestTreePathsKeepsReadFailuresDistinctFromMissingFiles is the guard that makes
// a dismissal trustworthy: only a complete tree can report a file as absent.
func TestTreePathsKeepsReadFailuresDistinctFromMissingFiles(t *testing.T) {
	const treeSHA = "tree-sha"
	tree := func(truncated bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/repos/owner/repo/commits/main":
				fmt.Fprintf(w, `{"sha":"commit-sha","commit":{"tree":{"sha":%q}}}`, treeSHA)
			case r.URL.Path == "/repos/owner/repo/git/trees/"+treeSHA:
				if r.URL.Query().Get("recursive") != "1" {
					t.Errorf("tree read is not recursive: %s", r.URL.RawQuery)
				}
				fmt.Fprintf(w, `{"sha":%q,"truncated":%t,"tree":[{"path":"tooling/imgctl/go.mod","type":"blob"},{"path":"tooling","type":"tree"}]}`, treeSHA, truncated)
			default:
				t.Errorf("unexpected request %s", r.URL.Path)
			}
		}
	}
	cases := []struct {
		name   string
		handle http.HandlerFunc
		exists bool
		fails  bool
	}{
		{name: "reads a complete tree", handle: tree(false), exists: true},
		{name: "fails on an unresolvable ref", handle: func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}, fails: true},
		{name: "fails on a truncated tree", handle: tree(true), fails: true},
		{name: "fails on an unreadable tree", handle: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/repos/owner/repo/commits/main" {
				fmt.Fprintf(w, `{"sha":"commit-sha","commit":{"tree":{"sha":%q}}}`, treeSHA)
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		}, fails: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			paths, err := newTestAlerts(t, test.handle).TreePaths(context.Background(), "main")
			if (err != nil) != test.fails {
				t.Fatalf("error = %v, fails = %t", err, test.fails)
			}
			if test.fails {
				return
			}
			if got := paths["tooling/imgctl/go.mod"]; got != test.exists {
				t.Fatalf("manifest present = %t, want %t", got, test.exists)
			}
			if paths["tooling"] {
				t.Fatal("directory entry reported as a file")
			}
		})
	}
}

// TestAlertsDismissPostsNotUsed keeps the dismissal reason and comment stable.
func TestAlertsDismissPostsNotUsed(t *testing.T) {
	var body bytes.Buffer
	alerts := newTestAlerts(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PATCH" || r.URL.Path != "/repos/owner/repo/dependabot/alerts/800" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if _, err := body.ReadFrom(r.Body); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `{"number":800}`)
	})
	if err := alerts.Dismiss(context.Background(), 800); err != nil {
		t.Fatalf("dismiss: %v", err)
	}
	if !bytes.Contains(body.Bytes(), []byte(`"not_used"`)) {
		t.Fatalf("body = %s", body.String())
	}
}
