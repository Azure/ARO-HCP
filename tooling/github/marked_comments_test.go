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
	comments    []*gh.IssueComment
	nextID      int64
	pull        func(read int) *gh.PullRequest
	pullReads   int
	failEdit    bool
	dropCreates bool
	created     []int64
	edited      []int64
	deleted     []int64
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
		case r.Method == http.MethodPost && path == "issues/7/comments":
			f.nextID++
			created := markedComment(f.nextID, "robot", decodeCommentBody(t, r))
			f.created = append(f.created, f.nextID)
			if !f.dropCreates {
				f.comments = append(f.comments, created)
			}
			w.WriteHeader(http.StatusCreated)
			respond(t, w, created)
		case r.Method == http.MethodPatch && strings.HasPrefix(path, "issues/comments/"):
			id := commentIDFrom(t, path)
			f.edited = append(f.edited, id)
			if f.failEdit {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			body := decodeCommentBody(t, r)
			for _, comment := range f.comments {
				if comment.GetID() == id {
					comment.Body = &body
					respond(t, w, comment)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "issues/comments/"):
			id := commentIDFrom(t, path)
			f.deleted = append(f.deleted, id)
			f.comments = slices.DeleteFunc(f.comments, func(comment *gh.IssueComment) bool { return comment.GetID() == id })
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}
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

// TestUpsertMarkedComment covers create, edit, delete, ownership, pull request state and write failures.
func TestUpsertMarkedComment(t *testing.T) {
	full := testBody + "\n\n" + testMarker
	stale := "old dashboards\n\n" + testMarker
	tests := []struct {
		name        string
		seed        []*gh.IssueComment
		pull        func(read int) *gh.PullRequest
		failEdit    bool
		dropCreates bool
		wantOutcome string
		wantErr     error
		wantCreated int
		wantEdited  []int64
		wantDeleted []int64
		wantBody    map[int64]string
	}{
		{
			name:        "creates the comment when none exists",
			wantOutcome: "created",
			wantCreated: 1,
			wantBody:    map[int64]string{1: full},
		},
		{
			name:        "leaves a matching comment alone without any write",
			seed:        []*gh.IssueComment{markedComment(5, "robot", full)},
			wantOutcome: "unchanged",
			wantBody:    map[int64]string{5: full},
		},
		{
			name:        "edits the newest comment and deletes older duplicates",
			seed:        []*gh.IssueComment{markedComment(3, "robot", stale), markedComment(9, "robot", stale)},
			wantOutcome: "updated",
			wantEdited:  []int64{9},
			wantDeleted: []int64{3},
			wantBody:    map[int64]string{9: full},
		},
		{
			name:        "deletes older duplicates even when the newest already matches",
			seed:        []*gh.IssueComment{markedComment(3, "robot", stale), markedComment(9, "robot", full)},
			wantOutcome: "unchanged",
			wantDeleted: []int64{3},
			wantBody:    map[int64]string{9: full},
		},
		{
			name:        "never edits or deletes another account's marked comment",
			seed:        []*gh.IssueComment{markedComment(4, "intruder", stale), markedComment(6, "robot", stale)},
			wantOutcome: "updated",
			wantEdited:  []int64{6},
			wantBody:    map[int64]string{4: stale, 6: full},
		},
		{
			name:        "creates its own comment next to another account's marker",
			seed:        []*gh.IssueComment{markedComment(4, "intruder", stale)},
			wantOutcome: "created",
			wantCreated: 1,
			wantBody:    map[int64]string{4: stale, 1: full},
		},
		{
			name: "updates the comment on a merged pull request",
			seed: []*gh.IssueComment{markedComment(5, "robot", stale)},
			pull: func(int) *gh.PullRequest {
				p := testPull()
				p.State = gh.Ptr("closed")
				p.Merged = gh.Ptr(true)
				return p
			},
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
			wantEdited:  []int64{9},
			wantBody:    map[int64]string{3: stale, 9: stale},
		},
		{
			name:        "a create that never becomes visible is indeterminate",
			dropCreates: true,
			wantOutcome: "indeterminate",
			wantErr:     ErrIndeterminate,
			wantCreated: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := &markedFixture{comments: test.seed, nextID: 0, pull: stablePull, failEdit: test.failEdit, dropCreates: test.dropCreates}
			if test.pull != nil {
				fixture.pull = test.pull
			}
			client, err := testClient(t, fixture.handler(t)).WithActor("robot")
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := client.UpsertMarkedComment(context.Background(), 7, testMarker, testBody)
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
			if test.wantErr == nil && receipt.CommentID == 0 {
				t.Errorf("receipt carries no comment ID: %+v", receipt)
			}
		})
	}
}

// TestUpsertMarkedCommentRejectsInvalidInput covers inputs refused before any request.
func TestUpsertMarkedCommentRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name   string
		number int
		marker string
		body   string
	}{
		{name: "number", number: 0, marker: testMarker, body: testBody},
		{name: "marker without comment syntax", number: 7, marker: "grafana-preview", body: testBody},
		{name: "marker with a newline", number: 7, marker: "<!-- a\nb -->", body: testBody},
		{name: "marker reserved for PostComment", number: 7, marker: "<!-- aro-hcp-github:retest:" + testHead + " -->", body: testBody},
		{name: "empty body", number: 7, marker: testMarker, body: "  \n"},
		{name: "body carries the marker", number: 7, marker: testMarker, body: testBody + "\n" + testMarker},
		{name: "body carries a PostComment marker", number: 7, marker: testMarker, body: testBody + "\n" + CommentMarker("retest", testHead)},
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
			receipt, err := client.UpsertMarkedComment(context.Background(), test.number, test.marker, test.body)
			if err == nil || receipt.Outcome != "not-applicable" {
				t.Fatalf("receipt = %+v, error = %v", receipt, err)
			}
		})
	}
}
