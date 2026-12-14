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

// Package publish turns the committed digest update into one owned pull
// request, reusing the rolling branch when a run already opened one.
package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/eligibility"
	"github.com/Azure/ARO-HCP/tooling/github/gitops"
)

// errNoChanges reports a run whose commit does not differ from the base branch.
var errNoChanges = errors.New("no committed changes differ from the base branch")

// headMarkerPrefix records the head a publication carried, so a failing head is
// retested once and then left for a human even when the base moves.
const headMarkerPrefix = "<!-- image-updater-head: "

// filesMarkerPrefix records the paths a publication changed, so a shrinking
// change set also compares the obsolete proposal paths.
const filesMarkerPrefix = "<!-- image-updater-files: "

// ErrUnchanged reports that no publication is needed. The reason is logged at
// the decision point: the branch may already carry the change set, may have
// exhausted its automatic retest, or may be held.
var ErrUnchanged = errors.New("no publication needed")

// ErrHeld reports a proposal left untouched because a do-not-merge label
// protects it, so the branch may not carry the rendered updates.
var ErrHeld = errors.New("the proposal is held and was left for a human")

// ErrClosed reports a held proposal closed because a fresh render of the base
// no longer agrees with it and the hold was a proven retry-exhaustion hold.
// The closing comment names the reason; the next run publishes a new proposal
// if the registry state still differs. The branch is left for the next push.
var ErrClosed = errors.New("the held proposal was closed")

// publishBackoff bounds publication retries while GitHub catches up with the pushed branch.
// Steps bounds the loop, so no Cap is needed: with a Cap, the last delay can end the loop
// without a following attempt.
var publishBackoff = wait.Backoff{Duration: time.Second, Factor: 2, Jitter: 0.2, Steps: 5}

// Publisher is the verified publication surface used by Options.
type Publisher interface {
	OpenPullRequests(ctx context.Context) ([]githublib.PullRequest, error)
	Publish(ctx context.Context, request githublib.PublicationRequest) (githublib.Receipt, error)
	ClosePullRequest(ctx context.Context, expected githublib.PullRequest, marker string) error
}

// Input holds the validated input of one publication.
type Input struct {
	Repo          string
	Base          string
	BaseCommit    string
	HeadRepo      string
	Branch        string
	Title         string
	Marker        string
	CommitMessage string
	GitName       string
	GitEmail      string
	Actor         string
	Paths         []string
	Body          []byte
	DryRun        bool
}

// Option configures the publication dependencies.
type Option func(*Options)

// WithToken sets the credential used to push and publish.
func WithToken(token TokenSource) Option {
	return func(options *Options) { options.token = token }
}

// WithWriter sets where a run writes its receipt.
func WithWriter(out io.Writer) Option {
	return func(options *Options) { options.out = out }
}

// WithLog sets where a run writes progress messages, separate from the receipt.
func WithLog(log io.Writer) Option {
	return func(options *Options) { options.log = log }
}

// gitOps is the git surface publication needs, injectable for tests.
type gitOps interface {
	Commit(ctx context.Context, message, name, email string, paths []string) ([]string, error)
	Head(ctx context.Context) (string, error)
	RevParse(ctx context.Context, rev string) (string, error)
	ChangedFiles(ctx context.Context, from string) ([]string, error)
	SameChanges(ctx context.Context, base, tip, headBase, head string) (bool, error)
	MergesCleanly(ctx context.Context, base, tip string) (bool, error)
	Fetch(ctx context.Context, rev string) error
	RemoteTip(ctx context.Context, ref string) (string, error)
	Push(ctx context.Context, branch, expectedTip string) error
}

// WithCIReader sets where the skip decision reads check evidence.
func WithCIReader(provider func(ctx context.Context) (CIReader, error)) Option {
	return func(options *Options) { options.ciFor = provider }
}

// WithHoldReleaser sets where a held proposal requests hold release.
func WithHoldReleaser(provider func(ctx context.Context) (HoldReleaser, error)) Option {
	return func(options *Options) { options.holdsFor = provider }
}

// WithHoldCloser sets where a held proposal requests closure verification.
func WithHoldCloser(provider func(ctx context.Context) (HoldCloser, error)) Option {
	return func(options *Options) { options.closerFor = provider }
}

// Options is the completed publication that Run executes.
type Options struct {
	input        Input
	out          io.Writer
	log          io.Writer
	token        TokenSource
	git          gitOps
	publisherFor func(ctx context.Context) (Publisher, error)
	ciFor        func(ctx context.Context) (CIReader, error)
	holdsFor     func(ctx context.Context) (HoldReleaser, error)
	closerFor    func(ctx context.Context) (HoldCloser, error)
}

// NewOptions completes the input with git and publication dependencies.
func NewOptions(input Input, options ...Option) (*Options, error) {
	completed := &Options{input: input, out: io.Discard, log: io.Discard}
	for _, option := range options {
		option(completed)
	}
	if completed.token == nil {
		return nil, fmt.Errorf("publication requires a token source")
	}
	completed.git = gitops.New(input.Repo, "https://github.com/"+input.HeadRepo+".git", gitops.TokenSource(completed.token))
	completed.publisherFor = func(ctx context.Context) (Publisher, error) {
		value, err := completed.token(ctx)
		if err != nil {
			return nil, err
		}
		return newPublisher(input.HeadRepo, value, input.Actor)
	}
	if completed.ciFor == nil {
		completed.ciFor = func(ctx context.Context) (CIReader, error) {
			value, err := completed.token(ctx)
			if err != nil {
				return nil, err
			}
			return newCIReader(input.HeadRepo, value)
		}
	}
	if completed.holdsFor == nil {
		completed.holdsFor = func(ctx context.Context) (HoldReleaser, error) {
			value, err := completed.token(ctx)
			if err != nil {
				return nil, err
			}
			return newHoldReleaser(input.HeadRepo, value, input.Actor)
		}
	}
	if completed.closerFor == nil {
		completed.closerFor = func(ctx context.Context) (HoldCloser, error) {
			value, err := completed.token(ctx)
			if err != nil {
				return nil, err
			}
			return newHoldCloser(input.HeadRepo, value, input.Actor)
		}
	}
	return completed, nil
}

// Input returns a copy of the completed publication input.
func (o *Options) Input() Input {
	return o.input
}

// Run commits the intended changes, publishes them and reports the verified receipt.
func (o *Options) Run(ctx context.Context) error {
	committed, err := o.git.Commit(ctx, o.input.CommitMessage, o.input.GitName, o.input.GitEmail, o.input.Paths)
	if err != nil {
		return fmt.Errorf("commit the digest update: %w", err)
	}
	if o.input.DryRun {
		fmt.Fprintf(o.out, "Dry run: committed %d files on %s and stopped before publishing.\n", len(committed), o.input.Branch)
		return nil
	}
	if len(committed) == 0 {
		return fmt.Errorf("%w: nothing differs from %s", errNoChanges, o.input.Base)
	}
	head, err := o.git.Head(ctx)
	if err != nil {
		return fmt.Errorf("read the commit to publish: %w", err)
	}
	baseCommit, err := o.git.RevParse(ctx, o.input.BaseCommit)
	if err != nil {
		return fmt.Errorf("read the preparation base %s: %w", o.input.BaseCommit, err)
	}
	files, err := o.git.ChangedFiles(ctx, baseCommit)
	if err != nil {
		return fmt.Errorf("list the published files: %w", err)
	}
	if len(files) == 0 {
		return fmt.Errorf("%w: nothing differs from %s", errNoChanges, o.input.Base)
	}
	if err := gitops.OnlyIntended(files, o.input.Paths); err != nil {
		return fmt.Errorf("the committed change set is not the intended one: %w: %w", githublib.ErrConflict, err)
	}
	remoteBase, err := o.git.RemoteTip(ctx, o.input.Base)
	if err != nil {
		return fmt.Errorf("read the %s tip: %w", o.input.Base, err)
	}
	preparedBase := baseCommit
	// The base moves while the update is prepared. Publish against the current
	// tip: the pull request diff is computed from the merge base, so the prepared
	// files stay the complete change set, and CI validates the merged result.
	if remoteBase != "" && remoteBase != baseCommit {
		if err := o.git.Fetch(ctx, remoteBase); err != nil {
			fmt.Fprintf(o.log, "publish: cannot fetch the %s tip %s, using %s (%v)\n", o.input.Base, remoteBase, baseCommit, err)
		} else {
			baseCommit = remoteBase
		}
	}
	clean, err := o.git.MergesCleanly(ctx, baseCommit, head)
	if err != nil {
		return fmt.Errorf("check the prepared change against %s: %w", o.input.Base, err)
	}
	if !clean {
		return fmt.Errorf("%w: the prepared change conflicts with %s; prepare it again on the current base", githublib.ErrConflict, o.input.Base)
	}
	branchTip, err := o.git.RemoteTip(ctx, o.input.Branch)
	if err != nil {
		return fmt.Errorf("read the %s tip: %w", o.input.Branch, err)
	}
	publisher, err := o.publisherFor(ctx)
	if err != nil {
		return fmt.Errorf("prepare the publisher: %w", err)
	}
	prior, err := o.ownedProposal(ctx, publisher, branchTip)
	if err != nil {
		return fmt.Errorf("read the owned proposal: %w", err)
	}
	retest := false
	contentUnchanged := false
	if branchTip != "" && prior != nil {
		decided, err := o.unchangedAndHealthy(ctx, head, branchTip, baseCommit, preparedBase, prior)
		if err != nil {
			return fmt.Errorf("compare the branch: %w", err)
		}
		retest = decided.retest
		contentUnchanged = decided.sameFiles
		if decided.skip {
			receipt := githublib.Receipt{
				Number:   prior.Number,
				URL:      prior.URL(o.input.HeadRepo),
				Author:   prior.Author,
				HeadRepo: prior.HeadRepo,
				Base:     prior.BaseRef,
				HeadSHA:  prior.HeadSHA,
			}
			if decided.closed {
				receipt.Outcome = "closed"
			}
			if err := o.writeReceipt(receipt); err != nil {
				return fmt.Errorf("write the receipt: %w", err)
			}
			if decided.closed {
				return fmt.Errorf("%w: %w", ErrUnchanged, ErrClosed)
			}
			if decided.held {
				return fmt.Errorf("%w: %w", ErrUnchanged, ErrHeld)
			}
			return ErrUnchanged
		}
	}
	if err := o.git.Push(ctx, o.input.Branch, branchTip); err != nil {
		return fmt.Errorf("push %s: %w", o.input.Branch, err)
	}
	request := o.publicationRequest(head, baseCommit, files, prior, retest, contentUnchanged)
	receipt, err := o.publishWithRetry(ctx, publisher, request)
	if err != nil {
		return fmt.Errorf("publish the pull request: %w", err)
	}
	return o.writeReceipt(receipt)
}

// writeReceipt emits the publication receipt as JSON.
func (o *Options) writeReceipt(receipt githublib.Receipt) error {
	encoder := json.NewEncoder(o.out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(receipt)
}

// unchangedAndHealthy reports whether the branch already carries the published
// change set and its checks are not failing. Both sides are merged onto the
// current base from their own bases and the resulting trees are compared, so
// edits other bundles made to the same files after the branch was cut neither
// force a republish nor block a hold release, while any difference in the
// merged result does, including one at a path the base renamed; Prow tests
// the merge with the current base. Unknown evidence republishes.
func (o *Options) unchangedAndHealthy(ctx context.Context, head, branchTip, base, preparedBase string, prior *githublib.PullRequest) (decision, error) {
	held := eligibility.HeldLabel(prior.Labels)
	if err := o.git.Fetch(ctx, branchTip); err != nil {
		if held {
			fmt.Fprintf(o.log, "publish: cannot fetch the branch tip %s (%v), %s is held, leaving it for a human\n", branchTip, err, o.input.Branch)
			return decision{skip: true, held: true}, nil
		}
		fmt.Fprintf(o.log, "publish: cannot fetch the branch tip %s (%v), republishing\n", branchTip, err)
		return decision{}, nil
	}
	_, known := filesFromMarker(prior.Body)
	if !known {
		if held {
			fmt.Fprintf(o.log, "publish: %s is held and has no file history, leaving it for a human\n", o.input.Branch)
			return decision{skip: true, held: true}, nil
		}
		fmt.Fprintf(o.log, "publish: %s has no file history, republishing\n", o.input.Branch)
		return decision{}, nil
	}
	same, err := o.git.SameChanges(ctx, base, branchTip, preparedBase, head)
	if err != nil {
		if held {
			fmt.Fprintf(o.log, "publish: cannot compare the branch changes (%v), %s is held, leaving it for a human\n", err, o.input.Branch)
			return decision{skip: true, held: true}, nil
		}
		fmt.Fprintf(o.log, "publish: cannot compare the branch changes (%v), republishing\n", err)
		return decision{}, nil
	}
	if same || held {
		clean, err := o.git.MergesCleanly(ctx, base, branchTip)
		if err != nil {
			fmt.Fprintf(o.log, "publish: cannot check the merge with %s (%v)\n", o.input.Base, err)
			if held {
				fmt.Fprintf(o.log, "publish: %s is held and its merge with %s is unknown, leaving it held\n", o.input.Branch, o.input.Base)
				return decision{skip: true, held: true}, nil
			}
			fmt.Fprintf(o.log, "publish: %s merge is unknown, republishing to be safe\n", o.input.Branch)
			return decision{sameFiles: true}, nil
		} else if !clean {
			if held {
				fmt.Fprintf(o.log, "publish: %s is held but conflicts with %s, republishing to resolve the conflict\n", o.input.Branch, o.input.Base)
			} else {
				fmt.Fprintf(o.log, "publish: %s conflicts with %s, republishing to resolve the conflict\n", o.input.Branch, o.input.Base)
			}
			return decision{sameFiles: same}, nil
		}
	}
	if held {
		if !same {
			closed := o.closeSupersededHeld(ctx, prior)
			if closed {
				return decision{skip: true, held: true, closed: true}, nil
			}
			fmt.Fprintf(o.log, "publish: %s is held and its changes differ from the new render, leaving it for a human\n", o.input.Branch)
			return decision{skip: true, held: true}, nil
		}
		o.releaseHold(ctx, prior)
		fmt.Fprintf(o.log, "publish: %s is held, leaving it for a human\n", o.input.Branch)
		return decision{skip: true, held: true}, nil
	}
	if !same {
		return decision{}, nil
	}
	reader, err := o.ciFor(ctx)
	if err != nil || reader == nil {
		fmt.Fprintf(o.log, "publish: CI evidence is unavailable, republishing\n")
		return decision{sameFiles: true}, nil
	}
	ci, err := reader.CI(ctx, prior.HeadSHA)
	if err != nil {
		fmt.Fprintf(o.log, "publish: cannot read the checks of %s (%v), republishing\n", prior.HeadSHA, err)
		return decision{sameFiles: true}, nil
	}
	if failed := eligibility.FailingChecks(ci); len(failed) > 0 {
		if hasHeadMarker(prior.Body, prior.HeadSHA) {
			fmt.Fprintf(o.log, "publish: %s already retested this head, leaving it for a human: %s\n", o.input.Branch, strings.Join(failed, ", "))
			return decision{skip: true}, nil
		}
		fmt.Fprintf(o.log, "publish: republishing to retest failing checks: %s\n", strings.Join(failed, ", "))
		return decision{retest: true, sameFiles: true}, nil
	}
	fmt.Fprintf(o.log, "publish: %s already carries the change set with healthy checks, skipping\n", o.input.Branch)
	return decision{skip: true, sameFiles: true}, nil
}

// publishWithRetry retries pre-write conflicts while GitHub catches up with the pushed branch.
// A proposal head trails its branch for a moment after a force push, and the library refuses
// the mismatch before writing anything. Indeterminate writes are never retried.
func (o *Options) publishWithRetry(ctx context.Context, publisher Publisher, request githublib.PublicationRequest) (githublib.Receipt, error) {
	var receipt githublib.Receipt
	var conflict error
	err := wait.ExponentialBackoffWithContext(ctx, publishBackoff, func(context.Context) (bool, error) {
		attempt, err := publisher.Publish(ctx, request)
		receipt = attempt
		if err == nil {
			return true, nil
		}
		if errors.Is(err, githublib.ErrIndeterminate) || !errors.Is(err, githublib.ErrConflict) {
			return false, err
		}
		conflict = err
		return false, nil
	})
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return receipt, err
	}
	if wait.Interrupted(err) && conflict != nil {
		return receipt, conflict
	}
	return receipt, err
}

// ownedProposal returns the open proposal this run must update, refusing a branch it does not own.
func (o *Options) ownedProposal(ctx context.Context, publisher Publisher, branchTip string) (*githublib.PullRequest, error) {
	open, err := publisher.OpenPullRequests(ctx)
	if err != nil {
		return nil, fmt.Errorf("read open proposals: %w", err)
	}
	candidates := make([]githublib.PullRequest, 0, len(open))
	for _, proposal := range open {
		onBranch := proposal.HeadRepo == o.input.HeadRepo && proposal.HeadRef == o.input.Branch
		owned := proposal.Author == o.input.Actor && hasMarker(proposal.Body, o.input.Marker)
		if onBranch || owned {
			candidates = append(candidates, proposal)
		}
	}
	switch len(candidates) {
	case 0:
		return nil, nil
	case 1:
	default:
		numbers := make([]int, 0, len(candidates))
		for _, candidate := range candidates {
			numbers = append(numbers, candidate.Number)
		}
		return nil, fmt.Errorf("multiple proposals claim the rolling branch: %v: %w", numbers, githublib.ErrConflict)
	}
	prior := candidates[0]
	if prior.HeadRepo != o.input.HeadRepo || prior.HeadRef != o.input.Branch {
		return nil, fmt.Errorf("owned proposal %d is on %s@%s, not %s@%s: %w", prior.Number, prior.HeadRepo, prior.HeadRef, o.input.HeadRepo, o.input.Branch, githublib.ErrConflict)
	}
	if prior.Author != o.input.Actor || !hasMarker(prior.Body, o.input.Marker) {
		return nil, fmt.Errorf("proposal %d uses the rolling branch but is not owned by %s: %w", prior.Number, o.input.Actor, githublib.ErrConflict)
	}
	if prior.BaseRepo != o.input.HeadRepo || prior.BaseRef != o.input.Base {
		return nil, fmt.Errorf("proposal %d targets %s@%s, not %s@%s: %w", prior.Number, prior.BaseRepo, prior.BaseRef, o.input.HeadRepo, o.input.Base, githublib.ErrConflict)
	}
	if prior.HeadSHA != branchTip {
		return nil, fmt.Errorf("proposal %d head %s differs from branch tip %q: %w", prior.Number, prior.HeadSHA, branchTip, githublib.ErrConflict)
	}
	return &prior, nil
}

// publicationRequest binds the pushed commit and the authorized proposal text.
func (o *Options) publicationRequest(head, baseCommit string, files []string, prior *githublib.PullRequest, retest, contentUnchanged bool) githublib.PublicationRequest {
	request := githublib.PublicationRequest{
		HeadRepository: o.input.HeadRepo,
		HeadRef:        o.input.Branch,
		ExpectedHead:   head,
		BaseRef:        o.input.Base,
		ExpectedBase:   baseCommit,
		Actor:          o.input.Actor,
		Marker:         o.input.Marker,
		Title:          o.input.Title,
		Body:           publishedBody(string(o.input.Body)+"\n"+o.input.Marker+"\n", head, files, retest || (contentUnchanged && prior != nil && hasHeadMarker(prior.Body, prior.HeadSHA))),
		ExpectedFiles:  files,
		ReadyForReview: true,
	}
	if prior == nil {
		return request
	}
	request.ExpectedNumber = prior.Number
	request.ExpectedTitle = prior.Title
	request.ExpectedBody = prior.Body
	return request
}

// hasMarker reports whether body carries marker as one exact line.
func hasMarker(body, marker string) bool {
	for _, line := range strings.Split(body, "\n") {
		if line == marker {
			return true
		}
	}
	return false
}

// decision is the outcome of comparing the published files with the branch.
type decision struct {
	skip bool
	// retest reports that the publication exists to rerun CI on a fresh head
	// of unchanged, failing checks.
	retest bool
	held   bool
	// closed reports that a proven retry-exhaustion held proposal was closed
	// because its content no longer matches a fresh render of the base. The
	// next run publishes a new proposal if the registry state still differs.
	closed bool
	// sameFiles reports that the proposal already carries the rendered change set.
	sameFiles bool
}

// publishedBody adds the optional retest head and the changed paths to the body.
func publishedBody(body, head string, files []string, retested bool) string {
	body = strings.TrimRight(body, "\n")
	if retested {
		body += "\n\n" + headMarkerPrefix + head + " -->"
	}
	encoded, err := json.Marshal(sortedPaths(files))
	if err != nil {
		// Paths are strings, so marshal cannot fail.
		return body
	}
	return body + "\n\n" + filesMarkerPrefix + string(encoded) + " -->"
}

// hasHeadMarker reports whether the body records that head as retested.
func hasHeadMarker(body, head string) bool {
	return strings.Contains(body, headMarkerPrefix+head+" -->")
}

// filesFromMarker reads the changed paths recorded by a publication.
func filesFromMarker(body string) ([]string, bool) {
	start := strings.Index(body, filesMarkerPrefix)
	if start < 0 {
		return nil, false
	}
	start += len(filesMarkerPrefix)
	end := strings.Index(body[start:], " -->")
	if end < 0 {
		return nil, false
	}
	var files []string
	if err := json.Unmarshal([]byte(body[start:start+end]), &files); err != nil {
		return nil, false
	}
	return files, true
}

// sortedPaths returns a sorted copy of paths.
func sortedPaths(paths []string) []string {
	sorted := append([]string{}, paths...)
	sort.Strings(sorted)
	return sorted
}
