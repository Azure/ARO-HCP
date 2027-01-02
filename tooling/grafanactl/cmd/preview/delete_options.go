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
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-Tools/tools/grafanactl/cmd/base"
)

// RawDeleteOptions represents the initial, unvalidated configuration for
// deleting the preview of one pull request.
type RawDeleteOptions struct {
	*base.BaseOptions
	// PullNumber is the pull request whose preview is deleted.
	PullNumber int
	// RepoOwner and RepoName name the repository that holds the pull request.
	RepoOwner string
	RepoName  string
	// GitHubActor is the account the preview comment belongs to. The cleanup
	// edits only the comments of this account, and it writes the same comment
	// the preview wrote, so this must name the account the preview comments as.
	GitHubActor string
	// CommentVersion orders this run against a preview creation that overlaps
	// it. It is the nanosecond the run started, which is newer than the version
	// of a creation that is already running, so the creation cannot put its
	// links back on a pull request whose folder this run deletes.
	CommentVersion int64
}

// validatedDeleteOptions is a private struct that enforces the options validation pattern.
type validatedDeleteOptions struct {
	*RawDeleteOptions
	*base.CompletedBaseOptions
}

// ValidatedDeleteOptions represents delete configuration that has passed validation.
type ValidatedDeleteOptions struct {
	// Embed a private pointer that cannot be instantiated outside of this package
	*validatedDeleteOptions
}

// CompletedDeleteOptions represents the final, fully validated and initialized
// configuration for deleting a preview.
type CompletedDeleteOptions struct {
	*validatedDeleteOptions
	GitHubClient cleanupClient
}

// BuildDefaultDeleteOptions returns a new RawDeleteOptions with default values.
func BuildDefaultDeleteOptions() *RawDeleteOptions {
	return &RawDeleteOptions{
		BaseOptions:    base.DefaultBaseOptions(),
		RepoOwner:      defaultRepoOwner,
		RepoName:       defaultRepoName,
		GitHubActor:    defaultGitHubActor,
		CommentVersion: time.Now().UnixNano(),
	}
}

// BindDeleteOptions binds command-line flags to the options.
func BindDeleteOptions(opts *RawDeleteOptions, cmd *cobra.Command) error {
	if err := base.BindBaseOptions(opts.BaseOptions, cmd); err != nil {
		return err
	}

	flags := cmd.Flags()
	flags.IntVar(&opts.PullNumber, "pr", opts.PullNumber, "Number of the pull request whose preview is deleted (required)")
	flags.StringVar(&opts.RepoOwner, "repo-owner", opts.RepoOwner, "Owner of the repository that holds the pull request")
	flags.StringVar(&opts.RepoName, "repo-name", opts.RepoName, "Name of the repository that holds the pull request")
	flags.StringVar(&opts.GitHubActor, "github-actor", opts.GitHubActor, "Login the preview comment belongs to, which the cleanup never discovers from the token")

	_ = cmd.MarkFlagRequired("pr")
	return nil
}

// Validate performs validation on the raw options.
func (o *RawDeleteOptions) Validate(ctx context.Context) (*ValidatedDeleteOptions, error) {
	completedBase, err := base.ValidateBaseOptions(o.BaseOptions)
	if err != nil {
		return nil, err
	}

	if o.CommentVersion == 0 {
		o.CommentVersion = time.Now().UnixNano()
	}

	if o.PullNumber <= 0 {
		return nil, fmt.Errorf("pull request number must be positive, got %d", o.PullNumber)
	}
	if o.RepoOwner == "" || o.RepoName == "" {
		return nil, fmt.Errorf("repository owner and name are required")
	}
	if o.GitHubActor == "" {
		return nil, fmt.Errorf("github actor is required")
	}

	return &ValidatedDeleteOptions{
		validatedDeleteOptions: &validatedDeleteOptions{
			RawDeleteOptions:     o,
			CompletedBaseOptions: completedBase,
		},
	}, nil
}

// Complete resolves the GitHub client.
//
// It builds no Grafana client, because a pull request that is still open keeps
// its preview. Run builds one once it knows there is a folder to delete.
func (o *ValidatedDeleteOptions) Complete(ctx context.Context) (*CompletedDeleteOptions, error) {
	client, err := buildCleanupClientFromEnvironment(o.RepoOwner, o.RepoName, o.GitHubActor)
	if err != nil {
		return nil, err
	}

	return &CompletedDeleteOptions{
		validatedDeleteOptions: o.validatedDeleteOptions,
		GitHubClient:           client,
	}, nil
}
