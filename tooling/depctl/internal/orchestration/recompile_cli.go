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
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// RunGH executes the GitHub CLI with the caller's credentials and returns its stdout.
func RunGH(ctx context.Context, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, "gh", args...)
	var stderr strings.Builder
	command.Stderr = &stderr
	out, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("gh %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// ProposalCLI reads robot proposals through the GitHub CLI.
type ProposalCLI struct {
	Repository string
	Run        func(context.Context, ...string) ([]byte, error)
}

// OpenPullRequests lists open robot proposals in the configured repository.
func (c ProposalCLI) OpenPullRequests(ctx context.Context) ([]githublib.PullRequest, error) {
	out, err := c.Run(ctx, "pr", "list", "--repo", c.Repository, "--state", "open",
		"--author", "app/aro-hcp-robot", "--limit", "500", "--json", "number,headRefName,author")
	if err != nil {
		return nil, err
	}
	var listed []struct {
		Number  int    `json:"number"`
		HeadRef string `json:"headRefName"`
		Author  struct {
			Login string `json:"login"`
		} `json:"author"`
	}
	if err := json.Unmarshal(out, &listed); err != nil {
		return nil, fmt.Errorf("decode open proposals: %w", err)
	}
	proposals := make([]githublib.PullRequest, 0, len(listed))
	for _, item := range listed {
		proposals = append(proposals, githublib.PullRequest{Number: item.Number, HeadRef: item.HeadRef, Author: item.Author.Login})
	}
	return proposals, nil
}

// PullRequest reads one proposal with the identity fields the selection rules check.
func (c ProposalCLI) PullRequest(ctx context.Context, number int) (githublib.PullRequest, error) {
	if number <= 0 {
		return githublib.PullRequest{}, fmt.Errorf("pull request number must be positive")
	}
	out, err := c.Run(ctx, "api", fmt.Sprintf("repos/%s/pulls/%d", c.Repository, number))
	if err != nil {
		return githublib.PullRequest{}, err
	}
	var detail struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		Title  string `json:"title"`
		Draft  bool   `json:"draft"`
		Merged bool   `json:"merged"`
		User   struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
	}
	if err := json.Unmarshal(out, &detail); err != nil {
		return githublib.PullRequest{}, fmt.Errorf("decode proposal %d: %w", number, err)
	}
	if detail.Number != 0 && detail.Number != number {
		return githublib.PullRequest{}, errors.New("proposal response did not match the requested number")
	}
	return githublib.PullRequest{
		Number: number, Author: detail.User.Login, State: detail.State, Draft: detail.Draft, Merged: detail.Merged,
		Title: detail.Title, HeadRef: detail.Head.Ref, HeadSHA: detail.Head.SHA, HeadRepo: detail.Head.Repo.FullName,
		BaseRef: detail.Base.Ref, BaseRepo: detail.Base.Repo.FullName,
	}, nil
}
