// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package toolchain

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	gh "github.com/google/go-github/v69/github"
)

// TestBranchUpdateTarget checks admission for an individual PR snapshot.
func TestBranchUpdateTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*gh.PullRequest)
		want   string
		allow  bool
	}{
		{name: "owned behind PR", want: "1.26.11", allow: true},
		{name: "current", want: "1.26.11", change: func(p *gh.PullRequest) { p.MergeableState = gh.Ptr("clean") }},
		{name: "conflicting", want: "1.26.11", change: func(p *gh.PullRequest) { p.Mergeable = gh.Ptr(false) }},
		{name: "unconfirmed mergeability", want: "1.26.11", change: func(p *gh.PullRequest) { p.Mergeable = nil }},
		{name: "approved head", want: "1.26.11", change: func(p *gh.PullRequest) { p.Labels = []*gh.Label{{Name: gh.Ptr("lgtm")}} }},
		{name: "human PR", change: func(p *gh.PullRequest) { p.User.Login = gh.Ptr("human") }},
		{name: "wrong marker", change: func(p *gh.PullRequest) { p.Body = gh.Ptr("<!-- depctl-go-toolchain:1.26.12 -->") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pull := maintenancePull("1.26.11")
			if tc.change != nil {
				tc.change(pull)
			}
			if got, reason := branchUpdateTarget(pull); got != tc.want || (reason == "") != tc.allow {
				t.Fatalf("target = %q, reason = %q; want target %q and allowed = %t", got, reason, tc.want, tc.allow)
			}
		})
	}
}

// TestMaintainUpgrade checks the branch update boundary against changes after the pin lookup.
func TestMaintainUpgrade(t *testing.T) {
	const target = "1.26.11"
	for _, tc := range []struct {
		name        string
		planTarget  string
		workspace   string
		freshChange func(*gh.PullRequest)
		want        string
		wantWrite   bool
	}{
		{name: "older PR", planTarget: "1.26.12", want: "targets Go 1.26.11, not planned Go 1.26.12"},
		{name: "superseded on main", workspace: "go 1.26.12\n", want: "main already requires Go 1.26.12"},
		{name: "fresh hold", freshChange: func(p *gh.PullRequest) {
			p.Labels = []*gh.Label{{Name: gh.Ptr("do-not-merge/hold")}}
		}, want: "held or has LGTM"},
		{name: "fresh LGTM", freshChange: func(p *gh.PullRequest) {
			p.Labels = []*gh.Label{{Name: gh.Ptr("lgtm")}}
		}, want: "held or has LGTM"},
		{name: "head changed", freshChange: func(p *gh.PullRequest) {
			p.Head.SHA = gh.Ptr(strings.Repeat("c", 40))
		}, want: "changed during maintenance"},
		{name: "base changed", freshChange: func(p *gh.PullRequest) {
			p.Base.SHA = gh.Ptr(strings.Repeat("d", 40))
		}, want: "changed during maintenance"},
		{name: "target changed", freshChange: func(p *gh.PullRequest) {
			*p = *maintenancePull("1.26.12")
		}, want: "changed during maintenance"},
		{name: "accepted with head precondition", want: "Requested a branch update", wantWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := Plan{Repo: Repository, Target: target, BaseSHA: strings.Repeat("e", 40), OverlappingPRs: []Upgrade{{Number: 42}}}
			if tc.planTarget != "" {
				plan.Target = tc.planTarget
			}
			workspace := tc.workspace
			if workspace == "" {
				workspace = "go 1.26.10\n"
			}
			initial, fresh := maintenancePull(target), maintenancePull(target)
			if tc.freshChange != nil {
				tc.freshChange(fresh)
			}
			var pinsRead, freshRead, wrote atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const path = "/repos/Azure/ARO-HCP/pulls/42"
				switch {
				case r.Method == http.MethodGet && r.URL.Path == path && r.Header.Get("Authorization") == "Bearer read":
					pull := initial
					if pinsRead.Load() {
						pull = fresh
						freshRead.Store(true)
					}
					if err := json.NewEncoder(w).Encode(pull); err != nil {
						t.Errorf("encode pull request: %v", err)
					}
				case r.Method == http.MethodPut && r.URL.Path == path+"/update-branch" && r.Header.Get("Authorization") == "Bearer write":
					wrote.Store(true)
					if !freshRead.Load() {
						t.Error("branch update arrived before a PR read after the pin lookup")
					}
					var body struct {
						ExpectedHeadSHA string `json:"expected_head_sha"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode branch update: %v", err)
					}
					if body.ExpectedHeadSHA != initial.Head.GetSHA() {
						t.Errorf("expected_head_sha = %q, want %q", body.ExpectedHeadSHA, initial.Head.GetSHA())
					}
					w.WriteHeader(http.StatusAccepted)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			baseURL, err := url.Parse(server.URL + "/")
			if err != nil {
				t.Fatal(err)
			}
			reader := gh.NewClient(server.Client()).WithAuthToken("read")
			writer := gh.NewClient(server.Client()).WithAuthToken("write")
			reader.BaseURL, writer.BaseURL = baseURL, baseURL
			outcome, err := maintainUpgrade(t.Context(), plan, reader, writer, func(_ context.Context, repo, name, sha string) (string, error) {
				if repo != Repository || name != "go.work" || sha != initial.Base.GetSHA() {
					t.Errorf("pin lookup = %s/%s at %s, want %s/go.work at %s", repo, name, sha, Repository, initial.Base.GetSHA())
				}
				pinsRead.Store(true)
				return workspace, nil
			})
			if err != nil || !strings.Contains(outcome, tc.want) {
				t.Errorf("maintainUpgrade = %q, %v; want outcome containing %q and no error", outcome, err, tc.want)
			}
			if wrote.Load() != tc.wantWrite {
				t.Errorf("branch update requested = %t, want %t", wrote.Load(), tc.wantWrite)
			}
		})
	}
}

// Builds an owned, ready PR whose branch is behind main.
func maintenancePull(target string) *gh.PullRequest {
	sha := strings.Repeat("a", 40)
	repo := &gh.Repository{FullName: gh.Ptr(Repository)}
	return &gh.PullRequest{
		State: gh.Ptr("open"), User: &gh.User{Login: gh.Ptr(goUpgradeActor)},
		Head: &gh.PullRequestBranch{Repo: repo, Ref: gh.Ptr(goUpgradeBranchPrefix + target + "-" + sha), SHA: gh.Ptr(sha)},
		Base: &gh.PullRequestBranch{Repo: repo, Ref: gh.Ptr("main"), SHA: gh.Ptr(strings.Repeat("b", 40))},
		Body: gh.Ptr("<!-- depctl-go-toolchain:" + target + " -->"), MergeableState: gh.Ptr("behind"), Mergeable: gh.Ptr(true),
	}
}
