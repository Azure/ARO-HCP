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

package preview

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestDeletePreviewOfClosedPullRequest(t *testing.T) {
	for _, test := range []struct {
		name string
		// state is what GitHub reports for the pull request.
		state pullRequestState
		// stateErr, when set, is the error GitHub reports instead.
		stateErr error
		// isFolderBuilt reports whether the command should reach Grafana.
		isFolderBuilt bool
		wantDeleted   []string
		wantError     string
	}{
		{
			name:          "a closed or merged pull request loses its preview",
			state:         stateClosed,
			isFolderBuilt: true,
			wantDeleted:   []string{"pr-42"},
		},
		{
			name:  "an open pull request keeps its preview",
			state: stateOpen,
		},
		{
			// A pull request can read as absent while GitHub is unreachable,
			// so this command never acts on an absent one.
			name:  "a pull request GitHub no longer holds keeps its preview here",
			state: stateMissing,
		},
		{
			name:      "an unreadable pull request stops the command",
			stateErr:  errors.New("github is unreachable"),
			wantError: "github is unreachable",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			log := &callLog{}
			pulls := &fakePullRequests{
				log:    log,
				states: map[int]pullRequestState{42: test.state},
				errs:   map[int]error{42: test.stateErr},
			}
			comments := &fakeCommentUpdater{log: log}
			folders := &fakeCleanupFolders{log: log}

			isFolderBuilt := false
			buildFolders := func(ctx context.Context) (folderRemover, error) {
				isFolderBuilt = true
				return folders, nil
			}

			opts := buildTestDeleteOptions(t, 42)
			err := opts.deletePreviewOfClosedPullRequest(t.Context(), pulls, comments, buildFolders)

			assertError(t, err, test.wantError)

			if isFolderBuilt != test.isFolderBuilt {
				t.Errorf("reached Grafana = %t, want %t", isFolderBuilt, test.isFolderBuilt)
			}
			if !slices.Equal(folders.deleted, test.wantDeleted) {
				t.Errorf("deleted = %v, want %v", folders.deleted, test.wantDeleted)
			}
		})
	}
}

// TestDeletePreviewUpdatesTheCommentBeforeTheFolderGoes pins the ordering the
// whole design rests on. The folder is the only record that makes a later run
// find the pull request, so the comment has to go first.
func TestDeletePreviewUpdatesTheCommentBeforeTheFolderGoes(t *testing.T) {
	log := &callLog{}
	comments := &fakeCommentUpdater{log: log}
	folders := &fakeCleanupFolders{log: log}

	opts := buildTestDeleteOptions(t, 42)
	if err := opts.deletePreview(t.Context(), folders, comments); err != nil {
		t.Fatalf("deletePreview: %v", err)
	}

	want := []string{"comment(42)", "delete(pr-42)", "comment(42)"}
	if !slices.Equal(log.calls, want) {
		t.Errorf("calls = %v, want %v", log.calls, want)
	}

	if len(comments.bodies) != 2 {
		t.Fatalf("comment bodies = %d, want 2", len(comments.bodies))
	}
	if !strings.Contains(comments.bodies[0], "are being deleted") {
		t.Errorf("first comment = %q, want it to report a deletion in progress", comments.bodies[0])
	}
	if !strings.Contains(comments.bodies[1], "have been deleted") {
		t.Errorf("second comment = %q, want it to report a finished deletion", comments.bodies[1])
	}

	// An unversioned write overwrites freely, which lets a preview creation
	// that is still running put its links back over both bodies above.
	wantVersions := []int64{opts.CommentVersion, opts.CommentVersion}
	if !slices.Equal(comments.versions, wantVersions) {
		t.Errorf("comment versions = %v, want both writes to carry the version %d of this run",
			comments.versions, opts.CommentVersion)
	}
}

// TestDeletePreviewKeepsTheFolderWhenANewerRunHoldsTheComment covers a preview
// creation that outranks this deletion. The comment then shows the links of
// that creation, so deleting the folder would leave them reaching nothing.
func TestDeletePreviewKeepsTheFolderWhenANewerRunHoldsTheComment(t *testing.T) {
	log := &callLog{}
	comments := &fakeCommentUpdater{log: log, outcome: commentSuperseded}
	folders := &fakeCleanupFolders{log: log}

	opts := buildTestDeleteOptions(t, 42)
	err := opts.deletePreview(t.Context(), folders, comments)

	assertError(t, err, "keeping folder \"pr-42\" for a later run")

	if len(folders.deleted) != 0 {
		t.Errorf("deleted = %v, want the folder to survive a comment a newer run holds", folders.deleted)
	}
	want := []string{"comment(42)"}
	if !slices.Equal(log.calls, want) {
		t.Errorf("calls = %v, want %v", log.calls, want)
	}
}

func TestDeletePreviewKeepsTheFolderWhenTheFirstCommentFails(t *testing.T) {
	log := &callLog{}
	comments := &fakeCommentUpdater{log: log, errs: []error{errors.New("github refused the write")}}
	folders := &fakeCleanupFolders{log: log}

	opts := buildTestDeleteOptions(t, 42)
	err := opts.deletePreview(t.Context(), folders, comments)

	assertError(t, err, "keeping folder \"pr-42\" for a later run")

	if len(folders.deleted) != 0 {
		t.Errorf("deleted = %v, want the folder to survive a failed comment update", folders.deleted)
	}
	want := []string{"comment(42)"}
	if !slices.Equal(log.calls, want) {
		t.Errorf("calls = %v, want %v", log.calls, want)
	}
}

func TestDeletePreviewReportsAFailedFolderDelete(t *testing.T) {
	log := &callLog{}
	comments := &fakeCommentUpdater{log: log}
	folders := &fakeCleanupFolders{log: log, deleteErrs: map[string]error{"pr-42": errors.New("grafana refused")}}

	opts := buildTestDeleteOptions(t, 42)
	err := opts.deletePreview(t.Context(), folders, comments)

	assertError(t, err, "grafana refused")

	// The comment still reads "being deleted", and the command reports the
	// failure so that someone runs it again. The second update must not run,
	// because the folder it would report as deleted is still there.
	want := []string{"comment(42)", "delete(pr-42)"}
	if !slices.Equal(log.calls, want) {
		t.Errorf("calls = %v, want %v", log.calls, want)
	}
}

// TestDeletePreviewReportsAFailedFinalComment covers a folder that is gone and
// a comment that still reports the deletion as in progress. The run exits
// non-zero, so that another run repeats the folder delete without effect and
// repairs the comment.
func TestDeletePreviewReportsAFailedFinalComment(t *testing.T) {
	log := &callLog{}
	comments := &fakeCommentUpdater{log: log, errs: []error{nil, errors.New("github refused the write")}}
	folders := &fakeCleanupFolders{log: log}

	opts := buildTestDeleteOptions(t, 42)
	err := opts.deletePreview(t.Context(), folders, comments)

	assertError(t, err, "failed to report this in the preview comment")

	if !slices.Equal(folders.deleted, []string{"pr-42"}) {
		t.Errorf("deleted = %v, want the folder to be gone before the failed report", folders.deleted)
	}
}

// TestDeletePreviewWithoutAPreviewComment covers a pull request the preview job
// never commented on, which happens when it changed no dashboard.
func TestDeletePreviewWithoutAPreviewComment(t *testing.T) {
	log := &callLog{}
	comments := &fakeCommentUpdater{log: log, outcome: commentAbsent}
	folders := &fakeCleanupFolders{log: log}

	opts := buildTestDeleteOptions(t, 42)
	if err := opts.deletePreview(t.Context(), folders, comments); err != nil {
		t.Fatalf("deletePreview: %v", err)
	}

	if !slices.Equal(folders.deleted, []string{"pr-42"}) {
		t.Errorf("deleted = %v, want [pr-42]", folders.deleted)
	}
}

// TestDeletePreviewDryRun checks that no comment is written. The folder command
// makes its own dry run decision, so deleteFolder is still called here.
func TestDeletePreviewDryRun(t *testing.T) {
	log := &callLog{}
	comments := &fakeCommentUpdater{log: log}
	folders := &fakeCleanupFolders{log: log}

	opts := buildTestDeleteOptions(t, 42)
	opts.DryRun = true

	if err := opts.deletePreview(t.Context(), folders, comments); err != nil {
		t.Fatalf("deletePreview: %v", err)
	}

	if len(comments.bodies) != 0 {
		t.Errorf("comment bodies = %v, want none on a dry run", comments.bodies)
	}
	want := []string{"delete(pr-42)"}
	if !slices.Equal(log.calls, want) {
		t.Errorf("calls = %v, want %v", log.calls, want)
	}
}

func TestDeletePreviewReportsAFailedGrafanaConnection(t *testing.T) {
	log := &callLog{}
	pulls := &fakePullRequests{log: log, states: map[int]pullRequestState{42: stateClosed}}
	comments := &fakeCommentUpdater{log: log}

	buildFolders := func(ctx context.Context) (folderRemover, error) {
		return nil, errors.New("grafana is unreachable")
	}

	opts := buildTestDeleteOptions(t, 42)
	err := opts.deletePreviewOfClosedPullRequest(t.Context(), pulls, comments, buildFolders)

	assertError(t, err, "grafana is unreachable")

	if len(comments.bodies) != 0 {
		t.Errorf("comment bodies = %v, want none when Grafana is unreachable", comments.bodies)
	}
}

// assertError checks an error against the text it must carry. An empty want
// means the call had to succeed.
func assertError(t *testing.T, err error, want string) {
	t.Helper()

	if want == "" {
		if err != nil {
			t.Fatalf("got error %v, want success", err)
		}
		return
	}

	if err == nil {
		t.Fatalf("got success, want an error carrying %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to carry %q", err, want)
	}
}
