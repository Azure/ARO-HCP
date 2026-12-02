// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package toolchain

import (
	"strings"
	"testing"

	gh "github.com/google/go-github/v69/github"
)

func TestBranchUpdateTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*gh.PullRequest)
		want   string
	}{
		{name: "owned behind PR", want: "1.26.11"},
		{name: "current", change: func(p *gh.PullRequest) { p.MergeableState = gh.Ptr("clean") }},
		{name: "conflicting", change: func(p *gh.PullRequest) { p.Mergeable = gh.Ptr(false) }},
		{name: "unconfirmed mergeability", change: func(p *gh.PullRequest) { p.Mergeable = nil }},
		{name: "approved head", change: func(p *gh.PullRequest) { p.Labels = []*gh.Label{{Name: gh.Ptr("lgtm")}} }},
		{name: "human PR", change: func(p *gh.PullRequest) { p.User.Login = gh.Ptr("human") }},
		{name: "wrong marker", change: func(p *gh.PullRequest) { p.Body = gh.Ptr("<!-- depctl-go-toolchain:1.26.12 -->") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sha := strings.Repeat("a", 40)
			repo := &gh.Repository{FullName: gh.Ptr(Repository)}
			pull := &gh.PullRequest{
				State: gh.Ptr("open"), User: &gh.User{Login: gh.Ptr(goUpgradeActor)},
				Head: &gh.PullRequestBranch{Repo: repo, Ref: gh.Ptr(goUpgradeBranchPrefix + "1.26.11-" + sha), SHA: gh.Ptr(sha)},
				Base: &gh.PullRequestBranch{Repo: repo, Ref: gh.Ptr("main"), SHA: gh.Ptr(strings.Repeat("b", 40))},
				Body: gh.Ptr("<!-- depctl-go-toolchain:1.26.11 -->"), MergeableState: gh.Ptr("behind"), Mergeable: gh.Ptr(true),
			}
			if tc.change != nil {
				tc.change(pull)
			}
			if got, reason := branchUpdateTarget(pull); got != tc.want || (reason != "") != (tc.want == "") {
				t.Fatalf("target = %q, reason = %q; want target %q", got, reason, tc.want)
			}
		})
	}
}
