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
	"errors"
	"net/http"
	"testing"
	"time"

	gh "github.com/google/go-github/v69/github"
)

// snapshotWithEvents serves a pull request whose issue events are the given list.
func snapshotWithEvents(t *testing.T, events []*gh.IssueEvent) *Client {
	t.Helper()
	return testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/pulls/7":
			respond(t, w, testPull())
		case "/repos/owner/repo/pulls/7/commits":
			respond(t, w, []*gh.RepositoryCommit{{SHA: gh.Ptr(testHead), Commit: &gh.Commit{Committer: &gh.CommitAuthor{Date: &gh.Timestamp{Time: time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)}}}}})
		case "/repos/owner/repo/issues/7/comments":
			respond(t, w, []*gh.IssueComment{})
		case "/repos/owner/repo/issues/7/events":
			respond(t, w, events)
		case "/repos/owner/repo/commits/" + testHead + "/statuses":
			respond(t, w, []*gh.RepoStatus{})
		case "/repos/owner/repo/commits/" + testHead + "/check-runs":
			respond(t, w, &gh.ListCheckRunsResults{Total: gh.Ptr(0), CheckRuns: []*gh.CheckRun{}})
		default:
			t.Errorf("unexpected %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

// TestSnapshotReadsHeadForcePushes requires the snapshot to carry each head force-push and nothing else.
func TestSnapshotReadsHeadForcePushes(t *testing.T) {
	stamp := &gh.Timestamp{Time: time.Date(2026, 12, 10, 12, 2, 13, 0, time.UTC)}
	client := snapshotWithEvents(t, []*gh.IssueEvent{
		{ID: gh.Ptr(int64(11)), Event: gh.Ptr("head_ref_force_pushed"), Actor: &gh.User{Login: gh.Ptr("robot")}, CommitID: gh.Ptr(testHead), CreatedAt: stamp},
		{ID: gh.Ptr(int64(12)), Event: gh.Ptr("referenced"), Actor: &gh.User{Login: gh.Ptr("alice")}, CreatedAt: stamp},
	})
	snapshot, err := client.Snapshot(context.Background(), 7, testHead)
	if err != nil {
		t.Fatal(err)
	}
	want := HeadPush{ID: 11, Actor: "robot", SHA: testHead, CreatedAt: "2026-12-10T12:02:13Z"}
	if len(snapshot.HeadPushes) != 1 || snapshot.HeadPushes[0] != want {
		t.Fatalf("head pushes = %+v, want [%+v]", snapshot.HeadPushes, want)
	}
}

// TestSnapshotRejectsIncompleteHeadForcePush requires a force-push without its actor, time or commit to fail closed.
func TestSnapshotRejectsIncompleteHeadForcePush(t *testing.T) {
	stamp := &gh.Timestamp{Time: time.Date(2026, 12, 10, 12, 2, 13, 0, time.UTC)}
	tests := []struct {
		name  string
		event *gh.IssueEvent
	}{
		{"missing actor", &gh.IssueEvent{ID: gh.Ptr(int64(11)), Event: gh.Ptr("head_ref_force_pushed"), CommitID: gh.Ptr(testHead), CreatedAt: stamp}},
		{"missing time", &gh.IssueEvent{ID: gh.Ptr(int64(11)), Event: gh.Ptr("head_ref_force_pushed"), Actor: &gh.User{Login: gh.Ptr("robot")}, CommitID: gh.Ptr(testHead)}},
		{"missing commit", &gh.IssueEvent{ID: gh.Ptr(int64(11)), Event: gh.Ptr("head_ref_force_pushed"), Actor: &gh.User{Login: gh.Ptr("robot")}, CreatedAt: stamp}},
		{"abbreviated commit", &gh.IssueEvent{ID: gh.Ptr(int64(11)), Event: gh.Ptr("head_ref_force_pushed"), Actor: &gh.User{Login: gh.Ptr("robot")}, CommitID: gh.Ptr("abc123"), CreatedAt: stamp}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := snapshotWithEvents(t, []*gh.IssueEvent{test.event}).Snapshot(context.Background(), 7, testHead)
			if !errors.Is(err, ErrEvidenceIncomplete) {
				t.Fatalf("error = %v, want ErrEvidenceIncomplete", err)
			}
		})
	}
}
