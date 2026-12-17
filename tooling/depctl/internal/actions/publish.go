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

// Publish opens a ready PR for one prepared Actions upgrade.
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
	open, err := client.OpenProposals(ctx, eligibility.Robot, marker, "")
	if err != nil {
		return fmt.Errorf("read open Actions upgrade proposals: %w", err)
	}
	if len(open) != 0 {
		record.Proposal = &Proposal{Status: "deferred", Reason: "an upgrade proposal for this family is already open", Number: open[0]}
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
