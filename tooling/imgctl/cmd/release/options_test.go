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
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/publish"
)

const releaseConfig = `bundles:
  control-plane:
  - cs
  observability:
  - obs
images:
  clusters-service:
    group: cs
    source:
      image: quay.io/test/clusters-service
    targets:
    - jsonPath: image.digest
      filePath: TARGET
  kube-events:
    group: obs
    source:
      image: quay.io/test/kube-events
    targets:
    - jsonPath: image.digest
      filePath: TARGET
`

// writeReleaseConfig writes a configuration and its target file into a temp dir.
func writeReleaseConfig(t *testing.T) (*RawReleaseOptions, string) {
	t.Helper()
	directory := t.TempDir()
	target := filepath.Join(directory, "config.yaml")
	if err := os.WriteFile(target, []byte("image:\n  digest: sha256:0000\n"), 0o600); err != nil {
		t.Fatalf("failed to write the target: %v", err)
	}
	configPath := filepath.Join(directory, "image-updater.yaml")
	content := strings.ReplaceAll(releaseConfig, "TARGET", target)
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatalf("failed to write the config: %v", err)
	}
	return DefaultReleaseOptions(), configPath
}

// validReleaseOptions returns options that pass validation.
func validReleaseOptions(t *testing.T) *RawReleaseOptions {
	t.Helper()
	raw, configPath := writeReleaseConfig(t)
	raw.ConfigPath = configPath
	raw.Bundle = "control-plane"
	raw.BaseCommit = "0123456789abcdef0123456789abcdef01234567"
	raw.Repo = t.TempDir()
	raw.DryRun = true
	return raw
}

// TestReleaseValidate covers the validation boundary.
func TestReleaseValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*RawReleaseOptions)
		wantErr string
	}{
		{
			name:   "dry run needs no credentials",
			mutate: func(*RawReleaseOptions) {},
		},
		{
			name:    "bundle is required",
			mutate:  func(o *RawReleaseOptions) { o.Bundle = " " },
			wantErr: "--bundle is required",
		},
		{
			name:    "base commit must be a full SHA",
			mutate:  func(o *RawReleaseOptions) { o.BaseCommit = "abc123" },
			wantErr: "--base-commit must be a full 40-character lowercase commit SHA",
		},
		{
			name:    "actor must be a login",
			mutate:  func(o *RawReleaseOptions) { o.Actor = "bad actor" },
			wantErr: "--actor must be a GitHub login without spaces",
		},
		{
			name:    "repository must exist",
			mutate:  func(o *RawReleaseOptions) { o.Repo = filepath.Join(t.TempDir(), "missing") },
			wantErr: "--repo",
		},
		{
			name: "publication needs credentials",
			mutate: func(o *RawReleaseOptions) {
				o.DryRun = false
			},
			wantErr: "publication requires",
		},
		{
			name: "token file must exist",
			mutate: func(o *RawReleaseOptions) {
				o.DryRun = false
				o.TokenPath = filepath.Join(t.TempDir(), "missing")
			},
			wantErr: "read the GitHub token",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw := validReleaseOptions(t)
			test.mutate(raw)

			_, err := raw.Validate(context.Background())
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate returned an error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("Validate error %v does not contain %q", err, test.wantErr)
			}
		})
	}
}

// TestReleaseComplete covers bundle resolution and the derived defaults.
func TestReleaseComplete(t *testing.T) {
	raw := validReleaseOptions(t)
	validated, err := raw.Validate(context.Background())
	if err != nil {
		t.Fatalf("Validate returned an error: %v", err)
	}
	completed, err := validated.Complete(context.Background())
	if err != nil {
		t.Fatalf("Complete returned an error: %v", err)
	}

	request := completed.Request
	if request.Bundle != "control-plane" {
		t.Fatalf("bundle is %q", request.Bundle)
	}
	if request.Actor != "aro-hcp-robot[bot]" {
		t.Fatalf("actor is %q", request.Actor)
	}
	if request.Branch != "bot/image-updater-control-plane" {
		t.Fatalf("branch is %q", request.Branch)
	}
	if request.Marker != "<!-- aro-hcp-image-updater-control-plane -->" {
		t.Fatalf("marker is %q", request.Marker)
	}
	if request.Title != "chore: update control-plane image digests" {
		t.Fatalf("title is %q", request.Title)
	}
	if !strings.HasSuffix(request.UpdatesPath, "image-updater-updates-control-plane.json") {
		t.Fatalf("updates path is %q", request.UpdatesPath)
	}
	if completed.Bundle() != "control-plane" {
		t.Fatalf("Bundle() is %q", completed.Bundle())
	}
}

// TestReleaseCompleteRejectsUnknownBundle covers an unknown bundle name.
func TestReleaseCompleteRejectsUnknownBundle(t *testing.T) {
	raw := validReleaseOptions(t)
	raw.Bundle = "missing"
	validated, err := raw.Validate(context.Background())
	if err != nil {
		t.Fatalf("Validate returned an error: %v", err)
	}

	completed, err := validated.Complete(context.Background())
	if err != nil {
		t.Fatalf("Complete returned an error: %v", err)
	}
	_, err = completed.Deps.NewUpdater(context.Background())
	if err == nil || !strings.Contains(err.Error(), `bundle "missing" is not configured at the base commit`) {
		t.Fatalf("NewUpdater error is %v", err)
	}
}

// TestReleaseCompleteRejectsInvalidBundles covers a configuration whose bundles do not partition the groups.
func TestReleaseCompleteRejectsInvalidBundles(t *testing.T) {
	raw, configPath := writeReleaseConfig(t)
	raw.ConfigPath = configPath
	raw.Bundle = "control-plane"
	raw.BaseCommit = "0123456789abcdef0123456789abcdef01234567"
	raw.Repo = t.TempDir()
	raw.DryRun = true
	content, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("failed to read the config: %v", err)
	}
	if err := os.WriteFile(configPath, []byte(strings.Replace(string(content), "  observability:\n  - obs\n", "", 1)), 0o600); err != nil {
		t.Fatalf("failed to rewrite the config: %v", err)
	}

	validated, err := raw.Validate(context.Background())
	if err != nil {
		t.Fatalf("Validate returned an error: %v", err)
	}
	completed, err := validated.Complete(context.Background())
	if err != nil {
		t.Fatalf("Complete returned an error: %v", err)
	}
	_, err = completed.Deps.NewUpdater(context.Background())
	if err == nil || !strings.Contains(err.Error(), "invalid bundles at the base commit") || !strings.Contains(err.Error(), "groups not in any bundle: obs") {
		t.Fatalf("NewUpdater error is %v", err)
	}
}

// TestGitCommandResetRemovesUntrackedOutputs covers checkout isolation between bundles.
func TestGitCommandResetRemovesUntrackedOutputs(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		command.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
		return strings.TrimSpace(string(output))
	}

	run("init", "--quiet")
	if err := os.MkdirAll(filepath.Join(directory, "config"), 0o755); err != nil {
		t.Fatalf("failed to create config: %v", err)
	}
	tracked := filepath.Join(directory, "config", "tracked.yaml")
	if err := os.WriteFile(tracked, []byte("image: base\n"), 0o600); err != nil {
		t.Fatalf("failed to write the tracked file: %v", err)
	}
	run("add", ".")
	run("commit", "--quiet", "-m", "base")
	base := run("rev-parse", "HEAD")

	leftover := filepath.Join(directory, "config", "leftover.yaml")
	if err := os.WriteFile(leftover, []byte("rendered: true\n"), 0o600); err != nil {
		t.Fatalf("failed to write the leftover: %v", err)
	}
	if err := os.WriteFile(tracked, []byte("image: modified\n"), 0o600); err != nil {
		t.Fatalf("failed to modify the tracked file: %v", err)
	}

	if err := (gitCommand{repo: directory}).Reset(context.Background(), base); err != nil {
		t.Fatalf("Reset returned an error: %v", err)
	}
	if _, err := os.Stat(leftover); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("untracked render output survived the reset: %v", err)
	}
	content, err := os.ReadFile(tracked)
	if err != nil {
		t.Fatalf("failed to read the tracked file: %v", err)
	}
	if string(content) != "image: base\n" {
		t.Fatalf("tracked file content is %q", content)
	}
}

// TestPublishCommandDryRunSkipsReceipt covers a successful dry run.
func TestPublishCommandDryRunSkipsReceipt(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		command.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
	}
	run("init", "--quiet")
	if err := os.WriteFile(filepath.Join(directory, "config.yaml"), []byte("image: base\n"), 0o600); err != nil {
		t.Fatalf("failed to write the config: %v", err)
	}
	run("add", ".")
	run("commit", "--quiet", "-m", "base")
	if err := os.WriteFile(filepath.Join(directory, "config.yaml"), []byte("image: updated\n"), 0o600); err != nil {
		t.Fatalf("failed to update the config: %v", err)
	}

	adapter := publishCommand{
		headRepo: "Azure/ARO-HCP",
		token:    func(context.Context) (string, error) { return "unused", nil },
	}
	url, _, err := adapter.Publish(context.Background(), publish.Input{
		Repo:          directory,
		Base:          "main",
		HeadRepo:      "Azure/ARO-HCP",
		Branch:        "bot/image-updater-control-plane",
		Title:         "chore: update control-plane image digests",
		Marker:        "<!-- aro-hcp-image-updater-control-plane -->",
		CommitMessage: "chore: update control-plane image digests",
		GitName:       "test",
		GitEmail:      "test@example.com",
		Paths:         []string{"config.yaml"},
		Body:          []byte("body"),
		DryRun:        true,
	})
	if err != nil {
		t.Fatalf("a dry run returned an error: %v", err)
	}
	if url != "" {
		t.Fatalf("a dry run returned URL %q", url)
	}
}

// TestReleaseUpdaterUsesRestoredBundle covers a bundle whose groups change between revisions.
func TestReleaseUpdaterUsesRestoredBundle(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		command.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
		return strings.TrimSpace(string(output))
	}

	one := filepath.Join(directory, "one.yaml")
	two := filepath.Join(directory, "two.yaml")
	for _, path := range []string{one, two} {
		if err := os.WriteFile(path, []byte("image:\n  digest: sha256:0000\n"), 0o600); err != nil {
			t.Fatalf("failed to write a target: %v", err)
		}
	}
	configPath := filepath.Join(directory, "image-updater.yaml")
	baseConfig := func(firstGroup, secondGroup string) string {
		return "bundles:\n  b1:\n  - " + firstGroup + "\n  b2:\n  - " + secondGroup + "\n" +
			"images:\n  one:\n    group: g1\n    source:\n      image: quay.io/test/one\n    targets:\n    - jsonPath: image.digest\n      filePath: " + one + "\n" +
			"  two:\n    group: g2\n    source:\n      image: quay.io/test/two\n    targets:\n    - jsonPath: image.digest\n      filePath: " + two + "\n"
	}
	run("init", "--quiet")
	if err := os.WriteFile(configPath, []byte(baseConfig("g1", "g2")), 0o600); err != nil {
		t.Fatalf("failed to write the base config: %v", err)
	}
	run("add", ".")
	run("commit", "--quiet", "-m", "base")
	base := run("rev-parse", "HEAD")

	// A dirty checkout swaps the groups between the bundles.
	if err := os.WriteFile(configPath, []byte(baseConfig("g2", "g1")), 0o600); err != nil {
		t.Fatalf("failed to write the dirty config: %v", err)
	}

	raw := DefaultReleaseOptions()
	raw.ConfigPath = configPath
	raw.Bundle = "b1"
	raw.BaseCommit = base
	raw.Repo = directory
	raw.DryRun = true
	validated, err := raw.Validate(context.Background())
	if err != nil {
		t.Fatalf("Validate returned an error: %v", err)
	}
	completed, err := validated.Complete(context.Background())
	if err != nil {
		t.Fatalf("Complete returned an error: %v", err)
	}

	if err := (gitCommand{repo: directory}).Reset(context.Background(), base); err != nil {
		t.Fatalf("Reset returned an error: %v", err)
	}
	prepared, err := completed.Deps.NewUpdater(context.Background())
	if err != nil {
		t.Fatalf("NewUpdater returned an error: %v", err)
	}
	updater, ok := prepared.(releaseUpdater)
	if !ok {
		t.Fatalf("NewUpdater returned %T", prepared)
	}
	for name, image := range updater.updater.Config.Images {
		if image.Group != "g1" {
			t.Fatalf("component %q from group %q was selected for the restored bundle", name, image.Group)
		}
	}
	if len(updater.updater.Config.Images) != 1 {
		t.Fatalf("the restored bundle has %d components", len(updater.updater.Config.Images))
	}
}

// TestReleaseUpdaterAcceptsBundleMissingFromStartingCheckout covers a bundle that only exists at the base commit.
func TestReleaseUpdaterAcceptsBundleMissingFromStartingCheckout(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		command.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
		return strings.TrimSpace(string(output))
	}

	one := filepath.Join(directory, "one.yaml")
	two := filepath.Join(directory, "two.yaml")
	for _, path := range []string{one, two} {
		if err := os.WriteFile(path, []byte("image:\n  digest: sha256:0000\n"), 0o600); err != nil {
			t.Fatalf("failed to write a target: %v", err)
		}
	}
	configPath := filepath.Join(directory, "image-updater.yaml")
	images := "images:\n  one:\n    group: g1\n    source:\n      image: quay.io/test/one\n    targets:\n    - jsonPath: image.digest\n      filePath: " + one + "\n" +
		"  two:\n    group: g2\n    source:\n      image: quay.io/test/two\n    targets:\n    - jsonPath: image.digest\n      filePath: " + two + "\n"
	base := "bundles:\n  b1:\n  - g1\n  b2:\n  - g2\n" + images
	dirty := "bundles:\n  b2:\n  - g1\n  - g2\n" + images

	run("init", "--quiet")
	if err := os.WriteFile(configPath, []byte(base), 0o600); err != nil {
		t.Fatalf("failed to write the base config: %v", err)
	}
	run("add", ".")
	run("commit", "--quiet", "-m", "base")
	baseCommit := run("rev-parse", "HEAD")
	if err := os.WriteFile(configPath, []byte(dirty), 0o600); err != nil {
		t.Fatalf("failed to write the dirty config: %v", err)
	}

	raw := DefaultReleaseOptions()
	raw.ConfigPath = configPath
	raw.Bundle = "b1"
	raw.BaseCommit = baseCommit
	raw.Repo = directory
	raw.DryRun = true
	validated, err := raw.Validate(context.Background())
	if err != nil {
		t.Fatalf("Validate returned an error: %v", err)
	}
	completed, err := validated.Complete(context.Background())
	if err != nil {
		t.Fatalf("Complete returned an error for a bundle that exists at the base commit: %v", err)
	}

	if err := (gitCommand{repo: directory}).Reset(context.Background(), baseCommit); err != nil {
		t.Fatalf("Reset returned an error: %v", err)
	}
	prepared, err := completed.Deps.NewUpdater(context.Background())
	if err != nil {
		t.Fatalf("NewUpdater returned an error: %v", err)
	}
	updater, ok := prepared.(releaseUpdater)
	if !ok {
		t.Fatalf("NewUpdater returned %T", prepared)
	}
	if len(updater.updater.Config.Images) != 1 {
		t.Fatalf("the restored bundle has %d components", len(updater.updater.Config.Images))
	}
	for name, image := range updater.updater.Config.Images {
		if name != "one" || image.Group != "g1" {
			t.Fatalf("unexpected component %q from group %q", name, image.Group)
		}
	}
}

// TestReleaseCompleteToleratesBrokenStartingConfiguration covers a checkout whose config is deleted or malformed.
func TestReleaseCompleteToleratesBrokenStartingConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(t *testing.T, path string)
	}{
		{
			name: "deleted",
			mutate: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Remove(path); err != nil {
					t.Fatalf("failed to delete the config: %v", err)
				}
			},
		},
		{
			name: "malformed",
			mutate: func(t *testing.T, path string) {
				t.Helper()
				if err := os.WriteFile(path, []byte("bundles: [\n"), 0o600); err != nil {
					t.Fatalf("failed to corrupt the config: %v", err)
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			run := func(args ...string) string {
				t.Helper()
				command := exec.Command("git", append([]string{"-C", directory}, args...)...)
				command.Env = append(os.Environ(),
					"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
					"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
				output, err := command.CombinedOutput()
				if err != nil {
					t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
				}
				return strings.TrimSpace(string(output))
			}

			target := filepath.Join(directory, "one.yaml")
			if err := os.WriteFile(target, []byte("image:\n  digest: sha256:0000\n"), 0o600); err != nil {
				t.Fatalf("failed to write the target: %v", err)
			}
			configPath := filepath.Join(directory, "image-updater.yaml")
			base := "bundles:\n  b1:\n  - g1\nimages:\n  one:\n    group: g1\n    source:\n      image: quay.io/test/one\n    targets:\n    - jsonPath: image.digest\n      filePath: " + target + "\n"
			run("init", "--quiet")
			if err := os.WriteFile(configPath, []byte(base), 0o600); err != nil {
				t.Fatalf("failed to write the base config: %v", err)
			}
			run("add", ".")
			run("commit", "--quiet", "-m", "base")
			baseCommit := run("rev-parse", "HEAD")

			test.mutate(t, configPath)

			raw := DefaultReleaseOptions()
			raw.ConfigPath = configPath
			raw.Bundle = "b1"
			raw.BaseCommit = baseCommit
			raw.Repo = directory
			raw.DryRun = true
			validated, err := raw.Validate(context.Background())
			if err != nil {
				t.Fatalf("Validate returned an error: %v", err)
			}
			completed, err := validated.Complete(context.Background())
			if err != nil {
				t.Fatalf("Complete read the starting configuration: %v", err)
			}

			if err := (gitCommand{repo: directory}).Reset(context.Background(), baseCommit); err != nil {
				t.Fatalf("Reset returned an error: %v", err)
			}
			prepared, err := completed.Deps.NewUpdater(context.Background())
			if err != nil {
				t.Fatalf("NewUpdater returned an error: %v", err)
			}
			updater, ok := prepared.(releaseUpdater)
			if !ok {
				t.Fatalf("NewUpdater returned %T", prepared)
			}
			if len(updater.updater.Config.Images) != 1 {
				t.Fatalf("the restored bundle has %d components", len(updater.updater.Config.Images))
			}
		})
	}
}

// TestReleaseUpdaterRejectsTargetsOutsideRepo covers the target containment guard.
func TestReleaseUpdaterRejectsTargetsOutsideRepo(t *testing.T) {
	raw := validReleaseOptions(t)
	validated, err := raw.Validate(context.Background())
	if err != nil {
		t.Fatalf("Validate returned an error: %v", err)
	}
	completed, err := validated.Complete(context.Background())
	if err != nil {
		t.Fatalf("Complete returned an error: %v", err)
	}

	_, err = completed.Deps.NewUpdater(context.Background())
	if err == nil || !strings.Contains(err.Error(), "outside --repo") {
		t.Fatalf("NewUpdater error is %v", err)
	}
}
