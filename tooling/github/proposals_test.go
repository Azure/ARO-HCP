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

package github

import (
	"context"
	"net/http"
	"strings"
	"testing"

	gh "github.com/google/go-github/v69/github"
)

// proposalPull builds one open pull request served by the inventory.
func proposalPull(number int, author, head, body string) *gh.PullRequest {
	return &gh.PullRequest{
		Number: gh.Ptr(number), User: &gh.User{Login: gh.Ptr(author)},
		State: gh.Ptr("open"), Draft: gh.Ptr(true), Title: gh.Ptr("title"), Body: gh.Ptr(body), Labels: []*gh.Label{{Name: gh.Ptr("area/tooling")}},
		Head: &gh.PullRequestBranch{
			Ref: gh.Ptr(head), SHA: gh.Ptr(testHead),
			Repo: &gh.Repository{FullName: gh.Ptr("owner/repo")},
		},
		Base: &gh.PullRequestBranch{
			Ref:  gh.Ptr("main"),
			Repo: &gh.Repository{FullName: gh.Ptr("owner/repo")},
		},
	}
}

// proposalClient serves one inventory page.
func proposalClient(t *testing.T, pulls ...*gh.PullRequest) *Client {
	t.Helper()
	return testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || !strings.HasPrefix(r.URL.Path, "/repos/owner/repo/pulls") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		respond(t, w, pulls)
	})
}

func TestOpenProposalsSelectsOnlyOwnedProposals(t *testing.T) {
	client := proposalClient(t,
		proposalPull(9003, "robot", "bot/test-priorities-2", "body\n<!-- owned -->"),
		proposalPull(9001, "robot", "bot/test-priorities-1", "body"),
		proposalPull(9002, "someone", "bot/test-priorities-3", "body\n<!-- owned -->"),
		proposalPull(9004, "robot", "unrelated", "body"),
	)
	numbers, err := client.OpenProposals(context.Background(), "robot", "<!-- owned -->", "bot/test-priorities-")
	if err != nil {
		t.Fatal(err)
	}
	want := []int{9001, 9003}
	if len(numbers) != len(want) || numbers[0] != want[0] || numbers[1] != want[1] {
		t.Fatalf("numbers = %v, want %v", numbers, want)
	}
}

func TestOpenProposalsIgnoresHumanAndOtherAutomationPRs(t *testing.T) {
	const actor = "aro-hcp-robot[bot]"
	const prefix = "automated-go-toolchain-"
	client := proposalClient(t,
		proposalPull(8282, "contributor", "feat/writtenby", "Adds a module to go.work."),
		proposalPull(8283, "contributor", prefix+"lookalike", "Human Go upgrade."),
		proposalPull(8284, actor, "automated-tool-version-update", "Updates another tool."),
		proposalPull(8285, actor, prefix+"1.26.11-"+testHead, "Updates Go."),
	)
	numbers, err := client.OpenProposals(t.Context(), actor, "", prefix)
	if err != nil || len(numbers) != 1 || numbers[0] != 8285 {
		t.Fatalf("automated Go proposals = %v, %v; want [8285]", numbers, err)
	}
}

func TestOpenProposalsRejectsAnEmptySelector(t *testing.T) {
	client := proposalClient(t)
	for _, tc := range []struct {
		name         string
		actor        string
		marker       string
		branchPrefix string
	}{
		{name: "no actor", marker: "<!-- owned -->"},
		{name: "no selector", actor: "robot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := client.OpenProposals(context.Background(), tc.actor, tc.marker, tc.branchPrefix); err == nil {
				t.Fatal("an empty selector was accepted")
			}
		})
	}
}

func TestBaseContainsComparesCommitAgainstBase(t *testing.T) {
	const commit, base = "1111111111111111111111111111111111111111", "main"
	for _, tc := range []struct {
		name    string
		status  string
		wantErr bool
	}{
		{name: "base ahead of the commit", status: "ahead"},
		{name: "identical", status: "identical"},
		{name: "commit ahead of base", status: "behind", wantErr: true},
		{name: "diverged", status: "diverged", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || !strings.HasPrefix(r.URL.Path, "/repos/owner/repo/compare/") {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if !strings.HasSuffix(r.URL.Path, "/"+commit+"..."+base) {
					t.Errorf("comparison path = %s, want %s...%s", r.URL.Path, commit, base)
				}
				respond(t, w, &gh.CommitsComparison{Status: gh.Ptr(tc.status)})
			})
			err := client.BaseContains(context.Background(), base, commit)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), tc.status) {
					t.Fatalf("err = %v, want a %s rejection", err, tc.status)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestOpenPullRequestsRejectsDuplicateNumbers(t *testing.T) {
	duplicate := proposalPull(9001, "robot", "bot/test-priorities-1", "body")
	second := proposalPull(9001, "someone", "unrelated", "body")
	client := proposalClient(t, duplicate, second)
	if _, err := client.OpenPullRequests(context.Background()); err == nil || !strings.Contains(err.Error(), "duplicate pull request number") {
		t.Fatalf("err = %v, want a duplicate rejection", err)
	}
	if _, err := client.OpenProposals(context.Background(), "robot", "<!-- owned -->", "bot/test-priorities-"); err == nil {
		t.Fatal("the gate accepted a duplicated inventory")
	}
}

// TestOpenPullRequestsCarriesLabels covers label evidence for hold decisions.
func TestOpenPullRequestsCarriesLabels(t *testing.T) {
	held := proposalPull(9010, "robot", "bot/test-priorities-1", "body")
	held.Labels = []*gh.Label{{Name: gh.Ptr("do-not-merge/hold")}}
	open, err := proposalClient(t, held).OpenPullRequests(context.Background())
	if err != nil {
		t.Fatalf("OpenPullRequests returned an error: %v", err)
	}
	if len(open) != 1 || len(open[0].Labels) != 1 || open[0].Labels[0] != "do-not-merge/hold" {
		t.Fatalf("labels = %+v", open)
	}
}
