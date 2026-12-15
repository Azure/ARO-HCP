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
	"testing"
	"time"

	gh "github.com/google/go-github/v69/github"
)

func TestHasRedundantClose(t *testing.T) {
	body := redundantCloseBody + "\n\n" + CommentMarker(redundantCloseKey, testHead)
	for _, tt := range []struct {
		name, actor, body string
		want              bool
		reopened          bool
	}{
		{name: "recorded request", actor: "robot", body: body, want: true},
		{name: "other commenter", actor: "someone-else", body: body},
		{name: "different command", actor: "robot", body: "/retest\n\n" + CommentMarker(redundantCloseKey, testHead)},
		{name: "request predates reopen", actor: "robot", body: body, reopened: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /repos/owner/repo/issues/7/comments":
					comment := testComment(tt.body)
					comment.User.Login = gh.Ptr(tt.actor)
					respond(t, w, []*gh.IssueComment{comment})
				case "GET /repos/owner/repo/issues/7/events":
					events := []*gh.IssueEvent{}
					if tt.reopened {
						events = append(events, &gh.IssueEvent{Event: gh.Ptr("reopened"), CreatedAt: &gh.Timestamp{Time: time.Unix(1, 0)}})
					}
					respond(t, w, events)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			client, err := client.WithActor("robot")
			if err != nil {
				t.Fatal(err)
			}
			pending, err := client.HasRedundantClose(context.Background(), 7)
			if err != nil || pending != tt.want {
				t.Fatalf("pending=%t want=%t err=%v", pending, tt.want, err)
			}
		})
	}
}

func TestRequestRedundantClose(t *testing.T) {
	for _, retarget := range []bool{false, true} {
		name := "held proposal closes after posting"
		if retarget {
			name = "retargeted proposal receives no comment"
		}
		t.Run(name, func(t *testing.T) {
			const body = "The base branch already contains this image proposal's changes.\n\n/close"
			full := body + "\n\n" + CommentMarker("image-updater/close", testHead)
			writes := 0
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /repos/owner/repo/pulls/7":
					p := testPull()
					p.Labels = []*gh.Label{{Name: gh.Ptr("do-not-merge/hold")}}
					if retarget {
						p.Base.Ref = gh.Ptr("release")
					}
					if writes > 0 {
						p.State = gh.Ptr("closed")
					}
					respond(t, w, p)
				case "GET /repos/owner/repo/issues/7/comments":
					// The same head can be closed again if a maintainer reopens it.
					respond(t, w, []*gh.IssueComment{testComment(full)})
				case "GET /repos/owner/repo/issues/7/events":
					respond(t, w, []*gh.IssueEvent{{Event: gh.Ptr("reopened"), CreatedAt: &gh.Timestamp{Time: time.Unix(1, 0)}}})
				case "POST /repos/owner/repo/issues/7/comments":
					writes++
					var comment gh.IssueComment
					if err := json.NewDecoder(r.Body).Decode(&comment); err != nil || comment.GetBody() != full {
						t.Errorf("unexpected close request: body=%q err=%v", comment.GetBody(), err)
					}
					respond(t, w, testComment(full))
				case "GET /repos/owner/repo/issues/comments/12":
					respond(t, w, testComment(full))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			client, err := client.WithActor("robot")
			if err != nil {
				t.Fatal(err)
			}
			expected, err := pullIdentity(testPull())
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := client.RequestRedundantClose(context.Background(), expected)
			if retarget {
				if !errors.Is(err, ErrConflict) || writes != 0 {
					t.Fatalf("retargeted close: err=%v writes=%d", err, writes)
				}
				return
			}
			if err != nil || receipt.Outcome != "observed" || writes != 1 {
				t.Fatalf("Prow close receipt=%+v err=%v writes=%d", receipt, err, writes)
			}
		})
	}
}

func TestPostCommentRevalidatesStateAndIdentity(t *testing.T) {
	changes := []struct {
		name   string
		mutate func(*gh.PullRequest)
	}{
		{name: "stable"},
		{name: "closed", mutate: func(p *gh.PullRequest) { p.State = gh.Ptr("closed") }},
		{name: "merged", mutate: func(p *gh.PullRequest) { p.Merged = gh.Ptr(true) }},
		{name: "author", mutate: func(p *gh.PullRequest) { p.User.Login = gh.Ptr("other") }},
		{name: "head", mutate: func(p *gh.PullRequest) { p.Head.SHA = gh.Ptr(testBase) }},
		{name: "source-ref", mutate: func(p *gh.PullRequest) { p.Head.Ref = gh.Ptr("other") }},
		{name: "target-ref", mutate: func(p *gh.PullRequest) { p.Base.Ref = gh.Ptr("other") }},
		{name: "source-repository", mutate: func(p *gh.PullRequest) { p.Head.Repo.FullName = gh.Ptr("other/repo") }},
		{name: "target-repository", mutate: func(p *gh.PullRequest) { p.Base.Repo.FullName = gh.Ptr("owner/other") }},
	}
	phases := []struct {
		name      string
		changeAt  int
		duplicate bool
	}{
		{name: "before-write", changeAt: 2},
		{name: "after-write", changeAt: 3},
		{name: "duplicate-before-readback", changeAt: 2, duplicate: true},
		{name: "duplicate-after-readback", changeAt: 3, duplicate: true},
	}
	for _, phase := range phases {
		for _, change := range changes {
			t.Run(phase.name+"/"+change.name, func(t *testing.T) {
				pullReads, writes := 0, 0
				full := "/retest\n\n" + CommentMarker("retest", testHead)
				client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.Method + " " + r.URL.Path {
					case "GET /user":
						respond(t, w, &gh.User{Login: gh.Ptr("robot")})
					case "GET /repos/owner/repo/pulls/7":
						pullReads++
						p := testPull()
						if change.mutate != nil && pullReads >= phase.changeAt {
							change.mutate(p)
						}
						respond(t, w, p)
					case "GET /repos/owner/repo/issues/7/comments":
						comments := []*gh.IssueComment{}
						if phase.duplicate {
							comments = append(comments, testComment(full))
						}
						respond(t, w, comments)
					case "POST /repos/owner/repo/issues/7/comments":
						writes++
						respond(t, w, testComment(full))
					case "GET /repos/owner/repo/issues/comments/12":
						respond(t, w, testComment(full))
					default:
						t.Errorf("unexpected request %s %s", r.Method, r.URL)
						w.WriteHeader(http.StatusNotFound)
					}
				})

				receipt, err := client.PostComment(context.Background(), 7, testHead, "retest", "/retest")
				wantWrites, wantCommentID := 1, int64(12)
				wantOutcome := "observed"
				var wantErr error
				if phase.duplicate {
					wantWrites, wantOutcome = 0, "duplicate"
				}
				if change.mutate != nil {
					if phase.duplicate || phase.changeAt == 2 {
						wantErr, wantWrites, wantOutcome = ErrConflict, 0, "not-applicable"
						if phase.changeAt == 2 {
							wantCommentID = 0
						}
					} else {
						wantErr, wantOutcome = ErrIndeterminate, "indeterminate"
					}
				}
				if !errors.Is(err, wantErr) || writes != wantWrites || receipt.Outcome != wantOutcome || receipt.CommentID != wantCommentID {
					t.Fatalf("receipt=%+v err=%v writes=%d pullReads=%d; want outcome=%s commentID=%d err=%v writes=%d", receipt, err, writes, pullReads, wantOutcome, wantCommentID, wantErr, wantWrites)
				}
				if receipt.Number != 7 || receipt.RequestedHead != testHead || receipt.ObservedHead != testHead || receipt.Author != "robot" || receipt.URL != "https://github.com/owner/repo/pull/7" {
					t.Fatalf("receipt lost original proposal or comment identity: %+v", receipt)
				}
			})
		}
	}
}
