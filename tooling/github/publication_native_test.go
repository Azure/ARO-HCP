// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	gh "github.com/google/go-github/v69/github"
)

// TestNativePublicationPreviousMarker authorizes an exact prior identity only until the write boundary.
func TestNativePublicationPreviousMarker(t *testing.T) {
	for _, mode := range []string{"update sources", "foreign author", "wrong previous marker", "stale readback", "ambiguous write", "changed head", "stale individual read"} {
		t.Run(mode, func(t *testing.T) {
			const previous = `<!-- native-dependabot-maintenance:{"group":"group","sources":[1]} -->`
			const next = `<!-- native-dependabot-maintenance:{"group":"group","sources":[1,2]} -->`
			pull := testPull()
			pull.Body = gh.Ptr("old body\n" + previous)
			if mode == "foreign author" {
				pull.User.Login = gh.Ptr("human")
			}
			if mode == "changed head" {
				pull.Head.SHA = gh.Ptr(strings.Repeat("c", 40))
			}
			// stale individual read: the list serves the pushed head, but the
			// first single-PR read still reports the previous head.
			staleReads := 0
			if mode == "stale individual read" {
				staleReads = 1
			}
			request := testPublicationRequest()
			request.ExpectedNumber = 7
			request.ExpectedTitle, request.ExpectedBody = pull.GetTitle(), pull.GetBody()
			request.Marker, request.PreviousMarker = next, previous
			request.Body = "new body\n" + next
			if mode == "wrong previous marker" {
				request.PreviousMarker = "<!-- unknown -->"
			}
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
				case r.URL.Path == "/repos/owner/repo/pulls" && r.Method == http.MethodGet:
					respond(t, w, []*gh.PullRequest{testListedPull(pull)})
				case r.URL.Path == "/repos/owner/repo/pulls/7" && r.Method == http.MethodPatch:
					var fields map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
						t.Error(err)
					}
					if len(fields) != 2 || fields["title"] == nil || fields["body"] == nil {
						t.Errorf("unsafe update fields %v", fields)
					}
					if mode == "ambiguous write" {
						http.Error(w, "write may have completed", http.StatusBadGateway)
						return
					}
					if mode != "stale readback" {
						pull.Body = gh.Ptr(request.Body)
						pull.Title = gh.Ptr(request.Title)
					}
					respond(t, w, pull)
				case r.URL.Path == "/repos/owner/repo/pulls/7":
					if staleReads > 0 {
						staleReads--
						stalePull := testPull()
						stalePull.Body = pull.Body
						stalePull.Head.SHA = gh.Ptr(strings.Repeat("b", 40))
						respond(t, w, stalePull)
						return
					}
					respond(t, w, pull)
				case r.URL.Path == "/repos/owner/repo/pulls/7/files":
					respond(t, w, []*gh.CommitFile{{Filename: gh.Ptr("expected")}})
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			})
			receipt, err := client.Publish(context.Background(), request)
			switch mode {
			case "update sources", "stale individual read":
				if err != nil || receipt.Number != 7 || receipt.Outcome != "observed" || pull.GetBody() != request.Body {
					t.Fatalf("receipt=%+v err=%v body=%q", receipt, err, pull.GetBody())
				}
			case "stale readback", "ambiguous write":
				if !errors.Is(err, ErrIndeterminate) || receipt.Outcome != "indeterminate" {
					t.Fatalf("write uncertainty not preserved: %+v %v", receipt, err)
				}
			default:
				if !errors.Is(err, ErrConflict) || receipt.Outcome != "not-applicable" {
					t.Fatalf("ownership conflict not rejected: %+v %v", receipt, err)
				}
				if pull.GetBody() != "old body\n"+previous {
					t.Fatal("unowned proposal changed")
				}
			}
		})
	}
}

// TestNativePublicationPreviousMarkerValidation rejects malformed authorization markers before API access.
func TestNativePublicationPreviousMarkerValidation(t *testing.T) {
	for _, previous := range []string{"not a marker", "<!-- one -->\n<!-- two -->", "<!-- nested <!-- marker -->", "<!-- marker --> trailing"} {
		t.Run(previous, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("invalid marker caused network access: %s", r.URL)
				http.NotFound(w, r)
			})
			request := testPublicationRequest()
			request.PreviousMarker = previous
			if _, err := client.Publish(context.Background(), request); err == nil {
				t.Fatal("malformed prior marker accepted")
			}
		})
	}
}

// TestPublicationExpectedNumber rejects proposal identity and text conflicts without writes.
func TestPublicationExpectedNumber(t *testing.T) {
	for _, mode := range []string{"missing", "different number", "closed before edit", "ownership changed before edit", "body changed before inventory", "title changed before edit", "body changed before edit"} {
		t.Run(mode, func(t *testing.T) {
			request := testPublicationRequest()
			request.ExpectedNumber = 7
			request.Title = "updated title"
			pull := testPull()
			request.ExpectedTitle, request.ExpectedBody = pull.GetTitle(), pull.GetBody()
			writes := 0
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					writes++
					http.Error(w, "unexpected mutation", http.StatusMethodNotAllowed)
					return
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
					if mode == "missing" {
						respond(t, w, []*gh.PullRequest{})
						return
					}
					if mode == "different number" {
						pull.Number = gh.Ptr(8)
					}
					if mode == "body changed before inventory" {
						pull.Body = gh.Ptr(pull.GetBody() + "\nMaintainer note")
					}
					respond(t, w, []*gh.PullRequest{testListedPull(pull)})
				case strings.HasSuffix(r.URL.Path, "/files"):
					respond(t, w, []*gh.CommitFile{{Filename: gh.Ptr("expected")}})
				case r.URL.Path == "/repos/owner/repo/pulls/7":
					if mode == "closed before edit" {
						pull.State = gh.Ptr("closed")
					}
					if mode == "ownership changed before edit" {
						pull.Body = gh.Ptr("maintainer removed ownership")
					}
					if mode == "title changed before edit" {
						pull.Title = gh.Ptr("maintainer title")
					}
					if mode == "body changed before edit" {
						pull.Body = gh.Ptr(pull.GetBody() + "\nMaintainer note")
					}
					respond(t, w, pull)
				default:
					t.Errorf("unexpected request %s", r.URL)
					http.NotFound(w, r)
				}
			})
			_, err := client.Publish(context.Background(), request)
			if !errors.Is(err, ErrConflict) || writes != 0 {
				t.Fatalf("expected identity conflict without writes: err=%v writes=%d", err, writes)
			}
		})
	}
}

// TestPublicationExpectedNumberValidation rejects invalid update expectations before API access.
func TestPublicationExpectedNumberValidation(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid identity caused network access: %s", r.URL)
		http.NotFound(w, r)
	})
	for _, number := range []int{-1, 7} {
		request := testPublicationRequest()
		request.ExpectedNumber = number
		if _, err := client.Publish(context.Background(), request); err == nil {
			t.Errorf("number %d accepted without valid update expectations", number)
		}
	}
}
