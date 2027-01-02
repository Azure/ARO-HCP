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
	"fmt"
	"testing"
)

// This file holds what the cleanup tests share: the fakes that stand in for
// GitHub and for the folder command, and the builders that make a completed set
// of options without reaching Azure.

const (
	testSubscriptionID = "00000000-0000-0000-0000-000000000000"
	testResourceGroup  = "global"
	testGrafanaName    = "arohcp-dev"
)

// callLog records the calls the cleanup made, in order. The order is the point
// of the delete tests: the comment must be updated before the folder goes.
type callLog struct {
	calls []string
}

func (l *callLog) add(format string, args ...any) {
	l.calls = append(l.calls, fmt.Sprintf(format, args...))
}

// fakePullRequests stands in for the GitHub client. A pull request that is
// absent from states reads as missing, which is what GitHub reports for a pull
// request it no longer holds.
type fakePullRequests struct {
	log    *callLog
	states map[int]pullRequestState
	errs   map[int]error
}

func (f *fakePullRequests) getPullRequestState(ctx context.Context, number int) (pullRequestState, error) {
	f.log.add("state(%d)", number)

	if err := f.errs[number]; err != nil {
		return "", err
	}
	state, isKnown := f.states[number]
	if !isKnown {
		return stateMissing, nil
	}
	return state, nil
}

// fakeCommentUpdater stands in for the comment operations of the GitHub client.
type fakeCommentUpdater struct {
	log *callLog
	// outcome is what a successful call reports. The zero value stands for a
	// write that landed.
	outcome commentOutcome
	// errs holds one error per call, in order. A short list succeeds once it
	// runs out, and a nil entry succeeds.
	errs []error

	bodies   []string
	versions []int64
}

func (f *fakeCommentUpdater) updateMarkedComment(ctx context.Context, number int, marker, body string, version int64) (commentOutcome, error) {
	f.log.add("comment(%d)", number)
	f.bodies = append(f.bodies, body)
	f.versions = append(f.versions, version)

	var err error
	if len(f.errs) > 0 {
		err, f.errs = f.errs[0], f.errs[1:]
	}
	if err != nil {
		return "", err
	}
	if f.outcome == "" {
		return commentWritten, nil
	}
	return f.outcome, nil
}

// fakeCleanupFolders stands in for the folder command.
type fakeCleanupFolders struct {
	log *callLog
	// deleteErrs maps a folder UID to the error its call reports.
	deleteErrs map[string]error

	deleted []string
}

func (f *fakeCleanupFolders) deleteFolder(ctx context.Context, uid string) error {
	f.log.add("delete(%s)", uid)

	if err := f.deleteErrs[uid]; err != nil {
		return err
	}
	f.deleted = append(f.deleted, uid)
	return nil
}

// buildTestDeleteOptions completes the delete options through the real
// validation, which keeps the tests honest about what the command accepts.
func buildTestDeleteOptions(t *testing.T, pullNumber int) *CompletedDeleteOptions {
	t.Helper()

	raw := BuildDefaultDeleteOptions()
	raw.PullNumber = pullNumber
	raw.SubscriptionID = testSubscriptionID
	raw.ResourceGroup = testResourceGroup
	raw.GrafanaName = testGrafanaName

	validated, err := raw.Validate(t.Context())
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return &CompletedDeleteOptions{validatedDeleteOptions: validated.validatedDeleteOptions}
}
