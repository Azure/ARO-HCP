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

package orchestration

import (
	"context"
	"strings"
	"testing"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

type recompileSource struct {
	open    []githublib.PullRequest
	details map[int]githublib.PullRequest
	err     error
}

func (s recompileSource) OpenPullRequests(context.Context) ([]githublib.PullRequest, error) {
	return s.open, s.err
}

func (s recompileSource) PullRequest(_ context.Context, number int) (githublib.PullRequest, error) {
	proposal, ok := s.details[number]
	if !ok {
		return githublib.PullRequest{}, s.err
	}
	return proposal, s.err
}

func TestSelectRecompileTarget(t *testing.T) {
	const (
		repository = "Azure/ARO-HCP"
		branch     = RecompileBranchPrefix + "1971"
		head       = "c35393777e5604a63721d09512263b1383301d4f"
	)
	proposal := func(changes ...func(*githublib.PullRequest)) githublib.PullRequest {
		value := githublib.PullRequest{
			Number: 7184, Author: RecompileActor, State: "open", Title: RecompileTitle,
			HeadRef: branch, HeadSHA: head, HeadRepo: repository, BaseRef: "main", BaseRepo: repository,
		}
		for _, change := range changes {
			change(&value)
		}
		return value
	}
	listed := func(changes ...func(*githublib.PullRequest)) githublib.PullRequest {
		value := githublib.PullRequest{Number: 7184, Author: "app/aro-hcp-robot", HeadRef: branch}
		for _, change := range changes {
			change(&value)
		}
		return value
	}
	exist := RecompileTarget{Number: 7184, Branch: branch, Head: head, Existing: true}
	fresh := RecompileTarget{Branch: branch}
	for _, test := range []struct {
		name    string
		source  recompileSource
		params  RecompileParams
		want    RecompileTarget
		wantErr string
	}{
		{
			name:   "reuse the only robot proposal",
			source: recompileSource{open: []githublib.PullRequest{listed()}, details: map[int]githublib.PullRequest{7184: proposal()}},
			want:   exist,
		},
		{
			name:    "reject an abbreviated proposal head",
			source:  recompileSource{open: []githublib.PullRequest{listed()}, details: map[int]githublib.PullRequest{7184: proposal(func(p *githublib.PullRequest) { p.HeadSHA = head[:7] })}},
			wantErr: "must have a full head SHA",
		},
		{
			name:   "create a branch when nothing is open",
			source: recompileSource{details: map[int]githublib.PullRequest{}},
			want:   fresh,
		},
		{
			name: "ignore another author and an unrelated branch",
			source: recompileSource{
				open: []githublib.PullRequest{
					listed(func(p *githublib.PullRequest) { p.Author = "someone-else" }),
					listed(func(p *githublib.PullRequest) { p.HeadRef = "fix-something" }),
				},
			},
			want: fresh,
		},
		{
			name:    "reject two matching proposals",
			source:  recompileSource{open: []githublib.PullRequest{listed(), listed(func(p *githublib.PullRequest) { p.Number = 7183 })}},
			wantErr: "more than one",
		},
		{
			name:    "reject a different proposal than the expected one",
			source:  recompileSource{open: []githublib.PullRequest{listed()}},
			params:  RecompileParams{ExpectPR: 7185},
			wantErr: "no longer the unique open target",
		},
		{
			name:    "reject creating a branch when the expected proposal is missing",
			source:  recompileSource{},
			params:  RecompileParams{ExpectPR: 7184},
			wantErr: "no longer the unique open target",
		},
		{
			name:    "reject a fork proposal",
			source:  recompileSource{open: []githublib.PullRequest{listed()}, details: map[int]githublib.PullRequest{7184: proposal(func(p *githublib.PullRequest) { p.HeadRepo = "someone-else/ARO-HCP" })}},
			wantErr: "head repository does not match",
		},
		{
			name:    "reject a retitled proposal",
			source:  recompileSource{open: []githublib.PullRequest{listed()}, details: map[int]githublib.PullRequest{7184: proposal(func(p *githublib.PullRequest) { p.Title = "chore: something else" })}},
			wantErr: "title does not match",
		},
		{
			name:    "reject a proposal for another base",
			source:  recompileSource{open: []githublib.PullRequest{listed()}, details: map[int]githublib.PullRequest{7184: proposal(func(p *githublib.PullRequest) { p.BaseRef = "release" })}},
			wantErr: "base is",
		},
		{
			name: "reject a closed proposal",
			source: recompileSource{
				open:    []githublib.PullRequest{listed()},
				details: map[int]githublib.PullRequest{7184: proposal(func(p *githublib.PullRequest) { p.State = "closed" })},
			},
			wantErr: "no longer open",
		},
		{
			name: "reject a proposal that changed identity",
			source: recompileSource{
				open:    []githublib.PullRequest{listed()},
				details: map[int]githublib.PullRequest{7184: proposal(func(p *githublib.PullRequest) { p.Number = 7183 })},
			},
			wantErr: "changed identity",
		},
		{
			name:    "propagate a listing failure",
			source:  recompileSource{err: context.DeadlineExceeded},
			wantErr: "list open agentic workflow proposals",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.params.Repository, test.params.Base = repository, "main"
			if test.params.RunID == 0 {
				test.params.RunID = 1971
			}
			got, err := SelectRecompileTarget(context.Background(), test.source, test.params)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("want error containing %q, got %v", test.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("got %+v, want %+v", got, test.want)
			}
		})
	}
}
