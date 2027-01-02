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

	"github.com/go-logr/logr"
)

// buildFolderAccess reaches Grafana. It is a seam so that the command can read
// the state of a pull request first, and reach Grafana only once it knows it
// has a folder to delete.
type buildFolderAccess func(ctx context.Context) (folderRemover, error)

// Run deletes the preview of one pull request, once that pull request is closed
// or merged.
func (o *CompletedDeleteOptions) Run(ctx context.Context) error {
	if o.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Timeout)
		defer cancel()
	}

	buildFolders := func(ctx context.Context) (folderRemover, error) {
		return buildPreviewFolderOptions(ctx, o.BaseOptions)
	}

	return o.deletePreviewOfClosedPullRequest(ctx, o.GitHubClient, o.GitHubClient, buildFolders)
}

// deletePreviewOfClosedPullRequest deletes the preview of a pull request that is
// closed or merged, and keeps the preview of one that is not.
//
// A pull request GitHub no longer holds keeps its preview here, because a pull
// request can read as absent while GitHub is briefly unreachable.
func (o *CompletedDeleteOptions) deletePreviewOfClosedPullRequest(
	ctx context.Context,
	pulls pullRequestReader,
	comments commentUpdater,
	buildFolders buildFolderAccess,
) error {
	logger := logr.FromContextOrDiscard(ctx)

	state, err := pulls.getPullRequestState(ctx, o.PullNumber)
	if err != nil {
		return err
	}
	if state != stateClosed {
		logger.Info("Keeping the preview, the pull request is not closed or merged",
			"pr", o.PullNumber, "state", state)
		return nil
	}

	folders, err := buildFolders(ctx)
	if err != nil {
		return err
	}

	return o.deletePreview(ctx, folders, comments)
}

// deletePreview removes the folder of one pull request and reports the removal
// on the pull request.
//
// The comment is updated before the folder goes, and a failed update keeps the
// folder. The order is what keeps the pull request from ever showing a link to
// a dashboard that is already deleted: the comment stops offering the links
// first, and only then do they stop working.
//
// Keeping the folder on a failed comment update is what makes a retry
// possible. This command is the only thing that writes the comment, so the
// retry has to be another run of this command, which the failed run reports by
// exiting non-zero.
func (o *CompletedDeleteOptions) deletePreview(ctx context.Context, folders folderRemover, comments commentUpdater) error {
	logger := logr.FromContextOrDiscard(ctx)
	uid := buildFolderUID(o.PullNumber)

	if err := o.updatePreviewComment(ctx, comments, buildRemovingCommentBody()); err != nil {
		return fmt.Errorf("failed to update the preview comment on pull request %d, keeping folder %q for a later run: %w",
			o.PullNumber, uid, err)
	}

	logger.Info("Deleting the preview folder", "folder-uid", uid, "pr", o.PullNumber)
	if err := folders.deleteFolder(ctx, uid); err != nil {
		return err
	}

	// The folder is gone. A later run deletes it again without effect, so the
	// failure below is reported and that run repairs the comment.
	logger.Info("Deleted the preview folder", "folder-uid", uid, "pr", o.PullNumber)
	if err := o.updatePreviewComment(ctx, comments, buildRemovedCommentBody()); err != nil {
		return fmt.Errorf("deleted folder %q, but failed to report this in the preview comment on pull request %d: %w",
			uid, o.PullNumber, err)
	}
	return nil
}

// updatePreviewComment replaces the body of the preview comment.
//
// A pull request that carries no preview comment is not an error. The preview
// job posts no comment when the pull request changes no dashboard, and it
// posts none when it runs without a GitHub token.
func (o *CompletedDeleteOptions) updatePreviewComment(ctx context.Context, comments commentUpdater, body string) error {
	logger := logr.FromContextOrDiscard(ctx)

	if o.DryRun {
		logger.Info("Dry run - would update the preview comment", "pr", o.PullNumber, "body", body)
		return nil
	}

	outcome, err := comments.updateMarkedComment(ctx, o.PullNumber, commentMarker, body, o.CommentVersion)
	if err != nil {
		return err
	}

	switch outcome {
	case commentSuperseded:
		return fmt.Errorf("a newer preview run holds the comment on pull request %d", o.PullNumber)
	case commentAbsent:
		logger.Info("The pull request carries no preview comment", "pr", o.PullNumber)
	}
	return nil
}
