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

package dependabot

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/actions"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// TestPublishActionsFormattingRepair exercises the existing PR against a real disposable Git remote.
func TestPublishActionsFormattingRepair(t *testing.T) {
	const (
		family = "actions/checkout"
		latest = "v4.0.0"
		marker = "<!-- actions-upgrade:" + family + " -->"
		file   = ".github/workflows/ci.yml"
		body   = "Keep this description.\n\n" + marker
		title  = "chore(actions): bump actions/checkout to v4.0.0"
	)
	for _, tc := range []struct {
		name, extraLabel, holdActor        string
		unrelatedEdit, humanReview, repair bool
		verifyState, unrelatedCI, heldRef  string
		lateHumanHold                      bool
	}{
		{name: "release a repaired PR after green CI", holdActor: "openshift-merge-bot[bot]", repair: true, verifyState: "success"},
		{name: "keep a retry hold that names the green current head", holdActor: "openshift-merge-bot[bot]", repair: true, verifyState: "success", heldRef: "current"},
		{name: "keep a retry hold that names an ancestor without the upgrade", holdActor: "openshift-merge-bot[bot]", repair: true, verifyState: "success", heldRef: "base"},
		{name: "keep the hold while verify is pending", holdActor: "openshift-merge-bot[bot]", repair: true, verifyState: "pending"},
		{name: "keep the hold without verify evidence", holdActor: "openshift-merge-bot[bot]", repair: true},
		{name: "keep the hold when a human adds a hold", holdActor: "openshift-merge-bot[bot]", repair: true, verifyState: "success", lateHumanHold: true},
		{name: "keep the hold when lint fails", holdActor: "openshift-merge-bot[bot]", repair: true, verifyState: "success", unrelatedCI: "failure"},
		{name: "preserve human hold", holdActor: "maintainer"},
		{name: "preserve Prow review label", extraLabel: "lgtm"},
		{name: "preserve a human review without labels", humanReview: true},
		{name: "preserve unexplained hold", extraLabel: "do-not-merge/hold"},
		{name: "preserve edits outside release comments", unrelatedEdit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeIntegrationFixture(t)
			workflow := "name: CI\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@"
			f.write(file, workflow+strings.Repeat("1", 40)+" # v3.0.0\n")
			f.commit("workflow on main")
			base := f.git("rev-parse", "HEAD")
			oldBranch := "agentic-actions-upgrade-actions-checkout-" + latest + "-" + base[:12]
			oldBody := workflow + strings.Repeat("2", 40) + "  # " + latest + "\n"
			if tc.unrelatedEdit {
				oldBody = strings.Replace(oldBody, "name: CI", "name: Other", 1)
			}
			f.write(file, oldBody)
			f.commit("old upgrade proposal")
			oldHead := f.git("rev-parse", "HEAD")
			f.git("push", f.remote, "HEAD:refs/heads/"+oldBranch)
			f.git("checkout", "--detach", base)
			f.write("unrelated.txt", "new on main\n")
			f.commit("main advances")
			f.base = f.git("rev-parse", "HEAD")
			f.git("push", f.remote, "HEAD:refs/heads/main")
			newBody := workflow + strings.Repeat("2", 40) + " # " + latest + "\n"
			f.write(file, newBody)
			f.commit("validated candidate")
			record := actions.Record{
				Family: family, Status: "updated", Latest: latest, Base: f.base,
				Branch:    "agentic-actions-upgrade-actions-checkout-" + latest + "-" + f.base[:12],
				Candidate: f.root, Head: f.git("rev-parse", "HEAD"), Title: title, Body: "Bump checkout.\n\n" + marker, Files: []string{file},
			}
			const number = 42
			pull := f.pull(number, nativePublicationRobot, oldBranch, oldHead, title, body)
			f.pulls[number] = pull
			f.comments[number], f.events[number] = []any{}, []any{}
			reviews := []any{map[string]any{"id": 1, "state": "COMMENTED", "user": map[string]any{"login": "reviewer[bot]", "type": "Bot"}}}
			if tc.humanReview {
				reviews = append(reviews, map[string]any{"id": 2, "state": "CHANGES_REQUESTED", "user": map[string]any{"login": "maintainer", "type": "User"}})
			}
			f.overrides["pulls/42/reviews"] = reviews
			// The repair succeeds even if the CI payloads are unavailable.
			f.overrides["commits/"+oldHead+"/statuses"] = map[string]any{"error": "CI unavailable"}
			f.overrides["commits/"+oldHead+"/check-runs"] = map[string]any{"error": "CI unavailable"}
			label := tc.extraLabel
			if tc.holdActor != "" {
				label = "do-not-merge/hold"
				holdTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				f.comments[number] = []any{map[string]any{
					"id": 1, "body": "/hold\n\nRevision " + oldHead + " was retested 3 times: holding",
					"user": map[string]any{"login": tc.holdActor}, "created_at": holdTime, "updated_at": holdTime,
				}}
				f.events[number] = []any{map[string]any{
					"id": 1, "event": "labeled", "label": map[string]any{"name": label},
					"actor": map[string]any{"login": "openshift-ci[bot]"}, "created_at": time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				}}
			}
			if label != "" {
				pull["labels"] = []any{map[string]any{"name": label}}
			}
			if err := actions.Publish(t.Context(), f.publisher.shared, "owner/repo", &record); err != nil {
				t.Fatal(err)
			}
			branch := "refs/heads/" + oldBranch
			got := f.remoteGit("rev-parse", branch)
			if !tc.repair {
				if got != oldHead || record.Proposal == nil || record.Proposal.Status != "deferred" {
					t.Fatalf("expected an unchanged proposal, got %s %+v", got, record.Proposal)
				}
			} else {
				if got == oldHead || record.Proposal == nil || record.Proposal.Status != "refreshed" || record.Proposal.Number != number || record.Proposal.Head != got {
					t.Fatalf("expected refreshed PR %d, got %s %+v", number, got, record.Proposal)
				}
				f.remoteGit("merge-base", "--is-ancestor", oldHead, got)
				f.remoteGit("merge-base", "--is-ancestor", f.base, got)
				if want := strings.TrimSuffix(newBody, "\n"); f.remoteGit("show", got+":"+file) != want {
					t.Fatal("refreshed branch did not contain the validated workflow")
				}
				f.overrides["pulls/42/commits"] = []any{map[string]any{"sha": base}, map[string]any{"sha": oldHead}, map[string]any{"sha": got}}
				if tc.heldRef != "" {
					held := base
					if tc.heldRef == "current" {
						held = got
					}
					comment := f.comments[number][0].(map[string]any)
					comment["body"] = "/hold\n\nRevision " + held + " was retested 3 times: holding"
				}
				stamp := time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)
				statuses := []any{
					map[string]any{"id": 1, "context": "ci/pipeline-gate", "state": "success", "created_at": stamp},
					map[string]any{"id": 2, "context": "tide", "state": "pending", "created_at": stamp},
				}
				if tc.verifyState != "" {
					statuses = append(statuses, map[string]any{"id": 3, "context": "ci/prow/verify", "state": tc.verifyState, "created_at": stamp})
				}
				if tc.unrelatedCI != "" {
					statuses = append(statuses, map[string]any{"id": 4, "context": "ci/prow/lint", "state": tc.unrelatedCI, "created_at": stamp})
				}
				if tc.lateHumanHold {
					f.comments[number] = append(f.comments[number], map[string]any{
						"id": 2, "body": "/hold", "user": map[string]any{"login": "maintainer"}, "created_at": stamp, "updated_at": stamp,
					})
				}
				f.overrides["commits/"+got+"/statuses"] = statuses
				for range 2 {
					if err := actions.Publish(t.Context(), f.publisher.shared, "owner/repo", &record); err != nil {
						t.Fatal(err)
					}
					if f.remoteGit("rev-parse", branch) != got {
						t.Fatal("a second run changed the repaired branch")
					}
				}
			}
			if tc.verifyState == "success" && !tc.lateHumanHold && tc.unrelatedCI == "" && tc.heldRef == "" {
				if len(f.writes) != 1 || f.writes[0] != "POST issues/42/comments" || record.Proposal.Status != "hold_release_requested" {
					t.Fatalf("expected exactly one hold release request, got %v and %+v", f.writes, record.Proposal)
				}
				if posted := f.comments[number][1].(map[string]any)["body"].(string); !strings.HasPrefix(posted, "/hold cancel\n") || strings.Contains(posted, "/retest") {
					t.Fatalf("unexpected release comment: %s", posted)
				}
			} else if len(f.writes) != 0 || record.Proposal.Status != "deferred" {
				t.Fatalf("expected no release, got %v and %+v", f.writes, record.Proposal)
			}
			if pull["body"] != body || f.remoteGit("for-each-ref", "--format=%(refname)", "refs/heads/"+record.Branch) != "" {
				t.Fatalf("repair changed PR metadata or opened a replacement: %v", f.writes)
			}
		})
	}
}

// TestPublishActionsUpgradeRecordsOutcome verifies the observed head and an ambiguous push.
func TestPublishActionsUpgradeRecordsOutcome(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_SERVER_URL", "https://github.com")
	t.Setenv("GITHUB_REPOSITORY", "owner/repo")
	t.Setenv("GITHUB_RUN_ID", "42")
	for _, test := range []struct {
		name string
		race bool
	}{
		{name: "retry reports the existing branch commit"},
		{name: "failed push reports indeterminate", race: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newNativeIntegrationFixture(t)
			const family = "actions/checkout"
			const branch = "agentic-actions-upgrade-actions-checkout-v4.0.0"
			const file = ".github/workflows/ci.yml"
			summary := "Bumps `actions/checkout` to `v4.0.0` (`" + strings.Repeat("2", 40) + "`).\n\n" +
				"The oldest pin in this family is `v3.0.0` (`" + strings.Repeat("1", 40) + "`)."
			const marker = "<!-- actions-upgrade:" + family + " -->"
			f.write(file, "name: upgrade candidate\n")
			f.commit("original candidate")
			remote := f.git("rev-parse", "HEAD")
			if test.race {
				f.git("push", f.remote, "HEAD:refs/heads/competing-candidate")
				if err := os.WriteFile(f.raceFile, []byte("refs/heads/"+branch+" "+remote+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				f.git("push", f.remote, "HEAD:refs/heads/"+branch)
			}
			f.git("commit", "--amend", "-m", "freshly prepared candidate")
			local := f.git("rev-parse", "HEAD")
			record := actions.Record{
				Family: family, Status: "updated", Base: f.base, Branch: branch,
				Candidate: f.root, Head: local, Title: "Update checkout", Body: summary + "\n\n" + marker, Files: []string{file},
			}
			err := actions.Publish(t.Context(), f.publisher.shared, "owner/repo", &record)
			if test.race {
				if !errors.Is(err, githublib.ErrIndeterminate) || record.Proposal == nil || record.Proposal.Status != "indeterminate" {
					t.Fatalf("want indeterminate publication, got %+v, %v", record.Proposal, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if record.Head != local || record.Proposal == nil || record.Proposal.Status != "published" || record.Proposal.Head != remote || record.Proposal.Head == record.Head {
				t.Fatalf("want the prepared SHA %s and observed PR head %s, got head %s and proposal %+v", local, remote, record.Head, record.Proposal)
			}
			body, _ := f.pulls[record.Proposal.Number]["body"].(string)
			if !strings.HasPrefix(body, "### What\n\n"+summary+"\n\n### Why\n\n") ||
				!strings.Contains(body, "\n\n### Testing\n\n") ||
				!strings.HasSuffix(body, "\n\n"+marker+"\n\n> Generated by [GitHub Actions workflow run](https://github.com/owner/repo/actions/runs/42).") {
				t.Fatalf("saved report did not publish with the standard description: %s", body)
			}
		})
	}
}
