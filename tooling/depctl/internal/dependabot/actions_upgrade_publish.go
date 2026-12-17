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

package dependabot

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// ActionsUpgradeProposal records one publication attempt.
type ActionsUpgradeProposal struct {
	Number int    `json:"number,omitempty"`
	URL    string `json:"url,omitempty"`
	Head   string `json:"head,omitempty"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// PublishActionsUpgrade publishes one prepared family upgrade through the shared proposal library.
func PublishActionsUpgrade(ctx context.Context, publisher *NativePublisher, record *ActionsUpgradeRecord) error {
	if record.Status != "updated" {
		return nil
	}
	if publisher == nil || publisher.writer == nil || publisher.shared == nil {
		return errors.New("actions upgrade publication requires an injected writer client")
	}
	marker := actionsUpgradeMarkerLine(record.Family)
	open, err := publisher.shared.OpenProposals(ctx, nativePublicationRobot, marker, "")
	if err != nil {
		return fmt.Errorf("read open Actions upgrade proposals: %w", err)
	}
	if len(open) != 0 {
		record.Proposal = &ActionsUpgradeProposal{Status: "deferred", Reason: "an upgrade proposal for this family is already open", Number: open[0]}
		return nil
	}
	git := nativePublicationGit{repo: &repository.Repo{Path: record.Candidate}, remote: "https://github.com/" + publisher.repository + ".git"}
	main, err := git.remoteHead(ctx, "main")
	if err != nil {
		return err
	}
	if main != record.Base {
		record.Proposal = &ActionsUpgradeProposal{Status: "deferred", Reason: "main moved; rebuild against the new base"}
		return nil
	}
	old, err := git.remoteHead(ctx, record.Branch)
	if err != nil {
		return err
	}
	head := record.Head
	if old != "" && old != head {
		if err := git.fetch(ctx, record.Branch); err != nil {
			return err
		}
		matches, err := actionsSameCandidate(ctx, git, old, head)
		if err != nil {
			return err
		}
		if !matches {
			record.Proposal = &ActionsUpgradeProposal{Status: "deferred", Reason: "upgrade branch exists with another candidate"}
			return nil
		}
		head = old
	}
	if old == "" {
		if err := git.publish(ctx, record.Base, record.Branch, "", record.Head, false); err != nil {
			if errors.Is(err, errNativePublicationBaseMoved) {
				record.Proposal = &ActionsUpgradeProposal{Status: "deferred", Reason: "main moved; rebuild against the new base"}
				return nil
			}
			if errors.Is(err, githublib.ErrIndeterminate) {
				record.Proposal = &ActionsUpgradeProposal{Status: "indeterminate"}
			}
			return err
		}
	}
	receipt, err := publisher.shared.Publish(ctx, githublib.PublicationRequest{
		HeadRepository: publisher.repository, HeadRef: record.Branch, ExpectedHead: head,
		BaseRef: "main", ExpectedBase: record.Base, Actor: nativePublicationRobot,
		Marker: marker, Title: record.Title, Body: record.Body, ExpectedFiles: record.Files, ReadyForReview: true,
	})
	if err != nil {
		record.Proposal = &ActionsUpgradeProposal{Status: "indeterminate"}
		return fmt.Errorf("publish Actions upgrade proposal: %w", err)
	}
	if receipt.Outcome != "observed" || receipt.Number == 0 {
		record.Proposal = &ActionsUpgradeProposal{Status: "indeterminate"}
		return fmt.Errorf("actions upgrade proposal was not observed: %s", receipt.Outcome)
	}
	record.Proposal = &ActionsUpgradeProposal{Status: "published", Number: receipt.Number, URL: receipt.URL, Head: receipt.ObservedHead}
	return nil
}

// Checks that a fetched upgrade branch contains the same tree and parent as the candidate.
func actionsSameCandidate(ctx context.Context, git nativePublicationGit, remote, head string) (bool, error) {
	if remote == head {
		return true, nil
	}
	identity, err := git.run(ctx, nil, "show", "-s", "--no-notes", "--no-show-signature", "--format=%P %T", remote, head)
	if err != nil {
		return false, fmt.Errorf("compare Actions upgrade commits: %w", err)
	}
	parentsAndTrees := strings.Split(identity, "\n")
	return len(parentsAndTrees) == 2 && parentsAndTrees[0] == parentsAndTrees[1], nil
}
