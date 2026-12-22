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
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	gh "github.com/google/go-github/v69/github"
)

const (
	testMarker = "<!-- grafana-preview -->"
	testBody   = "dashboards are ready"
)

// markedFixture is a stateful fake of the pull request and issue comment endpoints.
type markedFixture struct {
	comments      []*gh.IssueComment
	nextID        int64
	pull          func(read int) *gh.PullRequest
	pullReads     int
	listReads     int
	failEdit      bool
	dropCreates   bool
	deleteGone    bool
	rewriteOnEdit string
	// competitor is a second writer's comment that appears right after this call creates its own.
	competitor *gh.IssueComment
	// afterList runs after each comment list is served, with the 1-based list count.
	afterList func(f *markedFixture, read int)
	created   []int64
	edited    []int64
	deleted   []int64
}

// markedComment builds a comment record that passes the shared evidence checks.
func markedComment(id int64, login, body string) *gh.IssueComment {
	comment := testComment(body)
	comment.ID = gh.Ptr(id)
	comment.User.Login = gh.Ptr(login)
	return comment
}

// bodyOf reads the stored body of one comment.
func (f *markedFixture) bodyOf(id int64) string {
	for _, comment := range f.comments {
		if comment.GetID() == id {
			return comment.GetBody()
		}
	}
	return ""
}

// handler serves the endpoints the upsert uses and rejects everything else.
func (f *markedFixture) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/repos/owner/repo/")
		switch {
		case r.Method == http.MethodGet && path == "pulls/7":
			f.pullReads++
			respond(t, w, f.pull(f.pullReads))
		case r.Method == http.MethodGet && path == "issues/7/comments":
			respond(t, w, append([]*gh.IssueComment{}, f.comments...))
			f.listReads++
			if f.afterList != nil {
				f.afterList(f, f.listReads)
			}
		case r.Method == http.MethodPost && path == "issues/7/comments":
			f.nextID++
			created := markedComment(f.nextID, "robot", decodeCommentBody(t, r))
			f.created = append(f.created, f.nextID)
			if !f.dropCreates {
				f.comments = append(f.comments, created)
				f.addCompetitor()
			}
			w.WriteHeader(http.StatusCreated)
			respond(t, w, created)
		case r.Method == http.MethodGet && strings.HasPrefix(path, "issues/comments/"):
			id := commentIDFrom(t, path)
			for _, comment := range f.comments {
				if comment.GetID() == id {
					respond(t, w, comment)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPatch && strings.HasPrefix(path, "issues/comments/"):
			f.edit(t, w, r, commentIDFrom(t, path))
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "issues/comments/"):
			id := commentIDFrom(t, path)
			f.deleted = append(f.deleted, id)
			f.comments = slices.DeleteFunc(f.comments, func(comment *gh.IssueComment) bool { return comment.GetID() == id })
			if f.deleteGone {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

// addCompetitor stores the second writer's comment with the next ID.
func (f *markedFixture) addCompetitor() {
	if f.competitor == nil {
		return
	}
	f.nextID++
	competitor := *f.competitor
	competitor.ID = gh.Ptr(f.nextID)
	f.comments = append(f.comments, &competitor)
}

// edit applies one comment edit, then lets a competing writer overwrite it when configured.
func (f *markedFixture) edit(t *testing.T, w http.ResponseWriter, r *http.Request, id int64) {
	f.edited = append(f.edited, id)
	if f.failEdit {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	body := decodeCommentBody(t, r)
	for _, comment := range f.comments {
		if comment.GetID() != id {
			continue
		}
		comment.Body = &body
		respond(t, w, comment)
		if f.rewriteOnEdit != "" {
			rewritten := f.rewriteOnEdit
			comment.Body = &rewritten
		}
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

// decodeCommentBody reads the body field of a comment write.
func decodeCommentBody(t *testing.T, r *http.Request) string {
	t.Helper()
	var fields struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
		t.Fatal(err)
	}
	return fields.Body
}

// commentIDFrom parses the trailing comment ID of an issues/comments path.
func commentIDFrom(t *testing.T, path string) int64 {
	t.Helper()
	id, err := strconv.ParseInt(path[strings.LastIndex(path, "/")+1:], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// stablePull serves the same open pull request on every read.
func stablePull(int) *gh.PullRequest { return testPull() }

// versioned renders text the way the library stores it for the given version.
func versioned(text string, version int64) string {
	return text + "\n\n" + testMarker + "\n" + versionLinePrefix(testMarker) + strconv.FormatInt(version, 10) + " -->"
}

// TestUpsertMarkedComment covers create, edit, delete, ownership, pull request state and write failures.
func TestUpsertMarkedComment(t *testing.T) {
	full := testBody + "\n\n" + testMarker
	stale := "old dashboards\n\n" + testMarker
	other := "other writer\n\n" + testMarker
	deletedFork := func(int) *gh.PullRequest {
		p := testPull()
		p.State = gh.Ptr("closed")
		p.Merged = gh.Ptr(true)
		p.Head.Repo = nil
		return p
	}
	tests := []struct {
		name          string
		actor         string
		seed          []*gh.IssueComment
		pull          func(read int) *gh.PullRequest
		version       *int64
		failEdit      bool
		dropCreates   bool
		deleteGone    bool
		rewriteOnEdit string
		competitor    *gh.IssueComment
		afterList     func(f *markedFixture, read int)
		wantOutcome   string
		wantCommentID int64
		wantErr       error
		wantCreated   int
		wantEdited    []int64
		wantDeleted   []int64
		wantBody      map[int64]string
	}{
		{
			name:        "creates the comment when none exists",
			wantOutcome: "created",
			wantCreated: 1,
			wantBody:    map[int64]string{1: full},
		},
		{
			name:          "keeps a comment ID above the 32-bit range in the receipt",
			seed:          []*gh.IssueComment{markedComment(largeGitHubID, "robot", full)},
			wantOutcome:   "unchanged",
			wantCommentID: largeGitHubID,
			wantBody:      map[int64]string{largeGitHubID: full},
		},
		{
			name:        "leaves a matching comment alone without any write",
			seed:        []*gh.IssueComment{markedComment(5, "robot", full)},
			wantOutcome: "unchanged",
			wantBody:    map[int64]string{5: full},
		},
		{
			name:        "edits the oldest comment and deletes newer duplicates",
			seed:        []*gh.IssueComment{markedComment(3, "robot", stale), markedComment(9, "robot", stale)},
			wantOutcome: "updated",
			wantEdited:  []int64{3},
			wantDeleted: []int64{9},
			wantBody:    map[int64]string{3: full},
		},
		{
			name:        "deletes newer duplicates even when the oldest already matches",
			seed:        []*gh.IssueComment{markedComment(3, "robot", full), markedComment(9, "robot", stale)},
			wantOutcome: "unchanged",
			wantDeleted: []int64{9},
			wantBody:    map[int64]string{3: full},
		},
		{
			name:        "never edits or deletes another account's marked comment",
			seed:        []*gh.IssueComment{markedComment(4, "intruder", stale), markedComment(6, "robot", stale)},
			wantOutcome: "updated",
			wantEdited:  []int64{6},
			wantBody:    map[int64]string{4: stale, 6: full},
		},
		{
			name: "accepts a repository name that differs only in case",
			pull: func(int) *gh.PullRequest {
				p := testPull()
				p.Base.Repo.FullName = gh.Ptr("OWNER/Repo")
				return p
			},
			wantOutcome: "created",
			wantCreated: 1,
			wantBody:    map[int64]string{1: full},
		},
		{
			name: "refuses a pull request of a different repository",
			pull: func(int) *gh.PullRequest {
				p := testPull()
				p.Base.Repo.FullName = gh.Ptr("other/repo")
				return p
			},
			wantOutcome: "not-applicable",
			wantErr:     ErrEvidenceIncomplete,
		},
		{
			name:        "creates its own comment next to another account's marker",
			seed:        []*gh.IssueComment{markedComment(4, "intruder", stale)},
			wantOutcome: "created",
			wantCreated: 1,
			wantBody:    map[int64]string{4: stale, 1: full},
		},
		{
			name:        "updates the comment on a merged pull request whose fork was deleted",
			seed:        []*gh.IssueComment{markedComment(5, "robot", stale)},
			pull:        deletedFork,
			wantOutcome: "updated",
			wantEdited:  []int64{5},
			wantBody:    map[int64]string{5: full},
		},
		{
			name: "tolerates a push while the call runs",
			seed: []*gh.IssueComment{markedComment(5, "robot", stale)},
			pull: func(read int) *gh.PullRequest {
				p := testPull()
				p.Head.SHA = gh.Ptr(strings.Repeat(strconv.Itoa(read), 40))
				return p
			},
			wantOutcome: "updated",
			wantEdited:  []int64{5},
			wantBody:    map[int64]string{5: full},
		},
		{
			name:        "a failed edit is indeterminate and deletes nothing",
			seed:        []*gh.IssueComment{markedComment(3, "robot", stale), markedComment(9, "robot", stale)},
			failEdit:    true,
			wantOutcome: "indeterminate",
			wantErr:     ErrIndeterminate,
			wantEdited:  []int64{3},
			wantBody:    map[int64]string{3: stale, 9: stale},
		},
		{
			name:        "a create that never becomes visible is indeterminate",
			dropCreates: true,
			wantOutcome: "indeterminate",
			wantErr:     ErrIndeterminate,
			wantCreated: 1,
		},
		{
			name:        "a matching comment that vanishes before the final read is indeterminate",
			seed:        []*gh.IssueComment{markedComment(5, "robot", full)},
			afterList:   func(f *markedFixture, read int) { f.comments = nil },
			wantOutcome: "indeterminate",
			wantErr:     ErrIndeterminate,
		},
		{
			name: "a newer duplicate that appears after the first read is deleted",
			seed: []*gh.IssueComment{markedComment(5, "robot", full)},
			afterList: func(f *markedFixture, read int) {
				if read == 1 {
					f.comments = append(f.comments, markedComment(20, "robot", other))
				}
			},
			wantOutcome: "unchanged",
			wantDeleted: []int64{20},
			wantBody:    map[int64]string{5: full},
		},
		{
			name:        "reuses its comment when the actor differs only in case",
			actor:       "Robot",
			seed:        []*gh.IssueComment{markedComment(5, "robot", stale)},
			wantOutcome: "updated",
			wantEdited:  []int64{5},
			wantBody:    map[int64]string{5: full},
		},
		{
			name: "a duplicate removed in the final round is verified instead of reported unsettled",
			seed: []*gh.IssueComment{markedComment(5, "robot", full), markedComment(6, "robot", full)},
			afterList: func(f *markedFixture, read int) {
				if read >= 2 && read <= 4 {
					f.comments = append(f.comments, markedComment(int64(5+read), "robot", full))
				}
			},
			wantOutcome: "unchanged",
			wantDeleted: []int64{6, 7, 8, 9},
			wantBody:    map[int64]string{5: full},
		},
		{
			name: "reports unchanged when another writer supplies the intended body before the next read",
			seed: []*gh.IssueComment{markedComment(5, "robot", stale)},
			afterList: func(f *markedFixture, read int) {
				if read == 1 {
					body := full
					f.comments[0].Body = &body
				}
			},
			wantOutcome: "unchanged",
			wantBody:    map[int64]string{5: full},
		},
		{
			name:        "concurrent creators converge on the oldest comment",
			competitor:  markedComment(0, "robot", full),
			wantOutcome: "created",
			wantCreated: 1,
			wantDeleted: []int64{2},
			wantBody:    map[int64]string{1: full},
		},
		{
			name:        "treats a duplicate another writer already deleted as deleted",
			seed:        []*gh.IssueComment{markedComment(3, "robot", full), markedComment(9, "robot", stale)},
			deleteGone:  true,
			wantOutcome: "unchanged",
			wantDeleted: []int64{9},
			wantBody:    map[int64]string{3: full},
		},
		{
			name:          "does not settle while another writer keeps overwriting",
			seed:          []*gh.IssueComment{markedComment(5, "robot", stale)},
			rewriteOnEdit: other,
			wantOutcome:   "indeterminate",
			wantErr:       ErrIndeterminate,
			wantEdited:    []int64{5, 5, 5, 5},
		},
		{
			name:        "keeps a comment that carries a newer version",
			seed:        []*gh.IssueComment{markedComment(5, "robot", versioned("newer dashboards", 5))},
			version:     gh.Ptr(int64(3)),
			wantOutcome: "superseded",
			wantBody:    map[int64]string{5: versioned("newer dashboards", 5)},
		},
		{
			name:        "overwrites a comment that carries an older version",
			seed:        []*gh.IssueComment{markedComment(5, "robot", versioned("older dashboards", 2))},
			version:     gh.Ptr(int64(3)),
			wantOutcome: "updated",
			wantEdited:  []int64{5},
			wantBody:    map[int64]string{5: versioned(testBody, 3)},
		},
		{
			name:        "overwrites an unversioned comment with a versioned one",
			seed:        []*gh.IssueComment{markedComment(5, "robot", stale)},
			version:     gh.Ptr(int64(3)),
			wantOutcome: "updated",
			wantEdited:  []int64{5},
			wantBody:    map[int64]string{5: versioned(testBody, 3)},
		},
		{
			name:        "leaves a comment with the same version and body alone",
			seed:        []*gh.IssueComment{markedComment(5, "robot", versioned(testBody, 3))},
			version:     gh.Ptr(int64(3)),
			wantOutcome: "unchanged",
			wantBody:    map[int64]string{5: versioned(testBody, 3)},
		},
		{
			name: "keeps the highest version when an older job created the newest comment",
			seed: []*gh.IssueComment{
				markedComment(1, "robot", versioned("newer dashboards", 9)),
				markedComment(2, "robot", versioned("older dashboards", 3)),
			},
			version:     gh.Ptr(int64(3)),
			wantOutcome: "superseded",
			wantDeleted: []int64{2},
			wantBody:    map[int64]string{1: versioned("newer dashboards", 9)},
		},
		{
			name: "keeps the oldest comment as survivor and copies the newest version into it",
			seed: []*gh.IssueComment{
				markedComment(1, "robot", versioned("older dashboards", 1)),
				markedComment(2, "robot", versioned("newer dashboards", 9)),
			},
			version:     gh.Ptr(int64(3)),
			wantOutcome: "superseded",
			wantEdited:  []int64{1},
			wantDeleted: []int64{2},
			wantBody:    map[int64]string{1: versioned("newer dashboards", 9)},
		},
		{
			name: "a stale cleanup never deletes the survivor another writer upgraded",
			seed: []*gh.IssueComment{
				markedComment(1, "robot", versioned(testBody, 3)),
				markedComment(2, "robot", versioned(testBody, 3)),
			},
			version: gh.Ptr(int64(3)),
			afterList: func(f *markedFixture, read int) {
				if read == 2 {
					f.comments = []*gh.IssueComment{markedComment(1, "robot", versioned("newer dashboards", 9))}
				}
			},
			wantOutcome: "superseded",
			wantBody:    map[int64]string{1: versioned("newer dashboards", 9)},
		},
		{
			name:        "reuses an unchanged comment that GitHub stored with CRLF line endings",
			seed:        []*gh.IssueComment{markedComment(5, "robot", strings.ReplaceAll(versioned(testBody, 3), "\n", "\r\n"))},
			version:     gh.Ptr(int64(3)),
			wantOutcome: "unchanged",
			wantBody:    map[int64]string{5: strings.ReplaceAll(versioned(testBody, 3), "\n", "\r\n")},
		},
		{
			name:        "keeps a CRLF comment that carries a newer version before more text",
			seed:        []*gh.IssueComment{markedComment(5, "robot", strings.ReplaceAll(versioned("newer dashboards", 9)+"\nedited by hand", "\n", "\r\n"))},
			version:     gh.Ptr(int64(3)),
			wantOutcome: "superseded",
			wantBody:    map[int64]string{5: strings.ReplaceAll(versioned("newer dashboards", 9)+"\nedited by hand", "\n", "\r\n")},
		},
		{
			name:        "updates a stale comment stored with CRLF line endings instead of creating another",
			seed:        []*gh.IssueComment{markedComment(5, "robot", strings.ReplaceAll(versioned("old dashboards", 1), "\n", "\r\n"))},
			version:     gh.Ptr(int64(3)),
			wantOutcome: "updated",
			wantEdited:  []int64{5},
			wantBody:    map[int64]string{5: versioned(testBody, 3)},
		},
		{
			name: "leaves a duplicate that lost its marker between the list and the delete",
			seed: []*gh.IssueComment{markedComment(3, "robot", full), markedComment(9, "robot", stale)},
			afterList: func(f *markedFixture, read int) {
				if read == 2 {
					unrelated := "unrelated text"
					f.comments[1].Body = &unrelated
				}
			},
			wantOutcome: "unchanged",
			wantBody:    map[int64]string{3: full, 9: "unrelated text"},
		},
		{
			name: "leaves a duplicate that gained another marker between the list and the delete",
			seed: []*gh.IssueComment{markedComment(3, "robot", full), markedComment(9, "robot", stale)},
			afterList: func(f *markedFixture, read int) {
				if read == 2 {
					ambiguous := stale + "\n<!-- preview-b -->"
					f.comments[1].Body = &ambiguous
				}
			},
			wantOutcome: "unchanged",
			wantBody:    map[int64]string{3: full, 9: stale + "\n<!-- preview-b -->"},
		},
		{
			name: "leaves a duplicate another account took between the list and the delete",
			seed: []*gh.IssueComment{markedComment(3, "robot", full), markedComment(9, "robot", stale)},
			afterList: func(f *markedFixture, read int) {
				if read == 2 {
					f.comments[1].User.Login = gh.Ptr("intruder")
				}
			},
			wantOutcome: "unchanged",
			wantBody:    map[int64]string{3: full, 9: stale},
		},
		{
			name: "does not delete a duplicate whose body gained a newer version before the delete",
			seed: []*gh.IssueComment{markedComment(3, "robot", versioned(testBody, 3)), markedComment(9, "robot", versioned("older dashboards", 1))},
			afterList: func(f *markedFixture, read int) {
				if read == 2 {
					newer := versioned("newer dashboards", 9)
					f.comments[1].Body = &newer
				}
			},
			version:     gh.Ptr(int64(3)),
			wantOutcome: "superseded",
			wantEdited:  []int64{3},
			wantDeleted: []int64{9},
			wantBody:    map[int64]string{3: versioned("newer dashboards", 9)},
		},
		{
			name: "does not delete a duplicate that is already gone",
			seed: []*gh.IssueComment{markedComment(3, "robot", full), markedComment(9, "robot", stale)},
			afterList: func(f *markedFixture, read int) {
				if read == 2 {
					f.comments = f.comments[:1]
				}
			},
			wantOutcome: "unchanged",
			wantBody:    map[int64]string{3: full},
		},
		{
			name: "does not edit a comment that lost its marker between the list and the edit",
			seed: []*gh.IssueComment{markedComment(5, "robot", stale)},
			afterList: func(f *markedFixture, read int) {
				if read == 2 {
					unrelated := "unrelated text"
					f.comments[0].Body = &unrelated
				}
			},
			wantOutcome: "indeterminate",
			wantErr:     ErrIndeterminate,
			wantBody:    map[int64]string{5: "unrelated text"},
		},
		{
			name: "does not edit a comment another account took between the list and the edit",
			seed: []*gh.IssueComment{markedComment(5, "robot", stale)},
			afterList: func(f *markedFixture, read int) {
				if read == 2 {
					f.comments[0].User.Login = gh.Ptr("intruder")
				}
			},
			wantOutcome: "indeterminate",
			wantErr:     ErrIndeterminate,
			wantBody:    map[int64]string{5: stale},
		},
		{
			name: "prefers a versioned comment over a newer unversioned one",
			seed: []*gh.IssueComment{
				markedComment(1, "robot", versioned("kept dashboards", 5)),
				markedComment(2, "robot", stale),
			},
			version:     gh.Ptr(int64(7)),
			wantOutcome: "updated",
			wantEdited:  []int64{1},
			wantDeleted: []int64{2},
			wantBody:    map[int64]string{1: versioned(testBody, 7)},
		},
		{
			name: "does not overwrite a newer version written between the list and the edit",
			seed: []*gh.IssueComment{markedComment(5, "robot", versioned("older dashboards", 1))},
			afterList: func(f *markedFixture, read int) {
				if read != 2 {
					return
				}
				newer := versioned("newer dashboards", 9)
				f.comments[0].Body = &newer
			},
			version:     gh.Ptr(int64(3)),
			wantOutcome: "superseded",
			wantBody:    map[int64]string{5: versioned("newer dashboards", 9)},
		},
		{
			name:        "a concurrent creator with a newer version wins",
			version:     gh.Ptr(int64(3)),
			competitor:  markedComment(0, "robot", versioned("newer dashboards", 9)),
			wantOutcome: "superseded",
			wantCreated: 1,
			wantEdited:  []int64{1},
			wantDeleted: []int64{2},
			wantBody:    map[int64]string{1: versioned("newer dashboards", 9)},
		},
		{
			name:        "a concurrent creator with an older version is deleted",
			version:     gh.Ptr(int64(3)),
			competitor:  markedComment(0, "robot", versioned("older dashboards", 1)),
			wantOutcome: "created",
			wantCreated: 1,
			wantDeleted: []int64{2},
			wantBody:    map[int64]string{1: versioned(testBody, 3)},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := &markedFixture{
				comments: test.seed, pull: stablePull, failEdit: test.failEdit, dropCreates: test.dropCreates,
				deleteGone: test.deleteGone, rewriteOnEdit: test.rewriteOnEdit, competitor: test.competitor, afterList: test.afterList,
			}
			if test.pull != nil {
				fixture.pull = test.pull
			}
			actor := test.actor
			if actor == "" {
				actor = "robot"
			}
			client, err := testClient(t, fixture.handler(t)).WithActor(actor)
			if err != nil {
				t.Fatal(err)
			}
			var options []MarkedCommentOption
			if test.version != nil {
				options = append(options, WithCommentVersion(*test.version))
			}
			receipt, err := client.UpsertMarkedComment(context.Background(), 7, testMarker, testBody, options...)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("error = %v, want %v", err, test.wantErr)
			}
			if receipt.Outcome != test.wantOutcome {
				t.Fatalf("outcome = %q, want %q", receipt.Outcome, test.wantOutcome)
			}
			if len(fixture.created) != test.wantCreated || !slices.Equal(fixture.edited, test.wantEdited) || !slices.Equal(fixture.deleted, test.wantDeleted) {
				t.Fatalf("created=%v edited=%v deleted=%v, want created=%d edited=%v deleted=%v",
					fixture.created, fixture.edited, fixture.deleted, test.wantCreated, test.wantEdited, test.wantDeleted)
			}
			for id, want := range test.wantBody {
				if got := fixture.bodyOf(id); got != want {
					t.Errorf("comment %d body = %q, want %q", id, got, want)
				}
			}
			if test.wantCommentID != 0 && receipt.CommentID != test.wantCommentID {
				t.Errorf("receipt comment ID = %d, want %d", receipt.CommentID, test.wantCommentID)
			}
			if test.wantErr == nil && receipt.CommentID == 0 {
				t.Errorf("receipt carries no comment ID: %+v", receipt)
			}
		})
	}
}

// TestUpsertMarkedCommentRejectsInvalidInput covers inputs refused before any request.
func TestUpsertMarkedCommentRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name    string
		number  int
		marker  string
		body    string
		version int64
	}{
		{name: "number", number: 0, marker: testMarker, body: testBody},
		{name: "marker without comment syntax", number: 7, marker: "grafana-preview", body: testBody},
		{name: "marker with a newline", number: 7, marker: "<!-- a\nb -->", body: testBody},
		{name: "marker reserved for PostComment", number: 7, marker: "<!-- aro-hcp-github:retest:" + testHead + " -->", body: testBody},
		{name: "empty body", number: 7, marker: testMarker, body: "  \n"},
		{name: "body carries the marker", number: 7, marker: testMarker, body: testBody + "\n" + testMarker},
		{name: "body carries a different marker", number: 7, marker: testMarker, body: testBody + "\n<!-- preview-b -->"},
		{name: "body carries a padded different marker", number: 7, marker: testMarker, body: testBody + "\n  <!-- preview-b -->  "},
		{name: "body carries the version line", number: 7, marker: testMarker, body: testBody + "\n" + versionLinePrefix(testMarker) + "9 -->"},
		{name: "body carries a PostComment marker", number: 7, marker: testMarker, body: testBody + "\n" + CommentMarker("retest", testHead)},
		{name: "negative version", number: 7, marker: testMarker, body: testBody, version: -1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, err := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected request %s %s", r.Method, r.URL)
				w.WriteHeader(http.StatusInternalServerError)
			}).WithActor("robot")
			if err != nil {
				t.Fatal(err)
			}
			var options []MarkedCommentOption
			if test.version != 0 {
				options = append(options, WithCommentVersion(test.version))
			}
			receipt, err := client.UpsertMarkedComment(context.Background(), test.number, test.marker, test.body, options...)
			if err == nil || receipt.Outcome != "not-applicable" {
				t.Fatalf("receipt = %+v, error = %v", receipt, err)
			}
		})
	}
}

// TestUpsertMarkedCommentLeavesAmbiguousCommentsAlone covers a stored comment that carries two markers.
func TestUpsertMarkedCommentLeavesAmbiguousCommentsAlone(t *testing.T) {
	const otherMarker = "<!-- preview-b -->"
	ambiguous := "shared\n\n" + testMarker + "\n" + otherMarker
	fixture := &markedFixture{comments: []*gh.IssueComment{markedComment(5, "robot", ambiguous)}, pull: stablePull}
	client, err := testClient(t, fixture.handler(t)).WithActor("robot")
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{testMarker, otherMarker} {
		receipt, err := client.UpsertMarkedComment(context.Background(), 7, marker, testBody)
		if err != nil || receipt.Outcome != "created" {
			t.Fatalf("marker %s: receipt = %+v, error = %v", marker, receipt, err)
		}
	}
	if len(fixture.edited) != 0 || len(fixture.deleted) != 0 {
		t.Fatalf("an ambiguous comment was changed: edited=%v deleted=%v", fixture.edited, fixture.deleted)
	}
	if got := fixture.bodyOf(5); got != ambiguous {
		t.Fatalf("ambiguous comment body = %q, want it untouched", got)
	}
}

// TestUpdateMarkedComment covers the cleanup case: the comment that reports
// what an earlier run announced must update that announcement, and must never
// be the first comment on the pull request.
func TestUpdateMarkedComment(t *testing.T) {
	stale := "old dashboards\n\n" + testMarker
	full := testBody + "\n\n" + testMarker

	for _, test := range []struct {
		name string
		seed []*gh.IssueComment
		// wantOutcome is what the receipt reports, and wantEdited is the
		// comment the call rewrote.
		wantOutcome string
		wantEdited  []int64
		wantBody    map[int64]string
	}{
		{
			name:        "a pull request that carries the comment has it updated",
			seed:        []*gh.IssueComment{markedComment(5, "robot", stale)},
			wantOutcome: "updated",
			wantEdited:  []int64{5},
			wantBody:    map[int64]string{5: full},
		},
		{
			name:        "a pull request that carries no comment keeps none",
			wantOutcome: OutcomeAbsent,
		},
		{
			// The marker is public, so anyone can open a comment with it. A
			// comment the acting account did not write is not the comment of
			// an earlier run, and writing into it would put this text in a
			// comment a person can edit afterwards.
			name:        "a comment another account wrote is not updated",
			seed:        []*gh.IssueComment{markedComment(5, "person", stale)},
			wantOutcome: OutcomeAbsent,
			wantBody:    map[int64]string{5: stale},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := &markedFixture{comments: test.seed, pull: stablePull}
			client, err := testClient(t, fixture.handler(t)).WithActor("robot")
			if err != nil {
				t.Fatal(err)
			}

			receipt, err := client.UpdateMarkedComment(context.Background(), 7, testMarker, testBody)
			if err != nil {
				t.Fatalf("UpdateMarkedComment: %v", err)
			}
			if receipt.Outcome != test.wantOutcome {
				t.Errorf("outcome = %q, want %q", receipt.Outcome, test.wantOutcome)
			}
			if len(fixture.created) != 0 {
				t.Errorf("a call that may not create created the comments %v", fixture.created)
			}
			if !slices.Equal(fixture.edited, test.wantEdited) {
				t.Errorf("edited = %v, want %v", fixture.edited, test.wantEdited)
			}
			if len(fixture.deleted) != 0 {
				t.Errorf("a call that may not create deleted the comments %v", fixture.deleted)
			}
			for id, want := range test.wantBody {
				if got := fixture.bodyOf(id); got != want {
					t.Errorf("comment %d body = %q, want %q", id, got, want)
				}
			}
		})
	}
}
