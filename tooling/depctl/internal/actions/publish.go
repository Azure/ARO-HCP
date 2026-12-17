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

package actions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/eligibility"
)

// Proposal records one publication attempt.
type Proposal struct {
	Number int    `json:"number,omitempty"`
	URL    string `json:"url,omitempty"`
	Head   string `json:"head,omitempty"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// Publish opens a ready PR or repairs its existing robot-owned branch.
func Publish(ctx context.Context, client *githublib.Client, repositoryName string, record *Record) error {
	if record.Status != "updated" {
		return nil
	}
	if client == nil {
		return errors.New("actions upgrade publication requires an injected writer client")
	}
	marker := actionsUpgradeMarkerLine(record.Family)
	summary, found := strings.CutSuffix(strings.TrimRight(record.Body, "\n"), "\n\n"+marker)
	if !found {
		return errors.New("prepared Actions upgrade body must end with its ownership marker")
	}
	body := (githublib.PRDescription{
		What:    summary,
		Why:     "Keeps editable workflow pins on the latest stable upstream release.",
		Testing: "depctl verifies the upstream release and validates the candidate patch before publication. The PR runs its normal CI checks.",
	}).Markdown() + "\n\n" + marker
	open, err := client.OpenPullRequests(ctx)
	if err != nil {
		return fmt.Errorf("read open Actions upgrade proposals: %w", err)
	}
	prefix := upgradeBranch + strings.ReplaceAll(record.Family, "/", "-") + "-"
	matches := slices.DeleteFunc(open, func(p githublib.PullRequest) bool {
		return !slices.Contains(strings.Split(p.Body, "\n"), marker) &&
			(p.HeadRepo != repositoryName || !strings.HasPrefix(p.HeadRef, prefix))
	})
	if len(matches) > 1 {
		record.Proposal = &Proposal{Status: "deferred", Reason: "multiple proposals match the Actions family"}
		return nil
	}
	git := repository.PublicationGit{Repo: &repository.Repo{Path: record.Candidate}, Remote: "https://github.com/" + repositoryName + ".git"}
	main, err := git.RemoteHead(ctx, "main")
	if err != nil {
		return err
	}
	if main != record.Base {
		record.Proposal = &Proposal{Status: "deferred", Reason: "main moved; rebuild against the new base"}
		return nil
	}
	if len(matches) == 1 {
		return refreshProposal(ctx, client, git, repositoryName, marker, prefix, record, matches[0])
	}
	old, err := git.RemoteHead(ctx, record.Branch)
	if err != nil {
		return err
	}
	head := record.Head
	if old != "" && old != head {
		if err := git.Fetch(ctx, record.Branch); err != nil {
			return err
		}
		matches, err := actionsSameCandidate(ctx, git, old, head)
		if err != nil {
			return err
		}
		if !matches {
			record.Proposal = &Proposal{Status: "deferred", Reason: "upgrade branch exists with another candidate"}
			return nil
		}
		head = old
	}
	if old == "" {
		if err := git.Push(ctx, record.Base, record.Branch, "", record.Head, false); err != nil {
			if errors.Is(err, repository.ErrPublicationBaseMoved) {
				record.Proposal = &Proposal{Status: "deferred", Reason: "main moved; rebuild against the new base"}
				return nil
			}
			if errors.Is(err, githublib.ErrIndeterminate) {
				record.Proposal = &Proposal{Status: "indeterminate"}
			}
			return err
		}
	}
	receipt, err := client.Publish(ctx, githublib.PublicationRequest{
		HeadRepository: repositoryName, HeadRef: record.Branch, ExpectedHead: head,
		BaseRef: "main", ExpectedBase: record.Base, Actor: eligibility.Robot,
		Marker: marker, Title: record.Title, Body: body, ExpectedFiles: record.Files, ReadyForReview: true,
		RecordWorkflowRun: true,
	})
	if err != nil {
		record.Proposal = &Proposal{Status: "indeterminate"}
		return fmt.Errorf("publish Actions upgrade proposal: %w", err)
	}
	if receipt.Outcome != "observed" || receipt.Number == 0 {
		record.Proposal = &Proposal{Status: "indeterminate"}
		return fmt.Errorf("actions upgrade proposal was not observed: %s", receipt.Outcome)
	}
	record.Proposal = &Proposal{Status: "published", Number: receipt.Number, URL: receipt.URL, Head: receipt.ObservedHead}
	return nil
}

// Checks that a fetched upgrade branch contains the same tree and parent as the candidate.
func actionsSameCandidate(ctx context.Context, git repository.PublicationGit, remote, head string) (bool, error) {
	if remote == head {
		return true, nil
	}
	identity, err := git.Run(ctx, nil, "show", "-s", "--no-notes", "--no-show-signature", "--format=%P %T", remote, head)
	if err != nil {
		return false, fmt.Errorf("compare Actions upgrade commits: %w", err)
	}
	parentsAndTrees := strings.Split(identity, "\n")
	return len(parentsAndTrees) == 2 && parentsAndTrees[0] == parentsAndTrees[1], nil
}
