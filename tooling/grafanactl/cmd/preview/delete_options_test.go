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
	"math"
	"testing"

	"github.com/spf13/cobra"
)

func TestDeleteFlags(t *testing.T) {
	deleteCmd := getPreviewSubcommand(t, "delete")

	for _, name := range []string{
		"pr", "repo-owner", "repo-name", "github-actor",
		"subscription", "resource-group", "grafana-name", "dry-run", "timeout",
	} {
		if deleteCmd.Flags().Lookup(name) == nil {
			t.Errorf("flag --%s must exist", name)
		}
	}

	annotations := deleteCmd.Flags().Lookup("pr").Annotations[cobra.BashCompOneRequiredFlag]
	if len(annotations) == 0 || annotations[0] != "true" {
		t.Error("--pr must be required")
	}

	// The token names a secret, so it must not be readable from the process
	// arguments of a CI job.
	if deleteCmd.Flags().Lookup("github-token") != nil {
		t.Error("the GitHub token must come from the environment, not from a flag")
	}
}

func TestDeleteFlagDefaults(t *testing.T) {
	deleteCmd := getPreviewSubcommand(t, "delete")

	for _, test := range []struct{ flag, want string }{
		{flag: "repo-owner", want: defaultRepoOwner},
		{flag: "repo-name", want: defaultRepoName},
		// The cleanup edits the comment the preview wrote, so both commands
		// have to name the same account.
		{flag: "github-actor", want: defaultGitHubActor},
		{flag: "dry-run", want: "false"},
	} {
		if got := deleteCmd.Flags().Lookup(test.flag).DefValue; got != test.want {
			t.Errorf("--%s defaults to %q, want %q", test.flag, got, test.want)
		}
	}
}

func TestValidateDeleteOptions(t *testing.T) {
	for _, test := range []struct {
		name      string
		mutate    func(*RawDeleteOptions)
		wantError string
	}{
		{
			name:   "complete options",
			mutate: func(*RawDeleteOptions) {},
		},
		{
			name:   "the largest pull request number",
			mutate: func(o *RawDeleteOptions) { o.PullNumber = math.MaxInt },
		},
		{
			name:   "the smallest pull request number",
			mutate: func(o *RawDeleteOptions) { o.PullNumber = 1 },
		},
		{
			name:      "no pull request number",
			mutate:    func(o *RawDeleteOptions) { o.PullNumber = 0 },
			wantError: "pull request number must be positive",
		},
		{
			name:      "a negative pull request number",
			mutate:    func(o *RawDeleteOptions) { o.PullNumber = -1 },
			wantError: "pull request number must be positive",
		},
		{
			name:      "the smallest pull request number no int can hold",
			mutate:    func(o *RawDeleteOptions) { o.PullNumber = math.MinInt },
			wantError: "pull request number must be positive",
		},
		{
			name:      "no repository owner",
			mutate:    func(o *RawDeleteOptions) { o.RepoOwner = "" },
			wantError: "repository owner and name are required",
		},
		{
			name:      "no repository name",
			mutate:    func(o *RawDeleteOptions) { o.RepoName = "" },
			wantError: "repository owner and name are required",
		},
		{
			name:      "no GitHub actor",
			mutate:    func(o *RawDeleteOptions) { o.GitHubActor = "" },
			wantError: "github actor is required",
		},
		{
			name:      "no Grafana instance",
			mutate:    func(o *RawDeleteOptions) { o.GrafanaName = "" },
			wantError: "grafana name",
		},
		{
			name:      "no subscription",
			mutate:    func(o *RawDeleteOptions) { o.SubscriptionID = "" },
			wantError: "subscription ID",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			opts := buildValidDeleteOptions()
			test.mutate(opts)

			_, err := opts.Validate(t.Context())
			assertError(t, err, test.wantError)
		})
	}
}

// TestDeleteCommentVersionOutranksARunningCreation covers a pull request that
// closes while its preview creation still runs. The deletion must write the
// newer version, or the creation that is still running puts its links back on
// a pull request whose folder is already deleted.
func TestDeleteCommentVersionOutranksARunningCreation(t *testing.T) {
	creation := BuildDefaultCreateOptions().CommentVersion
	deletion := BuildDefaultDeleteOptions().CommentVersion

	if deletion <= creation {
		t.Errorf("deletion version %d does not outrank the creation version %d of a run that started first",
			deletion, creation)
	}
}

// TestValidateDeleteSetsACommentVersion covers a caller that drives the options
// in process and leaves the version out. An unset version writes the comment
// without one, which overwrites a newer run instead of reporting the conflict.
func TestValidateDeleteSetsACommentVersion(t *testing.T) {
	opts := buildValidDeleteOptions()
	opts.CommentVersion = 0

	validated, err := opts.Validate(t.Context())
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}

	if validated.CommentVersion <= 0 {
		t.Errorf("comment version = %d, want the start of the run", validated.CommentVersion)
	}
}

func TestCompleteDeleteRequiresAGitHubToken(t *testing.T) {
	t.Setenv(githubTokenVariable, "")

	opts := buildValidDeleteOptions()
	validated, err := opts.Validate(t.Context())
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}

	_, err = validated.Complete(t.Context())
	assertError(t, err, githubTokenVariable+" must be set")
}

func TestCompleteDeleteBuildsAGitHubClient(t *testing.T) {
	t.Setenv(githubTokenVariable, "a-token")

	opts := buildValidDeleteOptions()
	validated, err := opts.Validate(t.Context())
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	completed, err := validated.Complete(t.Context())
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	if completed.GitHubClient.client == nil {
		t.Error("a GitHub client must be built when a token is set")
	}
}

func buildValidDeleteOptions() *RawDeleteOptions {
	opts := BuildDefaultDeleteOptions()
	opts.PullNumber = 42
	opts.SubscriptionID = testSubscriptionID
	opts.ResourceGroup = testResourceGroup
	opts.GrafanaName = testGrafanaName
	return opts
}
