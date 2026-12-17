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

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// TestPublishActionsUpgradeRecordsOutcome verifies the observed head and an ambiguous push.
func TestPublishActionsUpgradeRecordsOutcome(t *testing.T) {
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
			record := ActionsUpgradeRecord{
				Family: family, Status: "updated", Base: f.base, Branch: branch,
				Candidate: f.root, Head: local, Title: "Update checkout", Body: actionsUpgradeMarkerLine(family), Files: []string{file},
			}
			err := PublishActionsUpgrade(t.Context(), f.publisher, &record)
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
		})
	}
}

func TestActionsSameCandidate(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	f.write(".github/workflows/ci.yml", "name: candidate\n")
	f.git(f.root, "add", ".github/workflows/ci.yml")
	f.git(f.root, "commit", "-m", "published upgrade")
	first := strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
	f.git(f.root, "commit", "--amend", "-m", "same upgrade with different metadata")
	candidate := strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
	f.git(f.root, "commit", "--allow-empty", "-m", "same files on a different base")
	otherBase := strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
	f.write(".github/workflows/ci.yml", "name: different\n")
	f.git(f.root, "add", ".github/workflows/ci.yml")
	otherTree := strings.TrimSpace(f.git(f.root, "write-tree"))
	wrongFiles := strings.TrimSpace(f.git(f.root, "commit-tree", otherTree, "-p", f.base, "-m", "other files"))
	repo, err := repository.Open(f.root)
	if err != nil {
		t.Fatal(err)
	}
	git := nativePublicationGit{repo: repo}
	for _, test := range []struct {
		name, remote string
		want         bool
	}{
		{name: "retry with different commit metadata", remote: first, want: true},
		{name: "same tree on another base", remote: otherBase},
		{name: "same base with different files", remote: wrongFiles},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := actionsSameCandidate(t.Context(), git, test.remote, candidate)
			if err != nil || got != test.want {
				t.Fatalf("same candidate = %v, want %v, error = %v", got, test.want, err)
			}
		})
	}
}
