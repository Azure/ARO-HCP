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
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"time"

	gh "github.com/google/go-github/v69/github"
)

// PublicationRequest describes a caller-prepared, already-pushed branch. Publish never changes Git refs.
// HeadRepository is the exact source repository, including a fork when publishing across repositories.
// ExpectedBase is the required base branch tip unless AllowBaseAdvance is set.
// Marker must be an exact standalone HTML comment owned by the caller, not a substring of another marker.
// Existing proposals retain their readiness; new proposals default to drafts.
type PublicationRequest struct {
	// ExpectedNumber restricts publication to this exact open owned proposal; zero permits creation.
	ExpectedNumber int
	// ExpectedTitle and ExpectedBody bind a numbered update to the authorized PR text.
	ExpectedTitle  string
	ExpectedBody   string
	HeadRepository string
	HeadRef        string
	ExpectedHead   string
	BaseRef        string
	ExpectedBase   string
	// AllowBaseAdvance accepts a target tip that still contains ExpectedBase.
	AllowBaseAdvance bool
	Actor            string
	Marker           string
	// ValidateCreateBase optionally checks the immutable base SHA just before each create attempt.
	// It is not used for updates or to verify a proposal that already exists.
	ValidateCreateBase func(context.Context, string) error
	// PreviousMarker authorizes the exact prior marker during an ownership-preserving update only.
	// Post-write verification always requires Marker and the new exact body.
	PreviousMarker string
	Title          string
	Body           string
	ExpectedFiles  []string
	// ReadyForReview explicitly opts new PRs into the caller's ready-publication policy.
	// It never changes an existing proposal's readiness.
	ReadyForReview bool
	// RecordWorkflowRun adds the creation run footer and preserves it on updates.
	RecordWorkflowRun bool
	// ReplaceExisting permits a rebuilt stale proposal whose changed paths differ
	// from the old PR head. The new paths are still verified after publication.
	ReplaceExisting bool
}

// HasMarker matches an exact marker line, avoiding substring ownership claims.
func hasMarker(body, marker string) bool {
	for _, line := range strings.Split(body, "\n") {
		if line == marker {
			return true
		}
	}
	return false
}

// BranchHead reads one branch tip without modifying it.
func (c *Client) branchHead(ctx context.Context, repository, ref string) (string, error) {
	parts := strings.Split(repository, "/")
	v, _, err := c.api.Repositories.GetBranch(ctx, parts[0], parts[1], ref, 1)
	if err != nil {
		return "", err
	}
	if !shaPattern.MatchString(v.GetCommit().GetSHA()) {
		return "", ErrEvidenceIncomplete
	}
	return v.GetCommit().GetSHA(), nil
}

// postPushReadDelay is the wait between expected-proposal reads after a branch
// push, and postPushReadAttempts bounds how often the lagging view is reread.
const (
	postPushReadDelay    = 500 * time.Millisecond
	postPushReadAttempts = 3
)

// PublicationHeads checks the exact source tip and returns the base tip after checking its history.
func (c *Client) publicationHeads(ctx context.Context, r PublicationRequest) (string, error) {
	head, err := c.branchHead(ctx, r.HeadRepository, r.HeadRef)
	if err != nil {
		return "", err
	}
	if head != r.ExpectedHead {
		return "", ErrConflict
	}
	base, err := c.branchHead(ctx, c.owner+"/"+c.repo, r.BaseRef)
	if err != nil {
		return "", err
	}
	if base == r.ExpectedBase {
		return base, nil
	}
	if !r.AllowBaseAdvance {
		return "", ErrPublicationBaseMoved
	}
	if err := c.BaseContains(ctx, base, r.ExpectedBase); err != nil {
		return "", fmt.Errorf("check publication base ancestry: %w", err)
	}
	return base, nil
}

// OwnedPulls inventories all open proposals before selecting an exact owned identity.
// After a push, the list may briefly show only the previous head; reread the expected proposal before concluding a conflict.
func (c *Client) ownedPulls(ctx context.Context, r PublicationRequest) ([]PullRequest, error) {
	open, err := c.OpenPullRequests(ctx)
	if err != nil {
		return nil, err
	}
	var owned []PullRequest
	for _, p := range open {
		sameBranch := p.HeadRepo == r.HeadRepository && p.HeadRef == r.HeadRef
		sameMarker := hasMarker(p.Body, r.Marker) || r.PreviousMarker != "" && hasMarker(p.Body, r.PreviousMarker)
		if !sameBranch && !sameMarker {
			continue
		}
		if !sameBranch || !sameMarker {
			return nil, fmt.Errorf("proposal branch and ownership marker disagree: %w", ErrConflict)
		}
		if r.ExpectedNumber > 0 && p.Number == r.ExpectedNumber && p.HeadSHA != r.ExpectedHead {
			expected, err := c.rereadExpected(ctx, r)
			if err != nil {
				return nil, err
			}
			owned = append(owned, expected)
			continue
		}
		if err := c.publicationIdentity(p, r); err != nil {
			return nil, err
		}
		owned = append(owned, p)
	}
	if len(owned) > 1 {
		return nil, fmt.Errorf("multiple owned proposals: %w", ErrConflict)
	}
	if r.ExpectedNumber > 0 && (len(owned) != 1 || owned[0].Number != r.ExpectedNumber) {
		return nil, fmt.Errorf("expected open owned proposal is absent: %w", ErrConflict)
	}
	return owned, nil
}

// rereadExpected re-reads the expected proposal until the API serves the pushed
// head, so a lagging post-push view does not fail publication. Unrelated
// callers keep failing immediately through boundPull.
func (c *Client) rereadExpected(ctx context.Context, r PublicationRequest) (PullRequest, error) {
	var expected PullRequest
	for attempt := 1; ; attempt++ {
		pull, err := c.boundPull(ctx, r.ExpectedNumber, r.ExpectedHead)
		if err == nil {
			if err := c.publicationIdentity(pull, r); err != nil {
				return pull, err
			}
			return pull, nil
		}
		expected = pull
		if !errors.Is(err, ErrConflict) || attempt == postPushReadAttempts {
			return expected, err
		}
		timer := time.NewTimer(postPushReadDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return expected, ctx.Err()
		case <-timer.C:
		}
	}
}

// OpenPullRequests reads the complete open pull request inventory, rejecting
// pages that could hide an entry or describe a foreign target.
func (c *Client) OpenPullRequests(ctx context.Context) ([]PullRequest, error) {
	records, err := paginate(func(o *gh.ListOptions) ([]json.RawMessage, *gh.Response, error) {
		path := fmt.Sprintf("repos/%s/%s/pulls?state=open&per_page=%d&page=%d", c.owner, c.repo, o.PerPage, o.Page)
		req, err := c.api.NewRequest("GET", path, nil)
		if err != nil {
			return nil, nil, err
		}
		var page []json.RawMessage
		response, err := c.api.Do(ctx, req, &page)
		return page, response, err
	})
	if err != nil {
		return nil, err
	}
	open := make([]PullRequest, 0, len(records))
	seen := map[int]bool{}
	for _, raw := range records {
		v, err := decodePull(raw)
		if err != nil {
			return nil, fmt.Errorf("list open pull requests: %w", err)
		}
		p, err := pullIdentity(v)
		if err != nil {
			return nil, fmt.Errorf("list open pull requests: %w", err)
		}
		if v.Labels == nil {
			return nil, fmt.Errorf("list open pull requests: missing labels: %w", ErrEvidenceIncomplete)
		}
		for _, label := range v.Labels {
			if label == nil || label.GetName() == "" {
				return nil, fmt.Errorf("list open pull requests: missing label name: %w", ErrEvidenceIncomplete)
			}
			p.Labels = append(p.Labels, label.GetName())
		}
		if p.BaseRepo != c.owner+"/"+c.repo || p.State != "open" {
			return nil, fmt.Errorf("open pull request inventory contains a foreign target or state: %w", ErrEvidenceIncomplete)
		}
		// A duplicate number means the inventory cannot be trusted to describe a
		// pull request once, so every consumer rejects it rather than deduplicating.
		if seen[p.Number] {
			return nil, fmt.Errorf("duplicate pull request number in inventory: %w", ErrEvidenceIncomplete)
		}
		seen[p.Number] = true
		open = append(open, p)
	}
	return open, nil
}

// OpenProposals reports the numbers of open pull requests authored by actor that
// carry marker or whose head branch starts with branchPrefix. A run uses it to
// stop before doing expensive work while its own proposal is still pending.
func (c *Client) OpenProposals(ctx context.Context, actor, marker, branchPrefix string) ([]int, error) {
	if actor == "" || (marker == "" && branchPrefix == "") {
		return nil, fmt.Errorf("proposal inventory requires an actor and a marker or a branch prefix")
	}
	open, err := c.OpenPullRequests(ctx)
	if err != nil {
		return nil, err
	}
	numbers := make([]int, 0, len(open))
	for _, p := range open {
		if p.Author != actor {
			continue
		}
		if marker != "" && hasMarker(p.Body, marker) {
			numbers = append(numbers, p.Number)
			continue
		}
		if branchPrefix != "" && strings.HasPrefix(p.HeadRef, branchPrefix) {
			numbers = append(numbers, p.Number)
		}
	}
	sort.Ints(numbers)
	return numbers, nil
}

// PublicationIdentity checks the exact owner, source, target, and head of a selected proposal.
func (c *Client) publicationIdentity(p PullRequest, r PublicationRequest) error {
	if p.Author != r.Actor {
		return fmt.Errorf("proposal author differs: %w", ErrConflict)
	}
	if p.HeadRepo != r.HeadRepository || p.HeadRef != r.HeadRef || p.HeadSHA != r.ExpectedHead {
		return fmt.Errorf("proposal source branch differs: %w", ErrConflict)
	}
	if p.BaseRepo != c.owner+"/"+c.repo || p.BaseRef != r.BaseRef || p.State != "open" || p.Merged {
		return fmt.Errorf("proposal target or open state differs: %w", ErrConflict)
	}
	if !hasMarker(p.Body, r.Marker) && (r.PreviousMarker == "" || !hasMarker(p.Body, r.PreviousMarker)) {
		return fmt.Errorf("proposal ownership marker differs: %w", ErrConflict)
	}
	return nil
}

// ValidatePublication checks caller-owned branch, content, and file expectations before API access.
func (c *Client) validatePublication(r PublicationRequest) error {
	if r.ExpectedNumber < 0 {
		return fmt.Errorf("publication expected number must be nonnegative")
	}
	if r.ExpectedNumber > 0 && strings.TrimSpace(r.ExpectedTitle) == "" {
		return fmt.Errorf("publication expected title is required for a numbered update")
	}
	if !repositoryPattern.MatchString(r.HeadRepository) || r.HeadRef == "" || r.BaseRef == "" {
		return fmt.Errorf("publication requires source repository and source and target refs")
	}
	if r.HeadRepository == c.owner+"/"+c.repo && r.HeadRef == r.BaseRef {
		return fmt.Errorf("publication source and target branches must differ")
	}
	if !shaPattern.MatchString(r.ExpectedHead) || !shaPattern.MatchString(r.ExpectedBase) {
		return fmt.Errorf("publication requires full source and target SHAs")
	}
	if r.Actor == "" || strings.TrimSpace(r.Title) == "" {
		return fmt.Errorf("publication requires actor and title")
	}
	markers := []string{r.Marker}
	if r.PreviousMarker != "" {
		markers = append(markers, r.PreviousMarker)
	}
	for _, marker := range markers {
		if !strings.HasPrefix(marker, "<!-- ") || !strings.HasSuffix(marker, " -->") || strings.ContainsAny(marker, "\r\n") || strings.Count(marker, "<!--") != 1 || strings.Count(marker, "-->") != 1 {
			return fmt.Errorf("publication marker must be one standalone HTML comment")
		}
	}
	if !hasMarker(r.Body, r.Marker) {
		return fmt.Errorf("publication body must contain its exact marker")
	}
	if len(r.ExpectedFiles) == 0 {
		return fmt.Errorf("publication requires expected files")
	}
	if len(r.ExpectedFiles) >= MaxPublicationFiles {
		return fmt.Errorf("publication expected files reach the incomplete evidence limit: %w", ErrEvidenceIncomplete)
	}
	paths := make(map[string]bool, len(r.ExpectedFiles))
	for _, path := range r.ExpectedFiles {
		if path == "" || paths[path] {
			return fmt.Errorf("publication expected files contain an empty or duplicate path")
		}
		paths[path] = true
	}
	return nil
}

// PullRequestFiles lists the changed paths on a specified open proposal head.
func (c *Client) PullRequestFiles(ctx context.Context, number int, head string) ([]string, error) {
	if _, err := c.boundPull(ctx, number, head); err != nil {
		return nil, err
	}
	files, err := c.changedPaths(ctx, number)
	if err != nil {
		return nil, fmt.Errorf("list paths for pull request %d: %w", number, err)
	}
	if _, err := c.boundPull(ctx, number, head); err != nil {
		return nil, err
	}
	return files, nil
}

// changedPaths reads the full changed-file list and rejects incomplete evidence.
func (c *Client) changedPaths(ctx context.Context, number int) ([]string, error) {
	files, err := paginate(func(o *gh.ListOptions) ([]*gh.CommitFile, *gh.Response, error) {
		return c.api.PullRequests.ListFiles(ctx, c.owner, c.repo, number, o)
	})
	if err != nil {
		return nil, err
	}
	// GitHub caps this endpoint at 3000 files, so reaching that bound is not complete evidence.
	if len(files) >= MaxPublicationFiles {
		return nil, ErrEvidenceIncomplete
	}
	paths := make([]string, 0, len(files))
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		if f == nil || f.GetFilename() == "" || seen[f.GetFilename()] {
			return nil, ErrEvidenceIncomplete
		}
		seen[f.GetFilename()] = true
		paths = append(paths, f.GetFilename())
	}
	return paths, nil
}

// VerifyFiles compares every paginated PR file with the caller's exact expected path set.
func (c *Client) verifyFiles(ctx context.Context, number int, expected []string) error {
	files, err := c.changedPaths(ctx, number)
	if err != nil {
		return err
	}
	want := make(map[string]bool, len(expected))
	for _, path := range expected {
		if path == "" || want[path] {
			return fmt.Errorf("invalid expected files")
		}
		want[path] = true
	}
	for _, file := range files {
		if !want[file] {
			return ErrConflict
		}
	}
	if len(files) != len(want) {
		return ErrConflict
	}
	return nil
}

// Publish finds, creates or updates exactly one owned proposal and verifies all remote evidence.
// Only transient create errors are retried, after checking for an existing proposal and rechecking refs.
// Concurrent publishers require external serialization.
// GitHub cannot atomically condition PR writes on the branch tips or current text.
func (c *Client) Publish(ctx context.Context, r PublicationRequest) (Receipt, error) {
	receipt := Receipt{RequestedHead: r.ExpectedHead, Outcome: "not-applicable"}
	if err := c.validatePublication(r); err != nil {
		return receipt, err
	}
	actor, err := c.Actor(ctx)
	if err != nil {
		return receipt, err
	}
	if actor != r.Actor {
		return receipt, ErrConflict
	}
	receipt.Author = actor
	if _, err := c.publicationHeads(ctx, r); err != nil {
		return receipt, err
	}
	owned, err := c.ownedPulls(ctx, r)
	if err != nil {
		return receipt, err
	}
	var prior *PullRequest
	if len(owned) == 1 {
		prior = &owned[0]
		receipt.Number = prior.Number
		if r.ExpectedNumber > 0 && (prior.Title != r.ExpectedTitle || prior.Body != r.ExpectedBody) {
			return receipt, fmt.Errorf("proposal title or body differs from authorization: %w", ErrConflict)
		}
		if !r.ReplaceExisting {
			if err = c.verifyFiles(ctx, prior.Number, r.ExpectedFiles); err != nil {
				return receipt, err
			}
		}
	}
	base, err := c.publicationHeads(ctx, r)
	if err != nil {
		return receipt, err
	}
	if prior == nil && r.ValidateCreateBase != nil {
		if err := r.ValidateCreateBase(ctx, base); err != nil {
			return receipt, fmt.Errorf("validate base %s before creating proposal: %w", base, err)
		}
	}
	if r.RecordWorkflowRun {
		r.Body = publicationBodyWithRun(r, c.owner+"/"+c.repo, prior)
	}
	receipt.Outcome = "requested"
	if prior == nil {
		number, err := c.createProposal(ctx, r)
		if err != nil {
			receipt.Outcome = "indeterminate"
			return receipt, err
		}
		receipt.Number = number
	} else if prior.Title != r.Title || prior.Body != r.Body {
		if r.ExpectedNumber > 0 {
			latest, err := c.rereadExpected(ctx, r)
			if err != nil {
				return receipt, fmt.Errorf("recheck expected proposal before update: %w", err)
			}
			if err := c.publicationIdentity(latest, r); err != nil {
				return receipt, fmt.Errorf("recheck expected proposal identity before update: %w", err)
			}
			if latest.Title != r.ExpectedTitle || latest.Body != r.ExpectedBody {
				return receipt, fmt.Errorf("proposal title or body changed before update: %w", ErrConflict)
			}
		}
		_, _, writeErr := c.writer.PullRequests.Edit(ctx, c.owner, c.repo, prior.Number, &gh.PullRequest{Title: &r.Title, Body: &r.Body})
		if writeErr != nil {
			receipt.Outcome = "indeterminate"
			return receipt, indeterminate("update proposal", writeErr)
		}
	}
	// A prior marker grants update ownership, never permission to retain stale metadata.
	r.PreviousMarker = ""
	receipt.URL = fmt.Sprintf("https://github.com/%s/%s/pull/%d", c.owner, c.repo, receipt.Number)
	verified, err := c.ownedPulls(ctx, r)
	if err != nil || len(verified) != 1 || verified[0].Number != receipt.Number {
		receipt.Outcome = "indeterminate"
		return receipt, indeterminate("verify proposal inventory", err)
	}
	p := verified[0]
	if p.Title != r.Title || p.Body != r.Body || (prior == nil && p.Draft == r.ReadyForReview) || (prior != nil && p.Draft != prior.Draft) {
		receipt.Outcome = "indeterminate"
		return receipt, indeterminate("proposal content or readiness differs", nil)
	}
	if err = c.verifyFiles(ctx, p.Number, r.ExpectedFiles); err != nil {
		receipt.Outcome = "indeterminate"
		return receipt, indeterminate("verify proposal files", err)
	}
	if _, err := c.publicationHeads(ctx, r); err != nil {
		receipt.Outcome = "indeterminate"
		return receipt, indeterminate("verify publication branch heads", err)
	}
	latest, err := c.boundPull(ctx, p.Number, r.ExpectedHead)
	if err != nil {
		receipt.Outcome = "indeterminate"
		return receipt, indeterminate("read back published proposal", err)
	}
	if err = c.publicationIdentity(latest, r); err != nil {
		receipt.Outcome = "indeterminate"
		return receipt, indeterminate("verify published proposal identity", err)
	}
	if latest.Title != r.Title || latest.Body != r.Body || latest.Draft != p.Draft {
		receipt.Outcome = "indeterminate"
		return receipt, indeterminate("published proposal content or readiness differs", nil)
	}
	receipt.ObservedHead = p.HeadSHA
	receipt.ObservedBody = latest.Body
	receipt.HeadSHA = p.HeadSHA
	receipt.HeadRepo = p.HeadRepo
	receipt.Base = p.BaseRef
	receipt.Outcome = "observed"
	return receipt, nil
}

// CreateProposal retries transient GitHub server errors without blindly repeating a write.
func (c *Client) createProposal(ctx context.Context, r PublicationRequest) (int, error) {
	head := r.HeadRef
	var headRepo *string
	if r.HeadRepository != c.owner+"/"+c.repo {
		owner, repo, _ := strings.Cut(r.HeadRepository, "/")
		head = owner + ":" + head
		headRepo = &repo
	}
	request := &gh.NewPullRequest{Title: &r.Title, Body: &r.Body, Head: &head, HeadRepo: headRepo, Base: &r.BaseRef, Draft: gh.Ptr(!r.ReadyForReview)}
	const maxRetries = 2
	for attempt := 0; ; attempt++ {
		p, response, err := c.writer.PullRequests.Create(ctx, c.owner, c.repo, request)
		if err == nil && p.GetNumber() > 0 {
			return p.GetNumber(), nil
		}
		if response == nil {
			return 0, indeterminate("create proposal", err)
		}
		switch response.StatusCode {
		case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		default:
			return 0, indeterminate("create proposal", err)
		}
		delay := (250 * time.Millisecond) << attempt
		timer := time.NewTimer(delay + rand.N(delay))
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, indeterminate("wait to verify proposal", ctx.Err())
		case <-timer.C:
		}
		owned, readErr := c.ownedPulls(ctx, r)
		if readErr != nil {
			return 0, indeterminate("check proposal after failed create", readErr)
		}
		if len(owned) == 1 {
			// Publish verifies content, readiness, files, and refs before accepting it.
			return owned[0].Number, nil
		}
		if attempt == maxRetries {
			return 0, indeterminate("create proposal", err)
		}
		base, err := c.publicationHeads(ctx, r)
		if err != nil {
			return 0, indeterminate("recheck refs before retrying proposal creation", err)
		}
		if r.ValidateCreateBase != nil {
			if err := r.ValidateCreateBase(ctx, base); err != nil {
				return 0, indeterminate("validate base "+base+" before retrying proposal creation", err)
			}
		}
	}
}
