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
	"io"
	"os"
	"time"

	gh "github.com/google/go-github/v69/github"
	"github.com/spf13/cobra"

	"github.com/Azure/ARO-Tools/tools/grafanactl/cmd/base"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

const (
	// defaultRepoOwner and defaultRepoName name the repository the preview
	// comments on. They are kept apart from Prow's REPO_OWNER and REPO_NAME,
	// which name the repository whose pull request started the job.
	defaultRepoOwner = "Azure"
	defaultRepoName  = "ARO-HCP"
	// defaultDashboardDir is where ARO-HCP keeps its Grafana dashboards.
	defaultDashboardDir = "observability/grafana-dashboards"
	// githubTokenVariable names the environment variable that holds the GitHub
	// token. The token is read from the environment, and never from a flag, so
	// that it stays out of the process arguments.
	githubTokenVariable = "GITHUB_TOKEN"
	// defaultGitHubActor is the account the preview comments as in CI. The
	// shared client edits and deletes only the comments of this account, and it
	// cannot discover the account itself: a GitHub App installation token has no
	// user, so GitHub refuses the request that would name one. The login must
	// therefore come from configuration.
	defaultGitHubActor = "aro-hcp-robot[bot]"
)

// RawCreateOptions represents the initial, unvalidated configuration for
// creating a pull-request dashboard preview.
type RawCreateOptions struct {
	*base.BaseOptions
	// PullNumber is the pull request the preview belongs to.
	PullNumber int
	// BaseSHA is the commit the pull request targets.
	BaseSHA string
	// HeadSHA is the commit the pull request proposes. An empty value is
	// resolved from the checked out commit.
	HeadSHA string
	// RepoOwner and RepoName name the repository the comment goes to.
	RepoOwner string
	RepoName  string
	// RepoPath is the git working tree the dashboards are read from.
	RepoPath string
	// DashboardDir is the directory, relative to RepoPath, holding the dashboards.
	DashboardDir string
	// GitHubActor is the account the comment belongs to. The preview edits and
	// deletes only the comments of this account.
	GitHubActor string
	// CommentVersion orders two runs that overlap, so that the older one cannot
	// replace the comment of the newer one. It is the nanosecond the run
	// started, which always grows, including after a push that resets the
	// branch to an earlier commit.
	CommentVersion int64
	// out takes the job log a pull request author reads. The command binds it to
	// cobra's output, and Validate falls back to standard output for a caller
	// that drives the options in process.
	out io.Writer
}

// validatedCreateOptions is a private struct that enforces the options validation pattern.
type validatedCreateOptions struct {
	*RawCreateOptions
	*base.CompletedBaseOptions
}

// ValidatedCreateOptions represents create configuration that has passed validation.
type ValidatedCreateOptions struct {
	// Embed a private pointer that cannot be instantiated outside of this package
	*validatedCreateOptions
}

// CompletedCreateOptions represents the final, fully validated and initialized
// configuration for creating a preview.
type CompletedCreateOptions struct {
	*validatedCreateOptions
	// GitHubClient is nil when no token is set, which leaves the preview links
	// in the job log and posts no comment.
	GitHubClient *githublib.Client
}

// BuildDefaultCreateOptions returns a new RawCreateOptions with default values.
func BuildDefaultCreateOptions() *RawCreateOptions {
	return &RawCreateOptions{
		BaseOptions:    base.DefaultBaseOptions(),
		RepoOwner:      defaultRepoOwner,
		RepoName:       defaultRepoName,
		RepoPath:       ".",
		DashboardDir:   defaultDashboardDir,
		GitHubActor:    defaultGitHubActor,
		CommentVersion: time.Now().UnixNano(),
		out:            os.Stdout,
	}
}

// BindCreateOptions binds command-line flags to the options.
func BindCreateOptions(opts *RawCreateOptions, cmd *cobra.Command) error {
	if err := base.BindBaseOptions(opts.BaseOptions, cmd); err != nil {
		return err
	}

	flags := cmd.Flags()
	flags.IntVar(&opts.PullNumber, "pr", opts.PullNumber, "Number of the pull request to preview (required)")
	flags.StringVar(&opts.BaseSHA, "base-sha", opts.BaseSHA, "Commit the pull request targets (required)")
	flags.StringVar(&opts.HeadSHA, "head-sha", opts.HeadSHA, "Commit the pull request proposes. Defaults to the checked out commit")
	flags.StringVar(&opts.RepoOwner, "repo-owner", opts.RepoOwner, "Owner of the repository to comment on")
	flags.StringVar(&opts.RepoName, "repo-name", opts.RepoName, "Name of the repository to comment on")
	flags.StringVar(&opts.RepoPath, "repo-path", opts.RepoPath, "Path to the git working tree holding the dashboards")
	flags.StringVar(&opts.DashboardDir, "dashboard-dir", opts.DashboardDir, "Directory, relative to the working tree, holding the dashboards")
	flags.StringVar(&opts.GitHubActor, "github-actor", opts.GitHubActor, "Login the comment belongs to, which the preview never discovers from the token")

	_ = cmd.MarkFlagRequired("pr")
	_ = cmd.MarkFlagRequired("base-sha")
	return nil
}

// Validate performs validation on the raw options.
func (o *RawCreateOptions) Validate(ctx context.Context) (*ValidatedCreateOptions, error) {
	completedBase, err := base.ValidateBaseOptions(o.BaseOptions)
	if err != nil {
		return nil, err
	}

	if o.out == nil {
		o.out = os.Stdout
	}
	if o.CommentVersion == 0 {
		o.CommentVersion = time.Now().UnixNano()
	}

	if o.PullNumber <= 0 {
		return nil, fmt.Errorf("pull request number must be positive, got %d", o.PullNumber)
	}
	if o.BaseSHA == "" {
		return nil, fmt.Errorf("base commit is required")
	}
	if o.RepoOwner == "" || o.RepoName == "" {
		return nil, fmt.Errorf("repository owner and name are required")
	}
	if o.RepoPath == "" {
		return nil, fmt.Errorf("repository path is required")
	}
	if o.DashboardDir == "" {
		return nil, fmt.Errorf("dashboard directory is required")
	}
	if o.GitHubActor == "" {
		return nil, fmt.Errorf("github actor is required")
	}

	return &ValidatedCreateOptions{
		validatedCreateOptions: &validatedCreateOptions{
			RawCreateOptions:     o,
			CompletedBaseOptions: completedBase,
		},
	}, nil
}

// Complete resolves the commit to preview and the GitHub client.
//
// It builds no Grafana client, because a pull request that changes no dashboard
// needs none. Run builds one once it knows there is work to do.
func (o *ValidatedCreateOptions) Complete(ctx context.Context) (*CompletedCreateOptions, error) {
	if o.HeadSHA == "" {
		headSHA, err := getHeadSHA(ctx, o.RepoPath)
		if err != nil {
			return nil, err
		}
		o.HeadSHA = headSHA
	}

	completed := &CompletedCreateOptions{validatedCreateOptions: o.validatedCreateOptions}

	token := os.Getenv(githubTokenVariable)
	if token == "" {
		return completed, nil
	}

	client, err := githublib.NewClient(o.RepoOwner+"/"+o.RepoName, gh.NewClient(nil).WithAuthToken(token))
	if err != nil {
		return nil, fmt.Errorf("failed to create GitHub client: %w", err)
	}
	// The client edits and deletes only the comments of the bound account, and
	// it cannot ask GitHub which account an App installation token belongs to.
	bound, err := client.WithActor(o.GitHubActor)
	if err != nil {
		return nil, fmt.Errorf("failed to bind the GitHub actor: %w", err)
	}
	completed.GitHubClient = bound

	return completed, nil
}
