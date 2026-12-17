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

package ghapi

import (
	"context"
	"fmt"
	"net/http"

	gh "github.com/google/go-github/v69/github"
)

// Alerts reads and dismisses Dependabot alerts for one repository.
type Alerts struct {
	client *gh.Client
	owner  string
	repo   string
}

// NewAlerts returns an alert client authenticated with an explicit token.
func NewAlerts(repository, token string) (*Alerts, error) {
	owner, repo, err := splitRepository(repository)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, fmt.Errorf("dependabot alerts require a token")
	}
	client := gh.NewClient(&http.Client{}).WithAuthToken(token)
	return &Alerts{client: client, owner: owner, repo: repo}, nil
}

// OpenAlerts maps each open alert number to the manifest it was raised against.
// Every page is read before the result is returned, so a caller never acts on a
// partial listing.
func (a *Alerts) OpenAlerts(ctx context.Context) (map[int]string, error) {
	result := map[int]string{}
	for page := 1; ; page++ {
		options := &gh.ListAlertsOptions{State: gh.Ptr("open"), ListOptions: gh.ListOptions{PerPage: 100, Page: page}}
		alerts, response, err := a.client.Dependabot.ListRepoAlerts(ctx, a.owner, a.repo, options)
		if err != nil {
			return nil, fmt.Errorf("listing dependabot alerts: %w", err)
		}
		for _, alert := range alerts {
			if alert == nil || alert.GetNumber() == 0 {
				continue
			}
			result[alert.GetNumber()] = alert.GetDependency().GetManifestPath()
		}
		if response == nil || response.NextPage == 0 {
			return result, nil
		}
	}
}

// TreePaths returns every file path at ref. The ref is resolved to a commit and
// that commit's tree is read completely, so an unreadable ref, an unreadable
// tree and a truncated tree are all errors rather than an empty result. A caller
// can therefore tell an absent file from a failed read.
func (a *Alerts) TreePaths(ctx context.Context, ref string) (map[string]bool, error) {
	commit, _, err := a.client.Repositories.GetCommit(ctx, a.owner, a.repo, ref, nil)
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %w", ref, err)
	}
	treeSHA := commit.GetCommit().GetTree().GetSHA()
	if treeSHA == "" {
		return nil, fmt.Errorf("commit %s has no tree", commit.GetSHA())
	}
	tree, _, err := a.client.Git.GetTree(ctx, a.owner, a.repo, treeSHA, true)
	if err != nil {
		return nil, fmt.Errorf("reading tree %s: %w", treeSHA, err)
	}
	if tree.GetTruncated() {
		return nil, fmt.Errorf("tree %s is truncated, so its paths are incomplete", treeSHA)
	}
	paths := make(map[string]bool, len(tree.Entries))
	for _, entry := range tree.Entries {
		if entry.GetType() == "blob" {
			paths[entry.GetPath()] = true
		}
	}
	return paths, nil
}

// Dismiss marks an alert as not used with the stale-manifest explanation.
func (a *Alerts) Dismiss(ctx context.Context, number int) error {
	state := &gh.DependabotAlertState{
		State:            "dismissed",
		DismissedReason:  gh.Ptr("not_used"),
		DismissedComment: gh.Ptr("The alert's manifest is not present on the default branch."),
	}
	if _, _, err := a.client.Dependabot.UpdateAlert(ctx, a.owner, a.repo, number, state); err != nil {
		return fmt.Errorf("dismissing dependabot alert %d: %w", number, err)
	}
	return nil
}
