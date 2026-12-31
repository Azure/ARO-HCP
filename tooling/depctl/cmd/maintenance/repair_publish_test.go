// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	gh "github.com/google/go-github/v69/github"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// ownedPullFixture serves one pull request JSON body for the owned-PR checks.
func ownedPullFixture(t *testing.T, mutate func(map[string]any)) *githublib.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/Azure/ARO-HCP/pulls/42" {
			http.NotFound(w, r)
			return
		}
		labels := []map[string]string{{"name": "agentic-dependabot"}}
		body := map[string]any{
			"number": 42,
			"state":  "open",
			"user":   map[string]string{"login": "aro-hcp-robot[bot]", "type": "Bot"},
			"head": map[string]any{
				"repo": map[string]string{"full_name": "Azure/ARO-HCP"},
				"ref":  "bot/typespec",
				"sha":  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			},
			"base":   map[string]any{"ref": "main", "repo": map[string]string{"full_name": "Azure/ARO-HCP"}},
			"title":  "fix(deps): typespec to 1.16.0",
			"labels": labels,
			"merged": false,
			"draft":  false,
			"body":   "",
		}
		if mutate != nil {
			mutate(body)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(server.Close)
	api := gh.NewClient(server.Client())
	api.BaseURL, _ = url.Parse(server.URL + "/")
	client, err := githublib.NewClient("Azure/ARO-HCP", api)
	if err != nil {
		t.Fatalf("build client: %v", err)
	}
	return client
}

// TestVerifyOwnedPull covers every identity rejection and the accept path.
func TestVerifyOwnedPull(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tests := []struct {
		name    string
		mutate  func(map[string]any)
		wantErr string
	}{
		{name: "accept"},
		{
			name:    "closed",
			mutate:  func(b map[string]any) { b["state"] = "closed" },
			wantErr: "is not open",
		},
		{
			name:    "foreign_author",
			mutate:  func(b map[string]any) { b["user"] = map[string]string{"login": "dependabot[bot]", "type": "Bot"} },
			wantErr: "not authored by",
		},
		{
			name: "fork_head",
			mutate: func(b map[string]any) {
				b["head"].(map[string]any)["repo"] = map[string]string{"full_name": "raelga/ARO-HCP"}
			},
			wantErr: "head repository is",
		},
		{
			name:    "wrong_base_branch",
			mutate:  func(b map[string]any) { b["base"].(map[string]any)["ref"] = "release" },
			wantErr: "base branch is",
		},
		{
			name:    "wrong_title_prefix",
			mutate:  func(b map[string]any) { b["title"] = "chore(deps): typespec" },
			wantErr: "lacks the",
		},
		{
			name: "missing_owned_label",
			mutate: func(b map[string]any) {
				b["labels"] = []map[string]string{{"name": "area/ci"}}
			},
			wantErr: "lacks the agentic-dependabot label",
		},
		{
			name:    "moved_head",
			mutate:  func(b map[string]any) { b["head"].(map[string]any)["sha"] = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" },
			wantErr: "head is",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := ownedPullFixture(t, test.mutate)
			pr, err := client.PullRequest(t.Context(), 42)
			if err != nil {
				t.Fatalf("read fixture PR: %v", err)
			}
			err = verifyOwnedPull(pr, "Azure/ARO-HCP", sha)
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q", test.wantErr)
			}
			if !contains(err.Error(), test.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), test.wantErr)
			}
		})
	}
}
