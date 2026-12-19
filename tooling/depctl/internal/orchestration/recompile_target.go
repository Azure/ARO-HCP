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
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

const (
	// RecompileBranchPrefix starts every agentic workflow upgrade branch.
	RecompileBranchPrefix = "upgrade-agentic-workflows-"
	// RecompileTitle is the fixed title of the robot upgrade proposal.
	RecompileTitle = "chore(gh-aw): [auto] upgrade agentic workflows (AROSLSRE-2267)"
	// RecompileActor owns the upgrade proposal.
	RecompileActor = "aro-hcp-robot[bot]"
)

var recompileBranch = regexp.MustCompile(`^` + regexp.QuoteMeta(RecompileBranchPrefix) + `[A-Za-z0-9_-]+$`)

// RecompileTarget selects the proposal to refresh, or names the branch to create.
type RecompileTarget struct {
	Number   int    `json:"number,omitempty"`
	Branch   string `json:"branch"`
	Head     string `json:"head,omitempty"`
	Existing bool   `json:"existing"`
}

// ProposalSource reads open proposals without mutating them.
type ProposalSource interface {
	OpenPullRequests(ctx context.Context) ([]githublib.PullRequest, error)
	PullRequest(ctx context.Context, number int) (githublib.PullRequest, error)
}

// RecompileParams constrain the selection to one repository, base and run.
type RecompileParams struct {
	Repository string
	Base       string
	RunID      int64
	ExpectPR   int
}

// SelectRecompileTarget rejects ambiguous or unrelated proposals instead of choosing one.
func SelectRecompileTarget(ctx context.Context, source ProposalSource, params RecompileParams) (RecompileTarget, error) {
	open, err := source.OpenPullRequests(ctx)
	if err != nil {
		return RecompileTarget{}, fmt.Errorf("list open agentic workflow proposals: %w", err)
	}
	var matches []githublib.PullRequest
	for _, proposal := range open {
		if isRecompileAuthor(proposal.Author) && recompileBranch.MatchString(proposal.HeadRef) {
			matches = append(matches, proposal)
		}
	}
	if params.ExpectPR != 0 {
		if len(matches) != 1 || matches[0].Number != params.ExpectPR {
			return RecompileTarget{}, fmt.Errorf("agentic workflow proposal #%d is no longer the unique open target", params.ExpectPR)
		}
	}
	if len(matches) > 1 {
		return RecompileTarget{}, errors.New("more than one open agentic workflow proposal matches; refusing to choose a branch")
	}
	if len(matches) == 0 {
		if params.RunID <= 0 {
			return RecompileTarget{}, errors.New("--run-id is required to name a new proposal branch")
		}
		return RecompileTarget{Branch: RecompileBranchPrefix + strconv.FormatInt(params.RunID, 10)}, nil
	}
	proposal, err := source.PullRequest(ctx, matches[0].Number)
	if err != nil {
		return RecompileTarget{}, fmt.Errorf("read agentic workflow proposal #%d: %w", matches[0].Number, err)
	}
	if err := verifyRecompileProposal(proposal, matches[0], params); err != nil {
		return RecompileTarget{}, err
	}
	return RecompileTarget{Number: proposal.Number, Branch: proposal.HeadRef, Head: proposal.HeadSHA, Existing: true}, nil
}

// Accepts the app author form the listing reports and the bot login the API reports.
func isRecompileAuthor(login string) bool {
	return login == RecompileActor || login == "app/aro-hcp-robot"
}

// Requires the listed proposal to be the same robot proposal the listing reported.
func verifyRecompileProposal(proposal, listed githublib.PullRequest, params RecompileParams) error {
	switch {
	case proposal.Number != listed.Number:
		return fmt.Errorf("agentic workflow proposal changed identity: #%d became #%d", listed.Number, proposal.Number)
	case proposal.State != "open" || proposal.Merged:
		return errors.New("agentic workflow proposal is no longer open")
	case proposal.Title != RecompileTitle:
		return errors.New("agentic workflow proposal title does not match")
	case proposal.Author != RecompileActor:
		return errors.New("agentic workflow proposal is not owned by the robot identity")
	case proposal.HeadRepo != params.Repository:
		return errors.New("agentic workflow proposal head repository does not match")
	case proposal.BaseRepo != "" && proposal.BaseRepo != params.Repository:
		return errors.New("agentic workflow proposal base repository does not match")
	case proposal.HeadRef != listed.HeadRef || !recompileBranch.MatchString(proposal.HeadRef):
		return errors.New("agentic workflow proposal branch does not match")
	case proposal.BaseRef != params.Base:
		return fmt.Errorf("agentic workflow proposal base is %q, want %q", proposal.BaseRef, params.Base)
	case !repository.IsCommit(proposal.HeadSHA):
		return fmt.Errorf("agentic workflow proposal #%d must have a full head SHA", proposal.Number)
	}
	return nil
}
