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
	"net/http"
	"reflect"
	"strconv"
	"testing"

	gh "github.com/google/go-github/v69/github"
)

// largeGitHubID is above the 32-bit range, like the IDs GitHub issues today.
const largeGitHubID int64 = 7585488617

// TestGitHubIDTypesAreInt64 keeps every GitHub object ID wide enough for the IDs GitHub issues.
func TestGitHubIDTypesAreInt64(t *testing.T) {
	for name, got := range map[string]reflect.Kind{
		"Comment.ID":        reflect.TypeOf(Comment{}.ID).Kind(),
		"HoldEvent.ID":      reflect.TypeOf(HoldEvent{}.ID).Kind(),
		"Status.ID":         reflect.TypeOf(Status{}.ID).Kind(),
		"Check.ID":          reflect.TypeOf(Check{}.ID).Kind(),
		"Receipt.CommentID": reflect.TypeOf(Receipt{}.CommentID).Kind(),
	} {
		if got != reflect.Int64 {
			t.Errorf("%s is %s, want int64", name, got)
		}
	}
}

// TestPostCommentKeepsLargeCommentID requires the receipt to carry a comment ID above the 32-bit range unchanged.
func TestPostCommentKeepsLargeCommentID(t *testing.T) {
	full := "/retest\n\n" + CommentMarker("retest", testHead)
	posted := testComment(full)
	posted.ID = gh.Ptr(largeGitHubID)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /user":
			respond(t, w, &gh.User{Login: gh.Ptr("robot")})
		case "GET /repos/owner/repo/pulls/7":
			respond(t, w, testPull())
		case "GET /repos/owner/repo/issues/7/comments":
			respond(t, w, []*gh.IssueComment{})
		case "POST /repos/owner/repo/issues/7/comments":
			respond(t, w, posted)
		case "GET /repos/owner/repo/issues/comments/" + strconv.FormatInt(largeGitHubID, 10):
			respond(t, w, posted)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	receipt, err := client.PostComment(context.Background(), 7, testHead, "retest", "/retest")
	if err != nil || receipt.Outcome != "observed" || receipt.CommentID != largeGitHubID {
		t.Fatalf("receipt = %+v, error = %v, want comment ID %d", receipt, err, largeGitHubID)
	}
}
