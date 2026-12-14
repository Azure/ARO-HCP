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

package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	gh "github.com/google/go-github/v69/github"

	"k8s.io/apimachinery/pkg/util/wait"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/prow"
)

const (
	testHeadSHA = "cccccccccccccccccccccccccccccccccccccccc"
	testBaseSHA = "dddddddddddddddddddddddddddddddddddddddd"
	testTipSHA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testActor   = "aro-hcp-robot[bot]"
	testMarker  = "<!-- aro-hcp-image-updater -->"
	testBranch  = "bot/image-updater"
	testFile    = "tooling/imgctl/config.yaml"
)

// fakePublisher records publication calls for assertions.
type fakePublisher struct {
	open         []githublib.PullRequest
	openErr      error
	published    []githublib.PublicationRequest
	receipt      githublib.Receipt
	closed       []int
	errs         []error
	afterPublish func()
}

// OpenPullRequests returns the configured open proposal inventory.
func (f *fakePublisher) OpenPullRequests(context.Context) ([]githublib.PullRequest, error) {
	return f.open, f.openErr
}

// ClosePullRequest records the closed proposal number.
func (f *fakePublisher) ClosePullRequest(_ context.Context, expected githublib.PullRequest, _ string) error {
	f.closed = append(f.closed, expected.Number)
	return nil
}

// Publish records the request and returns the configured receipt.
func (f *fakePublisher) Publish(_ context.Context, request githublib.PublicationRequest) (githublib.Receipt, error) {
	f.published = append(f.published, request)
	if f.afterPublish != nil {
		f.afterPublish()
	}
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		return f.receipt, err
	}
	return f.receipt, nil
}

// gitRecorder records git interactions and serves fixed repository state.
type gitRecorder struct {
	committed        []string
	commitPaths      []string
	head             string
	baseCommit       string
	files            []string
	remoteBase       string
	branchTip        string
	trees            map[string]string
	filesEqual       *bool
	differing        []string
	sameChangesArgs  []string
	conflict         bool
	preparedConflict bool
	mergeErr         error
	fetched          []string
	pushes           []string
	pushExpected     []string
	err              error
}

// recordingGit adapts the recorded state to the git interface.
type recordingGit struct{ recorder *gitRecorder }

// Commit records the intended paths and reports the committed files.
func (g recordingGit) Commit(_ context.Context, _ string, _ string, _ string, paths []string) ([]string, error) {
	g.recorder.commitPaths = paths
	return g.recorder.committed, g.recorder.err
}

// Head returns the prepared commit.
func (g recordingGit) Head(context.Context) (string, error) { return g.recorder.head, g.recorder.err }

// RevParse returns the preparation base.
func (g recordingGit) RevParse(context.Context, string) (string, error) {
	return g.recorder.baseCommit, g.recorder.err
}

// ChangedFiles returns the recorded change set.
func (g recordingGit) ChangedFiles(context.Context, string) ([]string, error) {
	return g.recorder.files, g.recorder.err
}

// RemoteTip distinguishes the base from the publication branch.
func (g recordingGit) RemoteTip(_ context.Context, ref string) (string, error) {
	if ref == "main" {
		return g.recorder.remoteBase, g.recorder.err
	}
	return g.recorder.branchTip, g.recorder.err
}

// SameChanges records the revisions it was given and applies the recorded content differences.
func (g recordingGit) SameChanges(_ context.Context, base, from, headBase, to string) (bool, error) {
	g.recorder.sameChangesArgs = []string{base, from, headBase, to}
	if len(g.recorder.differing) > 0 {
		return false, g.recorder.err
	}
	if g.recorder.filesEqual != nil {
		return *g.recorder.filesEqual, g.recorder.err
	}
	if g.recorder.trees == nil {
		return from == to, g.recorder.err
	}
	return g.recorder.trees[from] == g.recorder.trees[to], g.recorder.err
}

// MergesCleanly reports the recorded conflict state.
func (g recordingGit) MergesCleanly(_ context.Context, _ string, tip string) (bool, error) {
	if tip == g.recorder.head {
		return !g.recorder.preparedConflict, g.recorder.err
	}
	if g.recorder.mergeErr != nil {
		return false, g.recorder.mergeErr
	}
	return !g.recorder.conflict, g.recorder.err
}

// Fetch records the fetched revision.
func (g recordingGit) Fetch(_ context.Context, rev string) error {
	g.recorder.fetched = append(g.recorder.fetched, rev)
	return g.recorder.err
}

// Push records the published branch and lease.
func (g recordingGit) Push(_ context.Context, branch, expected string) error {
	g.recorder.pushes = append(g.recorder.pushes, branch)
	g.recorder.pushExpected = append(g.recorder.pushExpected, expected)
	return g.recorder.err
}

// ops builds the injectable git surface from the recorded state.
func (r *gitRecorder) ops() gitOps { return recordingGit{recorder: r} }

// newTestOptions builds publication options over the recorded state.
func newTestOptions(git *gitRecorder, publisher *fakePublisher, out *bytes.Buffer) *Options {
	return &Options{
		input: Input{
			Repo:          ".",
			Base:          "main",
			BaseCommit:    testBaseSHA,
			HeadRepo:      "Azure/ARO-HCP",
			Branch:        testBranch,
			Title:         "Automated - Update component image digests",
			Marker:        testMarker,
			CommitMessage: "chore: update component image digests",
			GitName:       testActor,
			GitEmail:      "aro-hcp-robot[bot]@users.noreply.github.com",
			Actor:         testActor,
			Paths:         []string{testFile},
			Body:          []byte("digest summary"),
		},
		out:          out,
		log:          io.Discard,
		git:          git.ops(),
		publisherFor: func(context.Context) (Publisher, error) { return publisher, nil },
	}
}

// fakeCI serves fixed check evidence.
type fakeCI struct {
	ci  githublib.CommitCI
	err error
}

// CI returns the configured evidence.
func (f fakeCI) CI(context.Context, string) (githublib.CommitCI, error) {
	return f.ci, f.err
}

// ownedProposal returns the rolling proposal owned by the bot.
func ownedProposal() githublib.PullRequest {
	return githublib.PullRequest{
		Number:   42,
		Author:   testActor,
		Title:    "Automated - Update component image digests",
		Body:     "previous summary\n" + testMarker + "\n\n" + filesMarkerPrefix + `["` + testFile + `"]` + " -->",
		HeadRepo: "Azure/ARO-HCP",
		HeadRef:  testBranch,
		HeadSHA:  testTipSHA,
		BaseRef:  "main",
		BaseRepo: "Azure/ARO-HCP",
		State:    "open",
	}
}

// TestRunPublishesRollingProposal covers the update and creation paths.
func TestRunPublishesRollingProposal(t *testing.T) {
	tests := []struct {
		name          string
		open          []githublib.PullRequest
		branchTip     string
		files         []string
		committed     []string
		wantErr       error
		wantNumber    int
		wantTitle     string
		wantPrevious  string
		wantBase      string
		wantLease     string
		wantPublishes int
	}{
		{
			name:          "updates the rolling proposal",
			open:          []githublib.PullRequest{ownedProposal()},
			branchTip:     testTipSHA,
			files:         []string{testFile},
			committed:     []string{testFile},
			wantNumber:    42,
			wantTitle:     "Automated - Update component image digests",
			wantPrevious:  ownedProposal().Body,
			wantLease:     testTipSHA,
			wantPublishes: 1,
		},
		{
			name:          "creates the first proposal",
			files:         []string{testFile},
			committed:     []string{testFile},
			wantPublishes: 1,
		},
		{
			name:      "refuses a branch proposal it does not own",
			open:      []githublib.PullRequest{{Number: 7, Author: "someone", HeadRepo: "Azure/ARO-HCP", HeadRef: testBranch, HeadSHA: testTipSHA, Body: "manual"}},
			branchTip: testTipSHA,
			files:     []string{testFile},
			committed: []string{testFile},
			wantErr:   githublib.ErrConflict,
		},
		{
			name:      "refuses an owned proposal on another branch",
			open:      []githublib.PullRequest{{Number: 8, Author: testActor, HeadRepo: "Azure/ARO-HCP", HeadRef: "bot/other", HeadSHA: testTipSHA, Body: testMarker}},
			files:     []string{testFile},
			committed: []string{testFile},
			wantErr:   githublib.ErrConflict,
		},
		{
			name:      "refuses several proposals claiming the branch",
			open:      []githublib.PullRequest{ownedProposal(), {Number: 43, Author: testActor, HeadRepo: "Azure/ARO-HCP", HeadRef: testBranch, Body: testMarker}},
			branchTip: testTipSHA,
			files:     []string{testFile},
			committed: []string{testFile},
			wantErr:   githublib.ErrConflict,
		},
		{
			name:      "refuses a proposal whose head moved",
			open:      []githublib.PullRequest{ownedProposal()},
			branchTip: testBaseSHA,
			files:     []string{testFile},
			committed: []string{testFile},
			wantErr:   githublib.ErrConflict,
		},
		{
			name:      "refuses a change set outside the intended paths",
			files:     []string{testFile, "backend/Dockerfile"},
			committed: []string{testFile, "backend/Dockerfile"},
			wantErr:   githublib.ErrConflict,
		},
		{
			name:          "publishes against an advanced base",
			files:         []string{testFile},
			committed:     []string{testFile},
			wantBase:      testTipSHA,
			wantPublishes: 1,
		},
		{
			name:    "refuses an empty commit",
			wantErr: errNoChanges,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			git := &gitRecorder{
				head:       testHeadSHA,
				baseCommit: testBaseSHA,
				remoteBase: testBaseSHA,
				files:      test.files,
				committed:  test.committed,
				branchTip:  test.branchTip,
			}
			if test.wantBase != "" {
				git.remoteBase = test.wantBase
			}
			publisher := &fakePublisher{open: test.open, receipt: githublib.Receipt{Outcome: "observed"}}
			out := &bytes.Buffer{}
			err := newTestOptions(git, publisher, out).Run(context.Background())
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("Run() error = %v, want %v", err, test.wantErr)
			}
			if test.wantErr != nil {
				if len(publisher.published) != 0 || len(git.pushes) != 0 {
					t.Fatalf("failure still published %d requests and pushed %v", len(publisher.published), git.pushes)
				}
				return
			}
			if test.wantBase != "" && !slices.Contains(git.fetched, test.wantBase) {
				t.Fatalf("the advanced base was not fetched: %v", git.fetched)
			}
			if len(git.commitPaths) != 1 || git.commitPaths[0] != testFile {
				t.Errorf("commit paths = %v, want [%s]", git.commitPaths, testFile)
			}
			if len(publisher.published) != test.wantPublishes {
				t.Fatalf("published %d requests, want %d", len(publisher.published), test.wantPublishes)
			}
			request := publisher.published[0]
			if request.ExpectedNumber != test.wantNumber {
				t.Errorf("ExpectedNumber = %d, want %d", request.ExpectedNumber, test.wantNumber)
			}
			if request.ExpectedTitle != test.wantTitle {
				t.Errorf("ExpectedTitle = %q, want %q", request.ExpectedTitle, test.wantTitle)
			}
			if request.ExpectedBody != test.wantPrevious {
				t.Errorf("ExpectedBody = %q, want %q", request.ExpectedBody, test.wantPrevious)
			}
			wantBase := testBaseSHA
			if test.wantBase != "" {
				wantBase = test.wantBase
			}
			if request.ExpectedHead != testHeadSHA || request.ExpectedBase != wantBase {
				t.Errorf("expected head/base = %s/%s, want %s/%s", request.ExpectedHead, request.ExpectedBase, testHeadSHA, wantBase)
			}
			if !request.ReadyForReview {
				t.Error("ReadyForReview = false, want true")
			}
			if want := "digest summary\n" + testMarker + "\n\n" + filesMarkerPrefix + `["` + testFile + `"]` + " -->"; request.Body != want {
				t.Errorf("Body = %q, want %q", request.Body, want)
			}
			if len(request.ExpectedFiles) != len(test.files) {
				t.Errorf("ExpectedFiles = %v, want %v", request.ExpectedFiles, test.files)
			}
			if len(git.pushExpected) != 1 || git.pushExpected[0] != test.wantLease {
				t.Errorf("push lease = %v, want [%q]", git.pushExpected, test.wantLease)
			}
			var receipt githublib.Receipt
			if err := json.Unmarshal(out.Bytes(), &receipt); err != nil {
				t.Fatalf("decode the receipt: %v", err)
			}
			if receipt.Outcome != "observed" {
				t.Errorf("receipt outcome = %q, want observed", receipt.Outcome)
			}
		})
	}
}

// TestRunDryRunCommitsWithoutPublishing covers the dry-run boundary.
func TestRunDryRunCommitsWithoutPublishing(t *testing.T) {
	git := &gitRecorder{committed: []string{testFile}}
	publisher := &fakePublisher{}
	out := &bytes.Buffer{}
	options := newTestOptions(git, publisher, out)
	options.input.DryRun = true
	options.publisherFor = func(context.Context) (Publisher, error) {
		t.Fatal("a dry run must not build a publisher")
		return nil, nil
	}
	options.token = func(context.Context) (string, error) {
		t.Fatal("a dry run must not read credentials")
		return "", nil
	}
	if err := options.Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(git.commitPaths) != 1 || git.commitPaths[0] != testFile {
		t.Errorf("commit paths = %v, want [%s]", git.commitPaths, testFile)
	}
	if len(git.pushes) != 0 || len(publisher.published) != 0 {
		t.Fatalf("dry run pushed %v or published %d requests", git.pushes, len(publisher.published))
	}
	if !strings.Contains(out.String(), "Dry run") {
		t.Errorf("dry run output = %q", out.String())
	}
}

// TestRunRetriesPreWriteConflicts covers the proposal head lag after a push.
func TestRunRetriesPreWriteConflicts(t *testing.T) {
	original := publishBackoff
	publishBackoff = wait.Backoff{Duration: time.Millisecond, Factor: 2, Steps: 5}
	t.Cleanup(func() { publishBackoff = original })
	git := &gitRecorder{head: testHeadSHA, baseCommit: testBaseSHA, remoteBase: testBaseSHA, files: []string{testFile}, committed: []string{testFile}}
	publisher := &fakePublisher{
		receipt: githublib.Receipt{Outcome: "observed"},
		errs:    []error{githublib.ErrConflict, githublib.ErrConflict, githublib.ErrConflict, githublib.ErrConflict},
	}
	if err := newTestOptions(git, publisher, &bytes.Buffer{}).Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(publisher.published) != 5 {
		t.Errorf("published %d requests, want 5", len(publisher.published))
	}
}

// TestRunDoesNotRetryIndeterminateWrites covers the write boundary.
func TestRunDoesNotRetryIndeterminateWrites(t *testing.T) {
	original := publishBackoff
	publishBackoff = wait.Backoff{Duration: time.Millisecond, Factor: 2, Steps: 5}
	t.Cleanup(func() { publishBackoff = original })
	git := &gitRecorder{head: testHeadSHA, baseCommit: testBaseSHA, remoteBase: testBaseSHA, files: []string{testFile}, committed: []string{testFile}}
	publisher := &fakePublisher{errs: []error{githublib.ErrIndeterminate}}
	err := newTestOptions(git, publisher, &bytes.Buffer{}).Run(context.Background())
	if !errors.Is(err, githublib.ErrIndeterminate) {
		t.Fatalf("Run() error = %v, want ErrIndeterminate", err)
	}
	if len(publisher.published) != 1 {
		t.Errorf("published %d requests, want 1", len(publisher.published))
	}
}

// TestRunStopsOnContextCancellation covers cancellation during the backoff.
func TestRunStopsOnContextCancellation(t *testing.T) {
	original := publishBackoff
	publishBackoff = wait.Backoff{Duration: time.Millisecond, Factor: 2, Steps: 5}
	t.Cleanup(func() { publishBackoff = original })
	git := &gitRecorder{head: testHeadSHA, baseCommit: testBaseSHA, remoteBase: testBaseSHA, files: []string{testFile}, committed: []string{testFile}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	publisher := &fakePublisher{errs: []error{githublib.ErrConflict}, afterPublish: cancel}
	err := newTestOptions(git, publisher, &bytes.Buffer{}).Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	if len(publisher.published) != 1 {
		t.Errorf("published %d requests, want 1", len(publisher.published))
	}
}

// TestNewOptionsHonoursInjectedCIReader covers the option precedence.
func TestNewOptionsHonoursInjectedCIReader(t *testing.T) {
	injected := fakeCI{ci: githublib.CommitCI{Statuses: []githublib.Status{{Context: "injected", State: "success"}}}}
	options, err := NewOptions(Input{
		Repo:       ".",
		Base:       "main",
		BaseCommit: testBaseSHA,
		HeadRepo:   "Azure/ARO-HCP",
		Branch:     testBranch,
		Title:      "title",
		Marker:     testMarker,
		Paths:      []string{testFile},
	}, WithToken(func(context.Context) (string, error) { return "unused", nil }), WithCIReader(func(context.Context) (CIReader, error) {
		return injected, nil
	}))
	if err != nil {
		t.Fatalf("NewOptions returned an error: %v", err)
	}
	reader, err := options.ciFor(context.Background())
	if err != nil {
		t.Fatalf("ciFor returned an error: %v", err)
	}
	ci, err := reader.CI(context.Background(), testHeadSHA)
	if err != nil {
		t.Fatalf("CI returned an error: %v", err)
	}
	if len(ci.Statuses) != 1 || ci.Statuses[0].Context != "injected" {
		t.Fatalf("the default reader replaced the injected one: %#v", ci)
	}
}

// TestRunSkipsUnchangedBranchWithHealthyChecks covers the skip decision.
func TestRunSkipsUnchangedBranchWithHealthyChecks(t *testing.T) {
	tests := []struct {
		name       string
		open       []githublib.PullRequest
		labels     []string
		body       string
		different  bool
		nilReader  bool
		ci         githublib.CommitCI
		ciErr      error
		wantSkip   bool
		wantHeld   bool
		wantMarker bool
	}{
		{
			name:     "green checks skip the publication",
			open:     []githublib.PullRequest{ownedProposal()},
			ci:       githublib.CommitCI{Statuses: []githublib.Status{{Context: "ci/prow/lint", State: "success"}}, Checks: []githublib.Check{{Name: "Analyze", Conclusion: "success"}}},
			wantSkip: true,
		},
		{
			name:     "pending checks skip the publication",
			open:     []githublib.PullRequest{ownedProposal()},
			ci:       githublib.CommitCI{Checks: []githublib.Check{{Name: "Analyze", Conclusion: ""}}},
			wantSkip: true,
		},
		{
			name:     "newer success supersedes an older failure",
			open:     []githublib.PullRequest{ownedProposal()},
			ci:       githublib.CommitCI{Statuses: []githublib.Status{{ID: 1, Context: "ci/prow/e2e", State: "failure", CreatedAt: "2026-12-01T10:00:00Z"}, {ID: 2, Context: "ci/prow/e2e", State: "success", CreatedAt: "2026-12-01T11:00:00Z"}}},
			wantSkip: true,
		},
		{
			name:     "newer pending supersedes an older failure",
			open:     []githublib.PullRequest{ownedProposal()},
			ci:       githublib.CommitCI{Statuses: []githublib.Status{{ID: 1, Context: "ci/prow/e2e", State: "failure", CreatedAt: "2026-12-01T10:00:00Z"}, {ID: 2, Context: "ci/prow/e2e", State: "pending", CreatedAt: "2026-12-01T11:00:00Z"}}},
			wantSkip: true,
		},
		{
			name:       "failing status republishes to retest",
			open:       []githublib.PullRequest{ownedProposal()},
			ci:         githublib.CommitCI{Statuses: []githublib.Status{{Context: "ci/prow/e2e", State: "failure"}}},
			wantSkip:   false,
			wantMarker: true,
		},
		{
			name:     "held proposal is left for a human",
			labels:   []string{"do-not-merge/hold"},
			ci:       githublib.CommitCI{Statuses: []githublib.Status{{Context: "ci/prow/e2e", State: "failure"}}},
			wantSkip: true,
			wantHeld: true,
		},
		{
			name:     "held proposal is not republished even with unreadable CI",
			labels:   []string{"do-not-merge/hold"},
			ciErr:    errors.New("api unavailable"),
			wantSkip: true,
			wantHeld: true,
		},
		{
			name:      "held proposal is not republished even with a different tree",
			labels:    []string{"do-not-merge/hold"},
			different: true,
			wantSkip:  true,
			wantHeld:  true,
		},
		{
			name:      "a nil reader republishes instead of panicking",
			nilReader: true,
			wantSkip:  false,
		},
		{
			name:     "a tree that was already retested is left for a human",
			body:     ownedProposal().Body + "\n\n" + headMarkerPrefix + testTipSHA + " -->",
			ci:       githublib.CommitCI{Statuses: []githublib.Status{{Context: "ci/prow/e2e", State: "failure"}}},
			wantSkip: true,
		},
		{
			name:     "cancelled check republishes to retest",
			open:     []githublib.PullRequest{ownedProposal()},
			ci:       githublib.CommitCI{Checks: []githublib.Check{{Name: "Analyze", Conclusion: "cancelled"}}},
			wantSkip: false,
		},
		{
			name:     "timed out check republishes to retest",
			open:     []githublib.PullRequest{ownedProposal()},
			ci:       githublib.CommitCI{Checks: []githublib.Check{{Name: "e2e", Conclusion: "timed_out"}}},
			wantSkip: false,
		},
		{
			name:     "unreadable CI republishes",
			open:     []githublib.PullRequest{ownedProposal()},
			ciErr:    errors.New("api unavailable"),
			wantSkip: false,
		},
		{
			name:     "branch without a proposal publishes",
			open:     nil,
			ci:       githublib.CommitCI{Statuses: []githublib.Status{{Context: "ci/prow/lint", State: "success"}}},
			wantSkip: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			trees := map[string]string{testHeadSHA: "same", testTipSHA: "same"}
			if test.different {
				trees = map[string]string{testHeadSHA: "head-tree", testTipSHA: "tip-tree"}
			}
			git := &gitRecorder{
				committed:  []string{testFile},
				head:       testHeadSHA,
				baseCommit: testBaseSHA,
				files:      []string{testFile},
				branchTip:  testTipSHA,
				trees:      trees,
			}
			open := test.open
			if test.labels != nil || test.body != "" {
				prior := ownedProposal()
				if test.labels != nil {
					prior.Labels = test.labels
				}
				if test.body != "" {
					prior.Body = test.body
				}
				open = []githublib.PullRequest{prior}
			}
			publisher := &fakePublisher{open: open}
			var out bytes.Buffer
			options := newTestOptions(git, publisher, &out)
			options.ciFor = func(context.Context) (CIReader, error) {
				if test.nilReader {
					return nil, nil
				}
				return fakeCI{ci: test.ci, err: test.ciErr}, nil
			}

			err := options.Run(context.Background())
			if test.wantSkip {
				if !errors.Is(err, ErrUnchanged) {
					t.Fatalf("Run error = %v, want ErrUnchanged", err)
				}
				if errors.Is(err, ErrHeld) != test.wantHeld {
					t.Fatalf("Run error = %v, held = %t, want %t", err, errors.Is(err, ErrHeld), test.wantHeld)
				}
				if len(git.pushes) != 0 || len(publisher.published) != 0 {
					t.Fatalf("skipped run pushed=%v published=%d", git.pushes, len(publisher.published))
				}
				if test.labels == nil && (len(git.fetched) != 1 || git.fetched[0] != testTipSHA) {
					t.Fatalf("the branch tip was not fetched before comparison: %v", git.fetched)
				}
				var receipt githublib.Receipt
				if err := json.Unmarshal(out.Bytes(), &receipt); err != nil {
					t.Fatalf("receipt is not JSON: %v", err)
				}
				if receipt.Number != 42 {
					t.Fatalf("receipt number = %d", receipt.Number)
				}
				return
			}
			if err != nil {
				t.Fatalf("Run returned an error: %v", err)
			}
			if len(git.pushes) != 1 || len(publisher.published) != 1 {
				t.Fatalf("republished run pushed=%v published=%d", git.pushes, len(publisher.published))
			}
			if test.wantMarker && !strings.Contains(publisher.published[0].Body, "<!-- image-updater-head: "+testHeadSHA+" -->") {
				t.Fatalf("published body does not record the head: %s", publisher.published[0].Body)
			}
		})
	}
}

// TestPublicationRetestsAFailingTreeOnce covers the publish, failure, retry, skip lifecycle.
func TestPublicationRetestsAFailingTreeOnce(t *testing.T) {
	failing := githublib.CommitCI{Statuses: []githublib.Status{{Context: "ci/prow/e2e", State: "failure"}}}
	build := func(git *gitRecorder, publisher *fakePublisher) *Options {
		options := newTestOptions(git, publisher, &bytes.Buffer{})
		options.ciFor = func(context.Context) (CIReader, error) { return fakeCI{ci: failing}, nil }
		return options
	}

	// Initial publication carries no retest marker.
	publisher := &fakePublisher{}
	initialGit := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}}
	if err := build(initialGit, publisher).Run(context.Background()); err != nil {
		t.Fatalf("initial publication returned an error: %v", err)
	}
	if len(publisher.published) != 1 || strings.Contains(publisher.published[0].Body, "image-updater-tree") {
		t.Fatalf("initial publication body = %q", publisher.published[0].Body)
	}

	// First failure republishes and records the tree.
	prior := ownedProposal()
	prior.Body = publisher.published[0].Body
	firstGit := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "same", testTipSHA: "same"}}
	firstPublisher := &fakePublisher{open: []githublib.PullRequest{prior}}
	if err := build(firstGit, firstPublisher).Run(context.Background()); err != nil {
		t.Fatalf("first failure returned an error: %v", err)
	}
	if len(firstGit.pushes) != 1 || len(firstPublisher.published) != 1 {
		t.Fatalf("first failure pushed=%v published=%d", firstGit.pushes, len(firstPublisher.published))
	}
	retested := firstPublisher.published[0].Body
	if !strings.Contains(retested, "<!-- image-updater-head: "+testHeadSHA+" -->") {
		t.Fatalf("retest publication did not record the head: %s", retested)
	}

	// A republish with unreadable CI preserves the marker.
	unreadablePrior := ownedProposal()
	unreadablePrior.HeadSHA = testHeadSHA
	unreadablePrior.Body = retested
	unreadableGit := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testHeadSHA, trees: map[string]string{testHeadSHA: "same"}}
	unreadablePublisher := &fakePublisher{open: []githublib.PullRequest{unreadablePrior}}
	unreadable := newTestOptions(unreadableGit, unreadablePublisher, &bytes.Buffer{})
	unreadable.ciFor = func(context.Context) (CIReader, error) { return nil, errors.New("api unavailable") }
	if err := unreadable.Run(context.Background()); err != nil {
		t.Fatalf("unreadable CI returned an error: %v", err)
	}
	if len(unreadableGit.pushes) != 1 || len(unreadablePublisher.published) != 1 {
		t.Fatalf("unreadable CI pushed=%v published=%d", unreadableGit.pushes, len(unreadablePublisher.published))
	}
	retested = unreadablePublisher.published[0].Body
	if !strings.Contains(retested, "<!-- image-updater-head: "+testHeadSHA+" -->") {
		t.Fatalf("unreadable CI erased the retest marker: %s", retested)
	}

	// Repeated failure on the same head does not push again.
	secondPrior := ownedProposal()
	secondPrior.HeadSHA = testHeadSHA
	secondPrior.Body = retested
	secondGit := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testHeadSHA, trees: map[string]string{testHeadSHA: "same"}}
	secondPublisher := &fakePublisher{open: []githublib.PullRequest{secondPrior}}
	err := build(secondGit, secondPublisher).Run(context.Background())
	if !errors.Is(err, ErrUnchanged) {
		t.Fatalf("repeated failure error = %v, want ErrUnchanged", err)
	}
	if len(secondGit.pushes) != 0 || len(secondPublisher.published) != 0 {
		t.Fatalf("repeated failure pushed=%v published=%d", secondGit.pushes, len(secondPublisher.published))
	}
}

// bodyWithFiles builds a proposal body recording the publication paths.
func bodyWithFiles(files ...string) string {
	encoded, _ := json.Marshal(files)
	return "previous summary\n" + testMarker + "\n\n" + filesMarkerPrefix + string(encoded) + " -->"
}

// TestShrinkingChangeSetRepublishes covers obsolete proposal paths.
func TestShrinkingChangeSetRepublishes(t *testing.T) {
	same := true
	prior := ownedProposal()
	prior.Body = bodyWithFiles(testFile, "config/obsolete.yaml")
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, filesEqual: &same, differing: []string{"config/obsolete.yaml"}}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}, receipt: githublib.Receipt{Outcome: "observed"}}
	if err := newTestOptions(git, publisher, &bytes.Buffer{}).Run(context.Background()); err != nil {
		t.Fatalf("Run returned an error: %v", err)
	}
	if len(git.pushes) != 1 || len(publisher.published) != 1 {
		t.Fatalf("shrinking change set pushed=%v published=%d", git.pushes, len(publisher.published))
	}
}

// TestProposalWithoutFileHistoryRepublishes covers an unverified proposal body.
func TestProposalWithoutFileHistoryRepublishes(t *testing.T) {
	same := true
	prior := ownedProposal()
	prior.Body = "previous summary\n" + testMarker + "\n"
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, filesEqual: &same}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}, receipt: githublib.Receipt{Outcome: "observed"}}
	if err := newTestOptions(git, publisher, &bytes.Buffer{}).Run(context.Background()); err != nil {
		t.Fatalf("Run returned an error: %v", err)
	}
	if len(git.pushes) != 1 || len(publisher.published) != 1 {
		t.Fatalf("proposal without history pushed=%v published=%d", git.pushes, len(publisher.published))
	}
}

// TestNewDigestClearsRetryHistory covers a retested proposal with a new digest.
func TestNewDigestClearsRetryHistory(t *testing.T) {
	same := true
	prior := ownedProposal()
	prior.Body = bodyWithFiles(testFile) + "\n\n" + headMarkerPrefix + testTipSHA + " -->"
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, filesEqual: &same, differing: []string{testFile}}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}, receipt: githublib.Receipt{Outcome: "observed"}}
	if err := newTestOptions(git, publisher, &bytes.Buffer{}).Run(context.Background()); err != nil {
		t.Fatalf("Run returned an error: %v", err)
	}
	if len(publisher.published) != 1 {
		t.Fatalf("published %d requests", len(publisher.published))
	}
	if strings.Contains(publisher.published[0].Body, headMarkerPrefix) {
		t.Fatalf("new digest kept the retry marker: %s", publisher.published[0].Body)
	}
}

// TestMovedBaseWithMatchingFilesSkips covers a base advance that leaves the
// bundle files untouched: the branch is not force-pushed.
func TestMovedBaseWithMatchingFilesSkips(t *testing.T) {
	same := true
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "new-base", testTipSHA: "old-base"}, filesEqual: &same}
	publisher := &fakePublisher{open: []githublib.PullRequest{ownedProposal()}}
	options := newTestOptions(git, publisher, &bytes.Buffer{})
	options.ciFor = func(context.Context) (CIReader, error) {
		return fakeCI{ci: githublib.CommitCI{Statuses: []githublib.Status{{Context: "ci/prow/e2e", State: "success"}}}}, nil
	}
	if err := options.Run(context.Background()); !errors.Is(err, ErrUnchanged) {
		t.Fatalf("Run error = %v, want ErrUnchanged", err)
	}
	if len(git.pushes) != 0 || len(publisher.published) != 0 {
		t.Fatalf("moved base pushed=%v published=%d", git.pushes, len(publisher.published))
	}
}

// TestSameChangesGetsEachBaseInItsOwnPosition covers a base that advances after the render was
// prepared: the current base and the preparation base are different commits and must not swap.
func TestSameChangesGetsEachBaseInItsOwnPosition(t *testing.T) {
	const currentBase = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	same := true
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, remoteBase: currentBase, files: []string{testFile}, branchTip: testTipSHA, filesEqual: &same}
	publisher := &fakePublisher{open: []githublib.PullRequest{ownedProposal()}}
	options := newTestOptions(git, publisher, &bytes.Buffer{})
	options.ciFor = func(context.Context) (CIReader, error) {
		return fakeCI{ci: githublib.CommitCI{Statuses: []githublib.Status{{Context: "ci/prow/e2e", State: "success"}}}}, nil
	}
	if err := options.Run(context.Background()); !errors.Is(err, ErrUnchanged) {
		t.Fatalf("Run error = %v, want ErrUnchanged", err)
	}
	got := strings.Join(git.sameChangesArgs, " ")
	want := strings.Join([]string{currentBase, testTipSHA, testBaseSHA, testHeadSHA}, " ")
	if got != want {
		t.Fatalf("SameChanges(base, tip, headBase, head) = %q, want %q", got, want)
	}
}

// TestProposalRetargetedAwayFromBaseIsRejected covers a skip on a moved target.
func TestProposalRetargetedAwayFromBaseIsRejected(t *testing.T) {
	prior := ownedProposal()
	prior.BaseRef = "release"
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "same", testTipSHA: "same"}}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}}
	var out bytes.Buffer
	err := newTestOptions(git, publisher, &out).Run(context.Background())
	if !errors.Is(err, githublib.ErrConflict) {
		t.Fatalf("Run error = %v, want ErrConflict", err)
	}
	if out.Len() != 0 || len(git.pushes) != 0 || len(publisher.published) != 0 {
		t.Fatalf("retargeted proposal wrote receipt=%q pushes=%v published=%d", out.String(), git.pushes, len(publisher.published))
	}
}

// TestSkipReasonsAreNotReportedAsHealthyChecks covers the held and retried paths.
func TestSkipReasonsAreNotReportedAsHealthyChecks(t *testing.T) {
	cases := []struct {
		name   string
		labels []string
		body   string
		want   string
	}{
		{name: "held", labels: []string{"do-not-merge/hold"}, want: "held"},
		{name: "already retested", body: ownedProposal().Body + "\n\n" + headMarkerPrefix + testTipSHA + " -->", want: "already retested"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			prior := ownedProposal()
			prior.Labels = test.labels
			if test.body != "" {
				prior.Body = test.body
			}
			git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "same", testTipSHA: "same"}}
			publisher := &fakePublisher{open: []githublib.PullRequest{prior}}
			var log bytes.Buffer
			options := newTestOptions(git, publisher, &bytes.Buffer{})
			options.log = &log
			options.ciFor = func(context.Context) (CIReader, error) {
				return fakeCI{ci: githublib.CommitCI{Statuses: []githublib.Status{{Context: "ci/prow/e2e", State: "failure"}}}}, nil
			}
			if err := options.Run(context.Background()); !errors.Is(err, ErrUnchanged) {
				t.Fatalf("Run error = %v, want ErrUnchanged", err)
			}
			if !strings.Contains(log.String(), test.want) {
				t.Fatalf("log does not name the reason: %s", log.String())
			}
			if strings.Contains(log.String(), "healthy checks") || strings.Contains(log.String(), "checks are not failing") {
				t.Fatalf("skip claims healthy checks: %s", log.String())
			}
		})
	}
}

// TestHeldProposalFromAPIResponseIsNotPushed covers label evidence end to end.
func TestHeldProposalFromAPIResponseIsNotPushed(t *testing.T) {
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/Azure/ARO-HCP/pulls" {
			writes++
			t.Errorf("unexpected API request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"number": 42,
			"user":   map[string]any{"login": testActor},
			"state":  "open",
			"draft":  false,
			"title":  "Automated - Update component image digests",
			"body":   "digest summary\n" + testMarker,
			"labels": []map[string]any{{"name": "do-not-merge/hold"}},
			"head": map[string]any{
				"ref":  testBranch,
				"sha":  testTipSHA,
				"repo": map[string]any{"full_name": "Azure/ARO-HCP"},
			},
			"base": map[string]any{
				"ref":  "main",
				"repo": map[string]any{"full_name": "Azure/ARO-HCP"},
			},
		}})
	}))
	defer server.Close()
	api := gh.NewClient(server.Client())
	api.BaseURL, _ = url.Parse(server.URL + "/")
	client, err := githublib.NewClient("Azure/ARO-HCP", api)
	if err != nil {
		t.Fatal(err)
	}
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "head-tree", testTipSHA: "tip-tree"}}
	options := newTestOptions(git, &fakePublisher{}, &bytes.Buffer{})
	options.publisherFor = func(context.Context) (Publisher, error) { return client, nil }
	err = options.Run(context.Background())
	if !errors.Is(err, ErrHeld) || !errors.Is(err, ErrUnchanged) {
		t.Fatalf("Run error = %v, want ErrHeld", err)
	}
	if len(git.pushes) != 0 || writes != 0 {
		t.Fatalf("held proposal pushed=%v apiWrites=%d", git.pushes, writes)
	}
}

// TestNilInjectedCIReaderRepublishes exercises the constructor path: a provider
// that yields no reader is unavailable evidence and republishes.
func TestNilInjectedCIReaderRepublishes(t *testing.T) {
	input := Input{
		Repo:          ".",
		Base:          "main",
		BaseCommit:    testBaseSHA,
		HeadRepo:      "Azure/ARO-HCP",
		Branch:        testBranch,
		Title:         "Automated - Update component image digests",
		Marker:        testMarker,
		CommitMessage: "chore: update component image digests",
		GitName:       testActor,
		GitEmail:      "aro-hcp-robot[bot]@users.noreply.github.com",
		Actor:         testActor,
		Paths:         []string{testFile},
		Body:          []byte("digest summary"),
	}
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "same", testTipSHA: "same"}}
	publisher := &fakePublisher{open: []githublib.PullRequest{ownedProposal()}}
	options, err := NewOptions(input,
		WithToken(func(context.Context) (string, error) { return "token", nil }),
		WithWriter(&bytes.Buffer{}),
		WithCIReader(func(context.Context) (CIReader, error) { return nil, nil }),
	)
	if err != nil {
		t.Fatal(err)
	}
	options.git = git.ops()
	options.publisherFor = func(context.Context) (Publisher, error) { return publisher, nil }
	if err := options.Run(context.Background()); err != nil {
		t.Fatalf("nil reader returned an error: %v", err)
	}
	if len(git.pushes) != 1 || len(publisher.published) != 1 {
		t.Fatalf("nil reader pushed=%v published=%d", git.pushes, len(publisher.published))
	}
}

// fakeHoldReleaser records hold-release requests.
type fakeHoldReleaser struct {
	requests []prow.HoldRequest
	err      error
	outcome  string
}

// ReleaseHold records the request and returns the configured outcome.
func (f *fakeHoldReleaser) ReleaseHold(_ context.Context, request prow.HoldRequest) (prow.Result, error) {
	f.requests = append(f.requests, request)
	if f.err != nil {
		return prow.Result{}, f.err
	}
	return prow.Result{Receipt: githublib.Receipt{Outcome: f.outcome}}, nil
}

// fakeHoldCloser records hold-close requests.
type fakeHoldCloser struct {
	requests []prow.CloseRequest
	err      error
	outcome  string
}

// CloseHold records the request and returns the configured outcome.
func (f *fakeHoldCloser) CloseHold(_ context.Context, request prow.CloseRequest) (prow.Result, error) {
	f.requests = append(f.requests, request)
	if f.err != nil {
		return prow.Result{}, f.err
	}
	return prow.Result{Receipt: githublib.Receipt{Outcome: f.outcome}}, nil
}

// TestHeldChangedProposalClosesAsSuperseded covers closing a retry-held stale PR.
func TestHeldChangedProposalClosesAsSuperseded(t *testing.T) {
	prior := ownedProposal()
	prior.Labels = []string{"do-not-merge/hold"}
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "head-tree", testTipSHA: "tip-tree"}}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}}
	closer := &fakeHoldCloser{outcome: "requested"}
	var logs bytes.Buffer
	options := newTestOptions(git, publisher, &bytes.Buffer{})
	options.log = &logs
	options.closerFor = func(context.Context) (HoldCloser, error) { return closer, nil }
	err := options.Run(context.Background())
	if !errors.Is(err, ErrUnchanged) || !errors.Is(err, ErrClosed) {
		t.Fatalf("Run error = %v, want ErrUnchanged and ErrClosed", err)
	}
	if len(closer.requests) != 1 || closer.requests[0].Number != prior.Number || closer.requests[0].ExpectedHead != prior.HeadSHA {
		t.Fatalf("hold close requests = %+v", closer.requests)
	}
	if len(publisher.closed) != 1 || publisher.closed[0] != prior.Number {
		t.Fatalf("closed = %v, want [%d]", publisher.closed, prior.Number)
	}
	if len(publisher.published) != 0 || len(git.pushes) != 0 {
		t.Fatalf("closed run pushed/published: %v/%d", git.pushes, len(publisher.published))
	}
}

// TestHeldChangedProposalStaysOpenWhenCloseRefused covers a human hold refusing closure.
func TestHeldChangedProposalStaysOpenWhenCloseRefused(t *testing.T) {
	prior := ownedProposal()
	prior.Labels = []string{"do-not-merge/hold"}
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "head-tree", testTipSHA: "tip-tree"}}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}}
	closer := &fakeHoldCloser{err: errors.New("human hold cannot be closed")}
	options := newTestOptions(git, publisher, &bytes.Buffer{})
	options.closerFor = func(context.Context) (HoldCloser, error) { return closer, nil }
	err := options.Run(context.Background())
	if !errors.Is(err, ErrUnchanged) || errors.Is(err, ErrClosed) {
		t.Fatalf("Run error = %v, want ErrUnchanged without ErrClosed", err)
	}
	if len(publisher.closed) != 0 {
		t.Fatalf("closed = %v, want none", publisher.closed)
	}
}

// TestHeldProposalRequestsHoldRelease covers the retry-hold release wiring.
func TestHeldProposalRequestsHoldRelease(t *testing.T) {
	prior := ownedProposal()
	prior.Labels = []string{"do-not-merge/hold"}
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "same", testTipSHA: "same"}}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}}
	releaser := &fakeHoldReleaser{outcome: "requested"}
	var log bytes.Buffer
	options := newTestOptions(git, publisher, &bytes.Buffer{})
	options.log = &log
	options.holdsFor = func(context.Context) (HoldReleaser, error) { return releaser, nil }
	if err := options.Run(context.Background()); !errors.Is(err, ErrUnchanged) {
		t.Fatalf("Run error = %v, want ErrUnchanged", err)
	}
	if len(releaser.requests) != 1 || releaser.requests[0].Number != prior.Number || releaser.requests[0].ExpectedHead != prior.HeadSHA {
		t.Fatalf("hold requests = %+v", releaser.requests)
	}
	if !strings.Contains(log.String(), "requested hold release") {
		t.Fatalf("log does not report the request: %s", log.String())
	}
}

// TestHoldReleaseFailureStillSkips covers a refused hold release.
func TestHoldReleaseFailureStillSkips(t *testing.T) {
	prior := ownedProposal()
	prior.Labels = []string{"do-not-merge/hold"}
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "same", testTipSHA: "same"}}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}}
	releaser := &fakeHoldReleaser{err: errors.New("human hold cannot be released")}
	options := newTestOptions(git, publisher, &bytes.Buffer{})
	options.holdsFor = func(context.Context) (HoldReleaser, error) { return releaser, nil }
	if err := options.Run(context.Background()); !errors.Is(err, ErrUnchanged) {
		t.Fatalf("Run error = %v, want ErrUnchanged", err)
	}
	if len(releaser.requests) != 1 {
		t.Fatalf("hold requests = %+v", releaser.requests)
	}
}

// TestNewOptionsInstallsHoldReleaser covers the constructor default.
func TestNewOptionsInstallsHoldReleaser(t *testing.T) {
	options, err := NewOptions(Input{
		Repo:     ".",
		HeadRepo: "Azure/ARO-HCP",
		Actor:    testActor,
	}, WithToken(func(context.Context) (string, error) { return "token", nil }))
	if err != nil {
		t.Fatal(err)
	}
	if options.holdsFor == nil {
		t.Fatal("NewOptions did not install a hold releaser")
	}
	if options.closerFor == nil {
		t.Fatal("NewOptions did not install a hold closer")
	}
}

// TestHeldChangedProposalDoesNotRequestRelease covers a newer digest on a held PR.
func TestHeldChangedProposalDoesNotRequestRelease(t *testing.T) {
	prior := ownedProposal()
	prior.Labels = []string{"do-not-merge/hold"}
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "head-tree", testTipSHA: "tip-tree"}}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}}
	releaser := &fakeHoldReleaser{outcome: "observed"}
	var logs bytes.Buffer
	options := newTestOptions(git, publisher, &bytes.Buffer{})
	options.log = &logs
	options.holdsFor = func(context.Context) (HoldReleaser, error) { return releaser, nil }
	if err := options.Run(context.Background()); !errors.Is(err, ErrUnchanged) {
		t.Fatalf("Run error = %v, want ErrUnchanged", err)
	}
	if len(releaser.requests) != 0 {
		t.Fatalf("changed held proposal requested release: %+v", releaser.requests)
	}
	if !strings.Contains(logs.String(), "its changes differ from the new render") {
		t.Fatalf("log does not give the reason the hold was kept: %q", logs.String())
	}
}

// TestHeldConflictRepublishes covers a held branch that conflicts with the base.
func TestHeldConflictRepublishes(t *testing.T) {
	prior := ownedProposal()
	prior.Labels = []string{"do-not-merge/hold"}
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "same", testTipSHA: "same"}, conflict: true}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}, receipt: githublib.Receipt{Outcome: "observed"}}
	releaser := &fakeHoldReleaser{}
	options := newTestOptions(git, publisher, &bytes.Buffer{})
	options.holdsFor = func(context.Context) (HoldReleaser, error) { return releaser, nil }
	if err := options.Run(context.Background()); err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if len(git.pushes) != 1 || len(publisher.published) != 1 || len(releaser.requests) != 0 {
		t.Fatalf("pushes=%v published=%d releases=%d", git.pushes, len(publisher.published), len(releaser.requests))
	}
}

// TestBranchConflictRepublishes covers a healthy branch that conflicts with the base.
func TestBranchConflictRepublishes(t *testing.T) {
	prior := ownedProposal()
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "same", testTipSHA: "same"}, conflict: true}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}, receipt: githublib.Receipt{Outcome: "observed"}}
	if err := newTestOptions(git, publisher, &bytes.Buffer{}).Run(context.Background()); err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if len(git.pushes) != 1 || len(publisher.published) != 1 {
		t.Fatalf("pushes=%v published=%d", git.pushes, len(publisher.published))
	}
}

// TestHeldUnknownMergeStaysHeld covers a held branch whose merge cannot be checked.
func TestHeldUnknownMergeStaysHeld(t *testing.T) {
	prior := ownedProposal()
	prior.Labels = []string{"do-not-merge/hold"}
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "same", testTipSHA: "same"}, mergeErr: errors.New("merge base unavailable")}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}, receipt: githublib.Receipt{Outcome: "observed"}}
	releaser := &fakeHoldReleaser{}
	options := newTestOptions(git, publisher, &bytes.Buffer{})
	options.holdsFor = func(context.Context) (HoldReleaser, error) { return releaser, nil }
	if err := options.Run(context.Background()); !errors.Is(err, ErrHeld) {
		t.Fatalf("Run error = %v, want ErrHeld", err)
	}
	if len(git.pushes) != 0 || len(publisher.published) != 0 || len(releaser.requests) != 0 {
		t.Fatalf("pushes=%v published=%d releases=%d", git.pushes, len(publisher.published), len(releaser.requests))
	}
}

// TestPreparedHeadConflictsWithAdvancedBase covers a preparation that no longer applies.
func TestPreparedHeadConflictsWithAdvancedBase(t *testing.T) {
	git := &gitRecorder{head: testHeadSHA, baseCommit: testBaseSHA, remoteBase: testTipSHA, files: []string{testFile}, committed: []string{testFile}, preparedConflict: true}
	publisher := &fakePublisher{receipt: githublib.Receipt{Outcome: "observed"}}
	if err := newTestOptions(git, publisher, &bytes.Buffer{}).Run(context.Background()); !errors.Is(err, githublib.ErrConflict) {
		t.Fatalf("Run error = %v, want conflict", err)
	}
	if len(git.pushes) != 0 || len(publisher.published) != 0 {
		t.Fatalf("conflicting preparation pushed %v and published %d", git.pushes, len(publisher.published))
	}
}

// TestUnknownMergeRepublishes covers an unheld branch whose merge cannot be checked.
func TestUnknownMergeRepublishes(t *testing.T) {
	prior := ownedProposal()
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, trees: map[string]string{testHeadSHA: "same", testTipSHA: "same"}, mergeErr: errors.New("merge base unavailable")}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}, receipt: githublib.Receipt{Outcome: "observed"}}
	if err := newTestOptions(git, publisher, &bytes.Buffer{}).Run(context.Background()); err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if len(git.pushes) != 1 || len(publisher.published) != 1 {
		t.Fatalf("pushes=%v published=%d", git.pushes, len(publisher.published))
	}
}

// TestRetireClosesOwnedProposal covers retiring only the branch's own proposal.
func TestRetireClosesOwnedProposal(t *testing.T) {
	input := Input{Repo: ".", Base: "main", HeadRepo: "Azure/ARO-HCP", Actor: "bot", Branch: "bot/image-updater-add-ons", Marker: "<!-- marker -->"}
	owned := func(number int) githublib.PullRequest {
		return githublib.PullRequest{Number: number, Author: input.Actor, HeadRepo: input.HeadRepo, HeadRef: input.Branch, BaseRepo: input.HeadRepo, BaseRef: input.Base, Body: input.Marker}
	}
	publisher := &fakePublisher{open: []githublib.PullRequest{
		owned(1),
		func() githublib.PullRequest { p := owned(2); p.Author = "other"; return p }(),
		func() githublib.PullRequest { p := owned(3); p.HeadRef = "bot/other"; return p }(),
		func() githublib.PullRequest { p := owned(4); p.HeadRepo = "someone/ARO-HCP"; return p }(),
		func() githublib.PullRequest { p := owned(5); p.BaseRepo = "someone/ARO-HCP"; return p }(),
		func() githublib.PullRequest { p := owned(6); p.BaseRef = "release"; return p }(),
		func() githublib.PullRequest { p := owned(7); p.Body = "prefix " + input.Marker; return p }(),
	}}
	closed, err := retire(context.Background(), publisher, input)
	if err != nil || !closed {
		t.Fatalf("retire = %t, err = %v", closed, err)
	}
	if len(publisher.closed) != 1 || publisher.closed[0] != 1 {
		t.Fatalf("closed = %v, want [1]", publisher.closed)
	}
}

// TestHeldStaleConflictRepublishes covers a held branch whose content is stale and conflicts with the base.
func TestHeldStaleConflictRepublishes(t *testing.T) {
	prior := ownedProposal()
	prior.Labels = []string{"do-not-merge/hold"}
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, differing: []string{testFile}, conflict: true}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}, receipt: githublib.Receipt{Outcome: "observed"}}
	releaser := &fakeHoldReleaser{}
	options := newTestOptions(git, publisher, &bytes.Buffer{})
	options.holdsFor = func(context.Context) (HoldReleaser, error) { return releaser, nil }
	if err := options.Run(context.Background()); err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if len(git.pushes) != 1 || len(publisher.published) != 1 || len(releaser.requests) != 0 {
		t.Fatalf("pushes=%v published=%d releases=%d", git.pushes, len(publisher.published), len(releaser.requests))
	}
}

// TestHeldStaleCleanDoesNotClose covers a held branch that merges cleanly and differs from the render.
func TestHeldStaleCleanDoesNotClose(t *testing.T) {
	prior := ownedProposal()
	prior.Labels = []string{"do-not-merge/hold"}
	git := &gitRecorder{committed: []string{testFile}, head: testHeadSHA, baseCommit: testBaseSHA, files: []string{testFile}, branchTip: testTipSHA, differing: []string{testFile}}
	publisher := &fakePublisher{open: []githublib.PullRequest{prior}, receipt: githublib.Receipt{Outcome: "observed"}}
	closer := &fakeHoldCloser{outcome: "requested"}
	options := newTestOptions(git, publisher, &bytes.Buffer{})
	options.closerFor = func(context.Context) (HoldCloser, error) { return closer, nil }
	err := options.Run(context.Background())
	if !errors.Is(err, ErrUnchanged) || !errors.Is(err, ErrClosed) {
		t.Fatalf("Run error = %v, want ErrUnchanged and ErrClosed", err)
	}
	if len(closer.requests) != 1 || len(publisher.closed) != 1 || publisher.closed[0] != prior.Number {
		t.Fatalf("closes: requests=%v closed=%v", closer.requests, publisher.closed)
	}
	if len(git.pushes) != 0 || len(publisher.published) != 0 {
		t.Fatalf("pushes=%v published=%d", git.pushes, len(publisher.published))
	}
}
