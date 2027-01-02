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
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	gh "github.com/google/go-github/v69/github"
)

const testHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const testBase = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// TestClient constructs an entirely local API fixture.
func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	api := gh.NewClient(server.Client())
	api.BaseURL, _ = url.Parse(server.URL + "/")
	client, err := NewClient("owner/repo", api)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// TestPull supplies complete typed pull-request identity metadata.
func testPull() *gh.PullRequest {
	return &gh.PullRequest{Number: gh.Ptr(7), User: &gh.User{Login: gh.Ptr("robot")}, State: gh.Ptr("open"), Draft: gh.Ptr(true), Merged: gh.Ptr(false), Title: gh.Ptr("title"), Body: gh.Ptr("body\n<!-- owned -->"), Labels: []*gh.Label{{Name: gh.Ptr("area/tooling")}}, Head: &gh.PullRequestBranch{Ref: gh.Ptr("update"), SHA: gh.Ptr(testHead), Repo: &gh.Repository{FullName: gh.Ptr("owner/repo")}}, Base: &gh.PullRequestBranch{Ref: gh.Ptr("main"), SHA: gh.Ptr(testBase), Repo: &gh.Repository{FullName: gh.Ptr("owner/repo")}}}
}

// testWriterClient returns a client whose writer and reader share one API
// endpoint, for exercising trusted write paths in tests.
func testWriterClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	api := gh.NewClient(server.Client())
	api.BaseURL, _ = url.Parse(server.URL + "/")
	client, err := NewClient("owner/repo", api)
	if err != nil {
		t.Fatal(err)
	}
	client, err = client.WithWriter(api)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// TestListedPull omits detail-only merge state from a complete list record.
func testListedPull(p *gh.PullRequest) *gh.PullRequest {
	clone := *p
	clone.Merged = nil
	return &clone
}

// TestComment supplies a complete typed comment record.
func testComment(body string) *gh.IssueComment {
	stamp := gh.Timestamp{}
	return &gh.IssueComment{ID: gh.Ptr(int64(12)), User: &gh.User{Login: gh.Ptr("robot")}, Body: &body, CreatedAt: &stamp, UpdatedAt: &stamp}
}

// Respond writes a typed local fixture as JSON.
func respond(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	if p, ok := v.(*gh.PullRequest); ok {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err = json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		if p.Labels != nil {
			fields["labels"] = p.Labels
		}
		v = fields
	}
	if p, ok := v.(*gh.ListCheckRunsResults); ok {
		v = map[string]any{"total_count": p.Total, "check_runs": p.CheckRuns}
	}
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Error(err)
	}
}

// TestSnapshotPagesLatestChecksAndHeadRace verifies complete ordered evidence and rejects a moved head.
func TestSnapshotPagesLatestChecksAndHeadRace(t *testing.T) {
	for _, race := range []bool{false, true} {
		t.Run(fmt.Sprint(race), func(t *testing.T) {
			pullReads := 0
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/owner/repo/pulls/7":
					p := testPull()
					pullReads++
					if race && pullReads > 1 {
						p.Head.SHA = gh.Ptr(testBase)
					}
					respond(t, w, p)
				case "/repos/owner/repo/pulls/7/commits":
					if r.URL.Query().Get("page") == "1" {
						w.Header().Set("Link", fmt.Sprintf("<http://%s%s?page=2>; rel=\"next\"", r.Host, r.URL.Path))
						respond(t, w, []*gh.RepositoryCommit{{SHA: gh.Ptr(testBase), Author: &gh.User{Login: gh.Ptr("first-author"), Type: gh.Ptr("User")}, Commit: &gh.Commit{Committer: &gh.CommitAuthor{Date: &gh.Timestamp{Time: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)}}}}})
						return
					}
					respond(t, w, []*gh.RepositoryCommit{{SHA: gh.Ptr(testHead), Author: &gh.User{Login: gh.Ptr("head-author"), Type: gh.Ptr("Bot")}, Commit: &gh.Commit{Committer: &gh.CommitAuthor{Date: &gh.Timestamp{Time: time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)}}}}})
				case "/repos/owner/repo/issues/7/comments":
					if r.URL.Query().Get("page") == "1" {
						w.Header().Set("Link", fmt.Sprintf("<http://%s%s?page=2>; rel=\"next\"", r.Host, r.URL.Path))
						respond(t, w, []*gh.IssueComment{testComment("one")})
					} else {
						v := testComment("two")
						v.ID = gh.Ptr(int64(13))
						respond(t, w, []*gh.IssueComment{v})
					}
				case "/repos/owner/repo/issues/7/events":
					respond(t, w, []*gh.IssueEvent{})
				case "/repos/owner/repo/commits/" + testHead + "/statuses":
					respond(t, w, []*gh.RepoStatus{})
				case "/repos/owner/repo/commits/" + testHead + "/check-runs":
					checks := []*gh.CheckRun{
						{ID: gh.Ptr(int64(1)), Name: gh.Ptr("verify"), HeadSHA: gh.Ptr(testHead), Status: gh.Ptr("completed"), Conclusion: gh.Ptr("failure")},
						{ID: gh.Ptr(int64(2)), Name: gh.Ptr("verify"), HeadSHA: gh.Ptr(testHead), Status: gh.Ptr("completed"), Conclusion: gh.Ptr("success")},
					}
					if r.URL.Query().Get("filter") == "latest" {
						checks = checks[1:]
					}
					respond(t, w, &gh.ListCheckRunsResults{Total: gh.Ptr(len(checks)), CheckRuns: checks})
				default:
					t.Errorf("unexpected %s", r.URL)
					w.WriteHeader(404)
				}
			})
			snapshot, err := client.Snapshot(context.Background(), 7, testHead)
			if race {
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("want head conflict, got %v", err)
				}
				return
			}
			if err != nil || len(snapshot.Comments) != 2 || len(snapshot.Checks) != 1 || snapshot.Checks[0].Conclusion != "success" {
				t.Fatalf("snapshot %+v: %v", snapshot, err)
			}
			if len(snapshot.Commits) != 2 || len(snapshot.CommitDetails) != 2 {
				t.Fatalf("incomplete commit evidence: %+v", snapshot)
			}
			for index, expected := range []struct{ sha, author, kind string }{
				{testBase, "first-author", "User"},
				{testHead, "head-author", "Bot"},
			} {
				commit := snapshot.CommitDetails[index]
				if commit == nil || commit.GetSHA() != expected.sha || snapshot.Commits[index] != expected.sha || commit.GetAuthor().GetLogin() != expected.author || commit.GetAuthor().GetType() != expected.kind {
					t.Fatalf("commit %d evidence: %+v, want %+v", index, commit, expected)
				}
			}
		})
	}
}

func TestPostCommentVerifiedAndDeduplicated(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			writes := 0
			full := "/retest\n\n" + CommentMarker("retest", testHead)
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					respond(t, w, &gh.User{Login: gh.Ptr("robot")})
				case "/repos/owner/repo/pulls/7":
					respond(t, w, testPull())
				case "/repos/owner/repo/issues/7/comments":
					if r.Method == "POST" {
						writes++
						var v gh.IssueComment
						if json.NewDecoder(r.Body).Decode(&v) != nil || v.GetBody() != full {
							t.Error("wrong comment body")
						}
						respond(t, w, testComment(full))
					} else if existing {
						respond(t, w, []*gh.IssueComment{testComment(full)})
					} else {
						respond(t, w, []*gh.IssueComment{})
					}
				case "/repos/owner/repo/issues/comments/12":
					respond(t, w, testComment(full))
				default:
					t.Errorf("unexpected %s", r.URL)
					w.WriteHeader(404)
				}
			})
			receipt, err := client.PostComment(context.Background(), 7, testHead, "retest", "/retest")
			if err != nil || receipt.CommentID != 12 || receipt.Author != "robot" {
				t.Fatalf("%+v %v", receipt, err)
			}
			if existing && writes != 0 || !existing && writes != 1 {
				t.Fatalf("writes %d", writes)
			}
		})
	}
}

func TestCommentLostWriteIsIndeterminate(t *testing.T) {
	writes := 0
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			respond(t, w, &gh.User{Login: gh.Ptr("robot")})
		case "/repos/owner/repo/pulls/7":
			respond(t, w, testPull())
		case "/repos/owner/repo/issues/7/comments":
			if r.Method == "POST" {
				writes++
				w.WriteHeader(502)
			} else {
				respond(t, w, []*gh.IssueComment{})
			}
		default:
			w.WriteHeader(404)
		}
	})
	receipt, err := client.PostComment(context.Background(), 7, testHead, "x", "/retest")
	if !errors.Is(err, ErrIndeterminate) || receipt.Outcome != "indeterminate" || writes != 1 {
		t.Fatalf("%+v %v writes=%d", receipt, err, writes)
	}
}

func TestRejectPartialPullAndNullPage(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) { respond(t, w, &gh.PullRequest{Number: gh.Ptr(7)}) })
	if _, err := client.PullRequest(context.Background(), 7); !errors.Is(err, ErrEvidenceIncomplete) {
		t.Fatal(err)
	}
	_, err := paginate(func(*gh.ListOptions) ([]int, *gh.Response, error) { return nil, &gh.Response{}, nil })
	if !errors.Is(err, ErrEvidenceIncomplete) {
		t.Fatal(err)
	}
}

// TestPullRequestReportsAnAbsentPullRequest covers a cleanup that must tell an
// absent pull request from a failed read: it deletes what belongs to the first
// and keeps what belongs to the second.
func TestPullRequestReportsAnAbsentPullRequest(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	_, err := client.PullRequest(context.Background(), 7)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("PullRequest error = %v, want ErrNotFound", err)
	}
	if errors.Is(err, ErrEvidenceIncomplete) {
		t.Error("an absent pull request must not read as incomplete evidence")
	}
}

// TestPullRequestKeepsOtherFailuresUnwrapped pins that only 404 gained a
// sentinel. A different failure must not read as an absent pull request.
func TestPullRequestKeepsOtherFailuresUnwrapped(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	for name, read := range map[string]func() error{
		"PullRequest": func() error {
			_, err := client.PullRequest(context.Background(), 7)
			return err
		},
		"PullRequestState": func() error {
			_, err := client.PullRequestState(context.Background(), 7)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := read()
			if err == nil {
				t.Fatalf("%s succeeded, want an error", name)
			}
			if errors.Is(err, ErrNotFound) {
				t.Errorf("error = %v, want a server failure not to read as an absent pull request", err)
			}
		})
	}
}

// TestPullRequestState covers the read a cleanup makes. It takes the state
// alone, so that it also reads the pull requests whose complete identity
// PullRequest refuses.
func TestPullRequestState(t *testing.T) {
	closedPull := func() *gh.PullRequest {
		p := testPull()
		p.State = gh.Ptr("closed")
		return p
	}
	for _, test := range []struct {
		name string
		// pull is the record GitHub answers with, and status replaces it with
		// a bare status code when it is set.
		pull    func() *gh.PullRequest
		status  int
		want    string
		wantErr error
	}{
		{name: "an open pull request", pull: testPull, want: "open"},
		{name: "a closed pull request", pull: closedPull, want: "closed"},
		{
			// GitHub reports "closed" for a merged pull request, and gives the
			// merge apart in a field a caller of this method does not read.
			name: "a merged pull request reads as closed",
			pull: func() *gh.PullRequest {
				p := closedPull()
				p.Merged = gh.Ptr(true)
				return p
			},
			want: "closed",
		},
		{
			// This is the case PullRequest refuses, and the reason this method
			// exists: a closed pull request whose source fork is deleted keeps
			// no source identity, and a cleanup still has to read its state.
			name: "a pull request whose source fork is gone",
			pull: func() *gh.PullRequest {
				p := closedPull()
				p.Head.Repo = nil
				return p
			},
			want: "closed",
		},
		{name: "a pull request GitHub no longer holds", status: http.StatusNotFound, wantErr: ErrNotFound},
		{
			name: "a pull request of another repository",
			pull: func() *gh.PullRequest {
				p := testPull()
				p.Base.Repo = &gh.Repository{FullName: gh.Ptr("other/repo")}
				return p
			},
			wantErr: ErrEvidenceIncomplete,
		},
		{
			name: "a state this library does not know",
			pull: func() *gh.PullRequest {
				p := testPull()
				p.State = gh.Ptr("archived")
				return p
			},
			wantErr: ErrEvidenceIncomplete,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if test.status != 0 {
					w.WriteHeader(test.status)
					return
				}
				respond(t, w, test.pull())
			})

			got, err := client.PullRequestState(context.Background(), 7)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("error = %v, want %v", err, test.wantErr)
			}
			if got != test.want {
				t.Errorf("state = %q, want %q", got, test.want)
			}
		})
	}
}

// TestPullRequestStateRejectsAnInvalidNumber covers the number the method
// refuses before it reaches GitHub.
func TestPullRequestStateRejectsAnInvalidNumber(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusInternalServerError)
	})

	if _, err := client.PullRequestState(context.Background(), 0); err == nil {
		t.Error("PullRequestState accepted the number 0, want an error")
	}
}

// TestPullRequestLifecycle covers the read a sweep makes, which measures an
// age from the close and therefore needs the close time to be there.
func TestPullRequestLifecycle(t *testing.T) {
	closedAt := time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)
	for _, test := range []struct {
		name string
		// pull is the record GitHub answers with, and status replaces it with
		// a bare status code when it is set.
		pull         func() *gh.PullRequest
		status       int
		want         string
		wantClosedAt time.Time
		wantErr      error
	}{
		{name: "an open pull request carries no close time", pull: testPull, want: "open"},
		{
			name: "a closed pull request carries its close time",
			pull: func() *gh.PullRequest {
				p := testPull()
				p.State = gh.Ptr("closed")
				p.ClosedAt = &gh.Timestamp{Time: closedAt}
				return p
			},
			want:         "closed",
			wantClosedAt: closedAt,
		},
		{
			// GitHub sets closed_at on a merged pull request too, so the sweep
			// measures the same age whether it closed or merged.
			name: "a merged pull request carries its close time",
			pull: func() *gh.PullRequest {
				p := testPull()
				p.State = gh.Ptr("closed")
				p.Merged = gh.Ptr(true)
				p.ClosedAt = &gh.Timestamp{Time: closedAt}
				p.MergedAt = &gh.Timestamp{Time: closedAt}
				return p
			},
			want:         "closed",
			wantClosedAt: closedAt,
		},
		{
			// Without the close time there is no age to measure, and the zero
			// time would read as a close long ago. Refuse the read instead.
			name: "a closed pull request with no close time",
			pull: func() *gh.PullRequest {
				p := testPull()
				p.State = gh.Ptr("closed")
				return p
			},
			wantErr: ErrEvidenceIncomplete,
		},
		{name: "a pull request GitHub no longer holds", status: http.StatusNotFound, wantErr: ErrNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if test.status != 0 {
					w.WriteHeader(test.status)
					return
				}
				respond(t, w, test.pull())
			})

			got, err := client.PullRequestLifecycle(context.Background(), 7)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("error = %v, want %v", err, test.wantErr)
			}
			if got.State != test.want {
				t.Errorf("state = %q, want %q", got.State, test.want)
			}
			if !got.ClosedAt.Equal(test.wantClosedAt) {
				t.Errorf("closedAt = %v, want %v", got.ClosedAt, test.wantClosedAt)
			}
		})
	}
}

func TestPaginationRejectsMissingOrRepeatedPages(t *testing.T) {
	for name, next := range map[string]int{"cycle": 1, "skipped": 3} {
		t.Run(name, func(t *testing.T) {
			_, err := paginate(func(*gh.ListOptions) ([]int, *gh.Response, error) {
				return []int{1}, &gh.Response{NextPage: next}, nil
			})
			if !errors.Is(err, ErrEvidenceIncomplete) {
				t.Fatal(err)
			}
		})
	}
}

func TestPublicationRejectsAmbiguityAndChecksAllFiles(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		t.Run(fmt.Sprint(ambiguous), func(t *testing.T) {
			writes := 0
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					writes++
					t.Error("unexpected mutation")
				}
				switch {
				case r.URL.Path == "/user":
					respond(t, w, &gh.User{Login: gh.Ptr("robot")})
				case strings.HasPrefix(r.URL.Path, "/repos/owner/repo/branches/"):
					sha := testHead
					if strings.HasSuffix(r.URL.Path, "/main") {
						sha = testBase
					}
					respond(t, w, &gh.Branch{Commit: &gh.RepositoryCommit{SHA: &sha}})
				case r.URL.Path == "/repos/owner/repo/pulls":
					items := []*gh.PullRequest{testListedPull(testPull())}
					if ambiguous {
						other := testListedPull(testPull())
						other.Number = gh.Ptr(8)
						items = append(items, other)
					}
					respond(t, w, items)
				case r.URL.Path == "/repos/owner/repo/pulls/7" || r.URL.Path == "/repos/owner/repo/pulls/8":
					p := testPull()
					if strings.HasSuffix(r.URL.Path, "/8") {
						p.Number = gh.Ptr(8)
					}
					respond(t, w, p)
				case r.URL.Path == "/repos/owner/repo/pulls/7/files":
					if r.URL.Query().Get("page") == "1" {
						w.Header().Set("Link", fmt.Sprintf("<http://%s%s?page=2>; rel=\"next\"", r.Host, r.URL.Path))
						respond(t, w, []*gh.CommitFile{{Filename: gh.Ptr("expected")}})
					} else {
						respond(t, w, []*gh.CommitFile{{Filename: gh.Ptr("unexpected")}})
					}
				default:
					t.Errorf("unexpected %s", r.URL)
					w.WriteHeader(404)
				}
			})
			_, err := client.Publish(context.Background(), PublicationRequest{HeadRepository: "owner/repo", HeadRef: "update", ExpectedHead: testHead, BaseRef: "main", ExpectedBase: testBase, Actor: "robot", Marker: "<!-- owned -->", Title: "title", Body: "body\n<!-- owned -->", ExpectedFiles: []string{"expected"}})
			if !errors.Is(err, ErrConflict) || writes != 0 {
				t.Fatalf("err=%v writes=%d", err, writes)
			}
		})
	}
}

// TestPublicationReadinessIsExplicitAndExistingReadinessIsPreserved checks readiness and moving-base create guards.
func TestPublicationReadinessIsExplicitAndExistingReadinessIsPreserved(t *testing.T) {
	const footer = "\n\n> Generated by [GitHub Actions workflow run](https://github.com/owner/repo/actions/runs/"
	cases := []struct {
		name                    string
		existing, ready, draft  bool
		createError             int
		acceptedOnError         bool
		allowAdvance            bool
		baseBefore, baseAfter   string
		advanceBeforeCreate     bool
		rejectBaseAfter         bool
		compareStatus           string
		recordRun               bool
		running, runRepo, runID string
		priorFooter, wantFooter string
	}{
		{name: "default draft", draft: true},
		{name: "creation records the workflow run", ready: true, recordRun: true, running: "true", runRepo: "OWNER/repo", runID: "42", wantFooter: footer + "42)."},
		{name: "local creation has no run", ready: true, recordRun: true, runRepo: "owner/repo", runID: "42"},
		{name: "another repository is not the origin", ready: true, recordRun: true, running: "true", runRepo: "someone/fork", runID: "42"},
		{name: "malformed run ID is omitted", ready: true, recordRun: true, running: "true", runRepo: "owner/repo", runID: "42?attempt=2"},
		{name: "refresh preserves its creation run before a note", existing: true, recordRun: true, running: "true", runRepo: "owner/repo", runID: "42", priorFooter: footer + "41).\n\nMaintainer note.", wantFooter: footer + "41)."},
		{name: "refresh does not guess between two creation runs", existing: true, recordRun: true, running: "true", runRepo: "owner/repo", runID: "42", priorFooter: footer + "40)." + footer + "41)."},
		{name: "refresh does not claim it created a legacy PR", existing: true, recordRun: true, running: "true", runRepo: "owner/repo", runID: "42"},
		{name: "explicit ready", ready: true},
		{name: "existing ready", existing: true},
		{name: "existing draft despite ready request", existing: true, ready: true, draft: true},
		{name: "transient create failure", draft: true, createError: http.StatusInternalServerError},
		{name: "create accepted despite server error", draft: true, createError: http.StatusInternalServerError, acceptedOnError: true},
		{name: "draft with advancing main", draft: true, allowAdvance: true, baseBefore: strings.Repeat("c", 40), baseAfter: strings.Repeat("d", 40), compareStatus: "ahead"},
		{name: "unrelated advance before create", ready: true, allowAdvance: true, baseBefore: strings.Repeat("c", 40), baseAfter: strings.Repeat("d", 40), compareStatus: "ahead", advanceBeforeCreate: true},
		{name: "superseded before create", ready: true, allowAdvance: true, baseBefore: strings.Repeat("c", 40), baseAfter: strings.Repeat("d", 40), compareStatus: "ahead", advanceBeforeCreate: true, rejectBaseAfter: true},
		{name: "superseded before retry", ready: true, allowAdvance: true, baseBefore: strings.Repeat("c", 40), baseAfter: strings.Repeat("d", 40), compareStatus: "ahead", advanceBeforeCreate: true, rejectBaseAfter: true, createError: http.StatusInternalServerError},
		{name: "superseded after successful create", ready: true, allowAdvance: true, baseBefore: strings.Repeat("c", 40), baseAfter: strings.Repeat("d", 40), compareStatus: "ahead", rejectBaseAfter: true},
		{name: "superseded after create accepted despite server error", ready: true, allowAdvance: true, baseBefore: strings.Repeat("c", 40), baseAfter: strings.Repeat("d", 40), compareStatus: "ahead", rejectBaseAfter: true, createError: http.StatusInternalServerError, acceptedOnError: true},
		{name: "strict publication rejects newer main", draft: true, baseBefore: strings.Repeat("c", 40)},
		{name: "moving base rejects rewritten history", draft: true, allowAdvance: true, baseBefore: strings.Repeat("c", 40), compareStatus: "diverged"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GITHUB_ACTIONS", tc.running)
			t.Setenv("GITHUB_SERVER_URL", "https://github.com")
			t.Setenv("GITHUB_REPOSITORY", tc.runRepo)
			t.Setenv("GITHUB_RUN_ID", tc.runID)
			existing := tc.existing
			published := existing
			advanced := false
			writes := 0
			p := testPull()
			p.Draft = gh.Ptr(tc.draft)
			request := testPublicationRequest()
			request.RecordWorkflowRun = tc.recordRun
			if existing && tc.recordRun {
				p.Body = gh.Ptr(p.GetBody() + tc.priorFooter)
				request.Body = "Refreshed.\n<!-- owned -->"
			}
			wantBody := request.Body + tc.wantFooter
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/user":
					respond(t, w, &gh.User{Login: gh.Ptr("robot")})
				case strings.HasPrefix(r.URL.Path, "/repos/owner/repo/branches/"):
					sha := testHead
					if strings.HasSuffix(r.URL.Path, "/main") {
						sha = testBase
						if tc.baseBefore != "" {
							sha = tc.baseBefore
						}
						if (published || advanced) && tc.baseAfter != "" {
							sha = tc.baseAfter
						}
					}
					respond(t, w, &gh.Branch{Commit: &gh.RepositoryCommit{SHA: &sha}})
				case r.URL.Path == "/repos/owner/repo/compare/"+testBase+"..."+tc.baseBefore,
					r.URL.Path == "/repos/owner/repo/compare/"+testBase+"..."+tc.baseAfter:
					respond(t, w, &gh.CommitsComparison{Status: gh.Ptr(tc.compareStatus)})
				case r.URL.Path == "/repos/owner/repo/pulls" && r.Method == "POST":
					writes++
					var request gh.NewPullRequest
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
					}
					if request.GetDraft() == tc.ready || request.GetHead() != "update" || request.GetBase() != "main" {
						t.Error("unsafe create request")
					}
					if request.GetBody() != wantBody {
						t.Errorf("create body = %q, want %q", request.GetBody(), wantBody)
					}
					p.Body = request.Body
					if writes == 1 && tc.createError != 0 {
						published = tc.acceptedOnError
						w.WriteHeader(tc.createError)
						return
					}
					if published {
						t.Error("create attempted again after GitHub accepted the proposal")
						w.WriteHeader(http.StatusUnprocessableEntity)
						return
					}
					published = true
					respond(t, w, p)
				case r.URL.Path == "/repos/owner/repo/pulls":
					if tc.advanceBeforeCreate && (tc.createError == 0 || writes > 0) {
						advanced = true
					}
					items := []*gh.PullRequest{}
					if published {
						items = append(items, testListedPull(p))
					}
					respond(t, w, items)
				case r.URL.Path == "/repos/owner/repo/pulls/7":
					if r.Method == "PATCH" {
						var update gh.PullRequest
						if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
							t.Error(err)
						}
						if !existing || !tc.recordRun || update.GetBody() != wantBody {
							t.Errorf("unexpected update body %q, want %q", update.GetBody(), wantBody)
						}
						p.Body = update.Body
					}
					respond(t, w, p)
				case r.URL.Path == "/repos/owner/repo/pulls/7/files":
					respond(t, w, []*gh.CommitFile{{Filename: gh.Ptr("expected")}})
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(404)
				}
			})
			request.AllowBaseAdvance = tc.allowAdvance
			request.ReadyForReview = tc.ready
			superseded := errors.New("base already requires the target Go version")
			if tc.allowAdvance {
				request.ValidateCreateBase = func(_ context.Context, base string) error {
					if tc.rejectBaseAfter && base == tc.baseAfter {
						return superseded
					}
					return nil
				}
			}
			receipt, err := client.Publish(context.Background(), request)
			if tc.advanceBeforeCreate && tc.rejectBaseAfter {
				wantWrites := 0
				wantOutcome := "not-applicable"
				if tc.createError != 0 {
					wantWrites = 1
					wantOutcome = "indeterminate"
				}
				if !errors.Is(err, superseded) || receipt.Outcome != wantOutcome || published || writes != wantWrites {
					t.Fatalf("superseding base must stop creation: receipt=%+v err=%v published=%t writes=%d", receipt, err, published, writes)
				}
				return
			}
			if tc.baseBefore != "" && tc.compareStatus != "ahead" {
				if err == nil || published {
					t.Fatalf("publication must reject this base before creating a PR: %+v, %v", receipt, err)
				}
				return
			}
			if err != nil || receipt.Outcome != "observed" || receipt.Number != 7 || receipt.ObservedBody != wantBody || p.GetDraft() != tc.draft {
				t.Fatalf("%+v %v", receipt, err)
			}
			wantWrites := 1
			switch {
			case existing:
				wantWrites = 0
			case tc.createError != 0 && !tc.acceptedOnError:
				wantWrites = 2
			}
			if writes != wantWrites {
				t.Fatalf("writes = %d; want %d", writes, wantWrites)
			}
		})
	}
}

func TestCommentAdversarialEvidence(t *testing.T) {
	for _, mode := range []string{"foreign-author", "changed-body", "duplicate-id", "bad-readback"} {
		t.Run(mode, func(t *testing.T) {
			writes := 0
			full := "/retest\n\n" + CommentMarker("retest", testHead)
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					respond(t, w, &gh.User{Login: gh.Ptr("robot")})
				case "/repos/owner/repo/pulls/7":
					respond(t, w, testPull())
				case "/repos/owner/repo/issues/7/comments":
					if r.Method == "POST" {
						writes++
						respond(t, w, testComment(full))
						return
					}
					items := []*gh.IssueComment{}
					switch mode {
					case "foreign-author":
						v := testComment(full)
						v.User.Login = gh.Ptr("attacker")
						items = append(items, v)
					case "changed-body":
						items = append(items, testComment("malicious\n\n"+CommentMarker("retest", testHead)))
					case "duplicate-id":
						items = append(items, testComment(full), testComment(full))
					}
					respond(t, w, items)
				case "/repos/owner/repo/issues/comments/12":
					v := testComment(full)
					if mode == "bad-readback" {
						v.User.Login = gh.Ptr("attacker")
					}
					respond(t, w, v)
				default:
					w.WriteHeader(404)
				}
			})
			receipt, err := client.PostComment(context.Background(), 7, testHead, "retest", "/retest")
			switch mode {
			case "foreign-author":
				if err != nil || writes != 1 || receipt.Outcome != "observed" {
					t.Fatalf("%+v %v writes=%d", receipt, err, writes)
				}
			case "changed-body":
				if !errors.Is(err, ErrConflict) || writes != 0 {
					t.Fatalf("%v writes=%d", err, writes)
				}
			case "duplicate-id":
				if !errors.Is(err, ErrEvidenceIncomplete) || writes != 0 {
					t.Fatalf("%v writes=%d", err, writes)
				}
			case "bad-readback":
				if !errors.Is(err, ErrIndeterminate) || writes != 1 {
					t.Fatalf("%v writes=%d", err, writes)
				}
			}
		})
	}
}

func TestAppActorSkipsUserEndpoint(t *testing.T) {
	full := "/retest\n\n" + CommentMarker("retest", testHead)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/pulls/7":
			respond(t, w, testPull())
		case "/repos/owner/repo/issues/7/comments":
			v := testComment(full)
			v.User.Login = gh.Ptr("updater[bot]")
			respond(t, w, []*gh.IssueComment{v})
		case "/repos/owner/repo/issues/comments/12":
			v := testComment(full)
			v.User.Login = gh.Ptr("updater[bot]")
			respond(t, w, v)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(403)
		}
	})
	client, err := client.WithActor("updater[bot]")
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := client.PostComment(context.Background(), 7, testHead, "retest", "/retest")
	if err != nil || receipt.Author != "updater[bot]" || receipt.Outcome != "duplicate" {
		t.Fatalf("%+v %v", receipt, err)
	}
}

func TestPublicationUpdatesOnlyOwnedMetadata(t *testing.T) {
	p := testPull()
	p.Draft = gh.Ptr(false)
	p.Title = gh.Ptr("old")
	writes := 0
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			respond(t, w, &gh.User{Login: gh.Ptr("robot")})
		case strings.HasPrefix(r.URL.Path, "/repos/owner/repo/branches/"):
			sha := testHead
			if strings.HasSuffix(r.URL.Path, "/main") {
				sha = testBase
			}
			respond(t, w, &gh.Branch{Commit: &gh.RepositoryCommit{SHA: &sha}})
		case r.URL.Path == "/repos/owner/repo/pulls":
			respond(t, w, []*gh.PullRequest{testListedPull(p)})
		case r.URL.Path == "/repos/owner/repo/pulls/7":
			if r.Method == "PATCH" {
				writes++
				var fields map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
					t.Error(err)
				}
				if len(fields) != 2 || fields["title"] == nil || fields["body"] == nil {
					t.Errorf("unexpected edit fields %v", fields)
				}
				p.Title = gh.Ptr("title")
			}
			respond(t, w, p)
		case r.URL.Path == "/repos/owner/repo/pulls/7/files":
			respond(t, w, []*gh.CommitFile{{Filename: gh.Ptr("expected")}})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	})
	receipt, err := client.Publish(context.Background(), PublicationRequest{HeadRepository: "owner/repo", HeadRef: "update", ExpectedHead: testHead, BaseRef: "main", ExpectedBase: testBase, Actor: "robot", Marker: "<!-- owned -->", Title: "title", Body: "body\n<!-- owned -->", ExpectedFiles: []string{"expected"}})
	if err != nil || writes != 1 || receipt.Outcome != "observed" || p.GetDraft() {
		t.Fatalf("%+v %v writes=%d draft=%v", receipt, err, writes, p.GetDraft())
	}
}

func TestPublicationForkIdentity(t *testing.T) {
	published := false
	p := testPull()
	p.Head.Repo.FullName = gh.Ptr("source/fork")
	sourceReads := 0
	baseReads := 0
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/source/fork/branches/update":
			sourceReads++
			respond(t, w, &gh.Branch{Commit: &gh.RepositoryCommit{SHA: gh.Ptr(testHead)}})
		case r.URL.Path == "/repos/owner/repo/branches/main":
			baseReads++
			respond(t, w, &gh.Branch{Commit: &gh.RepositoryCommit{SHA: gh.Ptr(testBase)}})
		case r.URL.Path == "/repos/owner/repo/pulls" && r.Method == "POST":
			var request gh.NewPullRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			if request.GetHead() != "source:update" || request.GetHeadRepo() != "fork" || !request.GetDraft() {
				t.Error("wrong fork identity")
			}
			published = true
			respond(t, w, p)
		case r.URL.Path == "/repos/owner/repo/pulls":
			items := []*gh.PullRequest{}
			if published {
				items = append(items, testListedPull(p))
			}
			respond(t, w, items)
		case r.URL.Path == "/repos/owner/repo/pulls/7":
			respond(t, w, p)
		case r.URL.Path == "/repos/owner/repo/pulls/7/files":
			respond(t, w, []*gh.CommitFile{{Filename: gh.Ptr("expected")}})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	})
	client, err := client.WithActor("robot")
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := client.Publish(context.Background(), PublicationRequest{HeadRepository: "source/fork", HeadRef: "update", ExpectedHead: testHead, BaseRef: "main", ExpectedBase: testBase, Actor: "robot", Marker: "<!-- owned -->", Title: "title", Body: "body\n<!-- owned -->", ExpectedFiles: []string{"expected"}})
	if err != nil || receipt.HeadRepo != "source/fork" || sourceReads == 0 || baseReads == 0 {
		t.Fatalf("%+v %v source=%d base=%d", receipt, err, sourceReads, baseReads)
	}
}

// TestClosePullRequest covers the destructive close operation and its guards.
func TestClosePullRequest(t *testing.T) {
	cases := []struct {
		name         string
		bind         bool
		state        string
		author       string
		mutate       func(*gh.PullRequest)
		patch        int
		wantErr      bool
		wantConflict bool
		wantReads    int
		wantWrites   int
	}{
		{name: "closes owned open proposal", bind: true, state: "open", author: "robot", patch: http.StatusOK, wantReads: 1, wantWrites: 1},
		{name: "rejects a different author", bind: true, state: "open", author: "other", patch: http.StatusOK, wantErr: true, wantConflict: true, wantReads: 1},
		{name: "requires a bound actor", state: "open", author: "robot", patch: http.StatusOK, wantErr: true},
		{name: "is idempotent when already closed", bind: true, state: "closed", author: "robot", patch: http.StatusOK, wantReads: 1},
		{name: "propagates a failed close", bind: true, state: "open", author: "robot", patch: http.StatusInternalServerError, wantErr: true, wantReads: 1, wantWrites: 1},
		{name: "rejects a retargeted base", bind: true, state: "open", author: "robot", mutate: func(p *gh.PullRequest) { p.Base.Ref = gh.Ptr("release") }, patch: http.StatusOK, wantErr: true, wantConflict: true, wantReads: 1},
		{name: "rejects a stripped marker", bind: true, state: "open", author: "robot", mutate: func(p *gh.PullRequest) { p.Body = gh.Ptr("body") }, patch: http.StatusOK, wantErr: true, wantConflict: true, wantReads: 1},
		{name: "rejects a changed head", bind: true, state: "open", author: "robot", mutate: func(p *gh.PullRequest) { p.Head.SHA = gh.Ptr(testBase) }, patch: http.StatusOK, wantErr: true, wantConflict: true, wantReads: 1},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			reads, writes := 0, 0
			pull := testPull()
			pull.User.Login = gh.Ptr(test.author)
			pull.State = gh.Ptr(test.state)
			if test.mutate != nil {
				test.mutate(pull)
			}
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/owner/repo/pulls/7" {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				switch r.Method {
				case http.MethodGet:
					reads++
					respond(t, w, pull)
				case http.MethodPatch:
					writes++
					var fields map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
						t.Error(err)
					}
					if string(fields["state"]) != `"closed"` || len(fields) != 1 {
						t.Errorf("unexpected close fields %v", fields)
					}
					if test.patch != http.StatusOK {
						w.WriteHeader(test.patch)
						return
					}
					pull.State = gh.Ptr("closed")
					respond(t, w, pull)
				default:
					t.Errorf("unexpected method %s", r.Method)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			})
			if test.bind {
				bound, err := client.WithActor("robot")
				if err != nil {
					t.Fatal(err)
				}
				client = bound
			}
			expected := PullRequest{Number: 7, Author: "robot", HeadRepo: "owner/repo", HeadRef: "update", HeadSHA: testHead, BaseRepo: "owner/repo", BaseRef: "main", Body: "body\n<!-- owned -->"}
			err := client.ClosePullRequest(context.Background(), expected, "<!-- owned -->")
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v, wantErr %t", err, test.wantErr)
			}
			if test.wantConflict && !errors.Is(err, ErrConflict) {
				t.Fatalf("error = %v, want ErrConflict", err)
			}
			if reads != test.wantReads || writes != test.wantWrites {
				t.Fatalf("reads=%d writes=%d, want %d/%d", reads, writes, test.wantReads, test.wantWrites)
			}
		})
	}
}

// TestCloseSupersededPullRequest covers closing a bot source without an ownership marker.
func TestCloseSupersededPullRequest(t *testing.T) {
	cases := []struct {
		name         string
		state        string
		author       string
		mutate       func(*gh.PullRequest)
		expected     PullRequest
		patch        int
		wantErr      bool
		wantConflict bool
		wantWrites   int
	}{
		{name: "closes bot source at the expected head", state: "open", author: "dependabot[bot]", patch: http.StatusOK, wantWrites: 1},
		{name: "is idempotent when already closed", state: "closed", author: "dependabot[bot]", patch: http.StatusOK},
		{name: "requires an exact head", state: "open", author: "dependabot[bot]", patch: http.StatusOK, expected: PullRequest{Number: 7}, wantErr: true},
		{name: "rejects a human source", state: "open", author: "someone", patch: http.StatusOK, wantErr: true, wantConflict: true},
		{name: "rejects a moved head", state: "open", author: "dependabot[bot]", mutate: func(p *gh.PullRequest) { p.Head.SHA = gh.Ptr(testBase) }, patch: http.StatusOK, wantErr: true, wantConflict: true},
		{name: "rejects a retargeted base", state: "open", author: "dependabot[bot]", mutate: func(p *gh.PullRequest) { p.Base.Ref = gh.Ptr("release") }, patch: http.StatusOK, wantErr: true, wantConflict: true},
		{name: "propagates a failed close", state: "open", author: "dependabot[bot]", patch: http.StatusInternalServerError, wantErr: true, wantWrites: 1},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			writes := 0
			pull := testPull()
			pull.User.Login = gh.Ptr(test.author)
			pull.State = gh.Ptr(test.state)
			if test.mutate != nil {
				test.mutate(pull)
			}
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/owner/repo/pulls/7" {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				switch r.Method {
				case http.MethodGet:
					respond(t, w, pull)
				case http.MethodPatch:
					writes++
					var fields map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
						t.Error(err)
					}
					if string(fields["state"]) != `"closed"` || len(fields) != 1 {
						t.Errorf("unexpected close fields %v", fields)
					}
					if test.patch != http.StatusOK {
						w.WriteHeader(test.patch)
						return
					}
					pull.State = gh.Ptr("closed")
					respond(t, w, pull)
				default:
					t.Errorf("unexpected method %s", r.Method)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			})
			expected := PullRequest{Number: 7, HeadRepo: "owner/repo", HeadRef: "update", HeadSHA: testHead, BaseRepo: "owner/repo", BaseRef: "main"}
			if test.expected.Number == 7 {
				expected = test.expected
			}
			err := client.CloseSupersededPullRequest(context.Background(), expected)
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v, wantErr %t", err, test.wantErr)
			}
			if test.wantConflict && !errors.Is(err, ErrConflict) {
				t.Fatalf("error = %v, want ErrConflict", err)
			}
			if writes != test.wantWrites {
				t.Fatalf("writes=%d, want %d", writes, test.wantWrites)
			}
		})
	}
}
