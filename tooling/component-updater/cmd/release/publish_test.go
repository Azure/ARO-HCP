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
	"testing"

	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/publish"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/release"
)

// TestPublishCommandDryRunNeverAuthenticates covers the adapter end to end:
// a dry run commits locally through the publish package without ever resolving
// the token.
func TestPublishCommandDryRunNeverAuthenticates(t *testing.T) {
	repo, _ := newRepo(t, map[string]string{"config.yaml": "base\n"})
	writeFiles(t, repo, map[string]string{"config.yaml": "changed\n"})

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
