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

package release

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/publish"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/release"
)

// TestPublishCommandDryRunNeverAuthenticates covers the adapter end to end:
// a dry run commits locally through the publish package without ever resolving
// the token.
func TestPublishCommandDryRunNeverAuthenticates(t *testing.T) {
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	run("init", "--quiet")
	run("config", "user.name", "test")
	run("config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(repo, "config.yaml"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	run("add", "-A")
	run("commit", "--quiet", "-m", "base")
	if err := os.WriteFile(filepath.Join(repo, "config.yaml"), []byte("changed\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	called := false
	publisher := publishCommand{
		token: func(context.Context) (string, error) {
			called = true
			return "", errors.New("a dry run never authenticates")
		},
		log: os.Stderr,
	}
	url, _, _, outcome, err := publisher.Publish(context.Background(), publish.Input{
		Repo:          repo,
		Base:          "main",
		HeadRepo:      "Azure/ARO-HCP",
		Branch:        "bot/component-updater-test",
		Title:         "chore: update test",
		Marker:        "<!-- test -->",
		CommitMessage: "chore: update test",
		GitName:       "test",
		GitEmail:      "test@example.invalid",
		Actor:         "test",
		Paths:         []string{"config.yaml"},
		Body:          []byte("summary"),
		DryRun:        true,
	})
	if err != nil {
		t.Fatalf("Publish() error = %v, want a local dry-run commit", err)
	}
	if called {
		t.Error("the token source was resolved during a dry run, want no authentication")
	}
	if url != "" || outcome != release.Published {
		t.Errorf("Publish() = (%q, %v), want no URL and a Published outcome", url, outcome)
	}
}
