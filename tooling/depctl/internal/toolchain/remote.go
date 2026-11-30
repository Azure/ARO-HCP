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

package toolchain

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	gh "github.com/google/go-github/v69/github"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

const goUpgradeActor = "aro-hcp-robot[bot]"
const goUpgradeBranchPrefix = "automated-go-toolchain-"

// Upgrade identifies an open proposal from the automated Go upgrade workflow.
type Upgrade struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

// Blockedf describes a normal readiness blocker.
func blockedf(format string, args ...any) error {
	return fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), ErrBlocked)
}

// ReadGitHub decodes a trusted repository GET, preserving errors as unavailable evidence.
func readGitHub(ctx context.Context, endpoint string, result any) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gh", "api", "--hostname", "github.com", "--method", "GET", endpoint).Output()
	if err != nil {
		return fmt.Errorf("GitHub GET %s: %w", endpoint, err)
	}
	if err := json.Unmarshal(out, result); err != nil {
		return fmt.Errorf("decode GitHub GET %s: %w", endpoint, err)
	}
	return nil
}

// DefaultHead resolves the live default branch to an immutable commit.
func defaultHead(ctx context.Context, repo string) (string, error) {
	var metadata gh.Repository
	if err := readGitHub(ctx, "repos/"+repo, &metadata); err != nil {
		return "", fmt.Errorf("resolve GitHub default branch: %w", err)
	}
	branch := metadata.GetDefaultBranch()
	if branch == "" {
		return "", fmt.Errorf("missing default branch for %s", repo)
	}
	var commit gh.RepositoryCommit
	if err := readGitHub(ctx, "repos/"+repo+"/commits/"+url.PathEscape(branch), &commit); err != nil {
		return "", fmt.Errorf("resolve default branch revision: %w", err)
	}
	if !repository.IsCommit(commit.GetSHA()) {
		return "", fmt.Errorf("invalid default commit for %s", repo)
	}
	return commit.GetSHA(), nil
}

// VerifyDefaultHead rejects a stale checkout rather than preparing changes on it.
func verifyDefaultHead(ctx context.Context, repo, expected string) error {
	sha, err := defaultHead(ctx, repo)
	if err != nil {
		return fmt.Errorf("verify default branch: %w", err)
	}
	if sha != expected {
		return blockedf("checkout is not the current default-branch HEAD")
	}
	return nil
}

// ReadGitHubFile reads a file at an immutable commit for comparison.
func readGitHubFile(ctx context.Context, repo, name, sha string) (string, error) {
	var file gh.RepositoryContent
	location := url.URL{Path: "repos/" + repo + "/contents/" + name, RawQuery: "ref=" + sha}
	if err := readGitHub(ctx, location.String(), &file); err != nil {
		return "", fmt.Errorf("read %s at %s: %w", name, sha, err)
	}
	if file.GetType() != "file" || file.GetEncoding() != "base64" || file.Content == nil || !repository.IsCommit(file.GetSHA()) {
		return "", fmt.Errorf("incomplete content for %s at %s", name, sha)
	}
	body, err := file.GetContent()
	if err != nil {
		return "", fmt.Errorf("decode GitHub file %s: %w", name, err)
	}
	return body, nil
}

// OpenUpgrades checks for existing automated Go proposals without reading human PR diffs.
func openUpgrades(ctx context.Context, repo string) ([]Upgrade, error) {
	credential := strings.TrimSpace(os.Getenv("GH_TOKEN"))
	if credential == "" {
		authCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		token, err := exec.CommandContext(authCtx, "gh", "auth", "token", "--hostname", "github.com").Output()
		if err != nil {
			return nil, fmt.Errorf("read GitHub credential for PR inventory: %w", err)
		}
		credential = strings.TrimSpace(string(token))
	}
	if credential == "" {
		return nil, fmt.Errorf("empty GitHub credential for PR inventory")
	}
	api := gh.NewClient(&http.Client{Timeout: 2 * time.Minute}).WithAuthToken(credential)
	client, err := githublib.NewClient(repo, api)
	if err != nil {
		return nil, fmt.Errorf("configure GitHub PR inventory: %w", err)
	}
	numbers, err := client.OpenProposals(ctx, goUpgradeActor, "", goUpgradeBranchPrefix)
	if err != nil {
		return nil, fmt.Errorf("list automated Go upgrade proposals: %w", err)
	}
	updates := make([]Upgrade, 0, len(numbers))
	for _, number := range numbers {
		updates = append(updates, Upgrade{Number: number, URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, number)})
	}
	return updates, nil
}
