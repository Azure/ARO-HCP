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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/config"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/makeexec"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/providers"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/publish"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/release"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/updater"
)

// defaultAllowedPaths are the paths a component update may change.
const defaultAllowedPaths = `^(tooling/component-updater/config\.yaml|config/.*|.*zz_fixture_TestHelmTemplate.*)$`

// repositoryPattern matches one owner/name repository reference.
var repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

// commitPattern matches a full commit SHA.
var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// defaultBranch is the rolling branch a component publishes from.
func defaultBranch(component string) string {
	return "bot/component-updater-" + component
}

// RawReleaseOptions holds the release command input.
type RawReleaseOptions struct {
	out io.Writer
	err io.Writer

	ConfigPath     string
	Component      string
	Repo           string
	Base           string
	BaseCommit     string
	HeadRepo       string
	BaseRepo       string
	Branch         string
	Title          string
	Marker         string
	CommitMessage  string
	GitName        string
	GitEmail       string
	Actor          string
	AppIDPath      string
	AppKeyPath     string
	TokenPath      string
	ArtifactDir    string
	JobURL         string
	SubscriptionID string
	Timeout        time.Duration
	DryRun         bool
}

// DefaultReleaseOptions returns defaults for the release command.
func DefaultReleaseOptions() *RawReleaseOptions {
	return &RawReleaseOptions{
		Repo:     ".",
		Base:     "main",
		HeadRepo: "Azure/ARO-HCP",
		GitName:  "aro-hcp-robot[bot]",
		GitEmail: "aro-hcp-robot[bot]@users.noreply.github.com",
		Actor:    publish.RobotActor,
		Timeout:  10 * time.Minute,
	}
}

// BindReleaseOptions binds the release flags to the raw options.
func BindReleaseOptions(opts *RawReleaseOptions, cmd *cobra.Command) error {
	flags := cmd.Flags()
	flags.StringVar(&opts.ConfigPath, "config", "", "Path to component-updater configuration file")
	flags.StringVar(&opts.Component, "component", "", "Component to publish")
	flags.StringVar(&opts.Repo, "repo", opts.Repo, "Checkout holding the intended changes")
	flags.StringVar(&opts.Base, "base", opts.Base, "Base branch of the pull request")
	flags.StringVar(&opts.BaseCommit, "base-commit", "", "Full SHA the update is prepared from")
	flags.StringVar(&opts.HeadRepo, "head-repo", opts.HeadRepo, "Repository the component branch is pushed to")
	flags.StringVar(&opts.BaseRepo, "base-repo", "", "Repository the pull request targets (default: the value of --head-repo)")
	flags.StringVar(&opts.Branch, "branch", "", "Branch the component is published from (default bot/component-updater-<component>)")
	flags.StringVar(&opts.Title, "title", "", "Pull request title (default chore: update <component>)")
	flags.StringVar(&opts.Marker, "marker", "", "Standalone HTML comment identifying the component pull request")
	flags.StringVar(&opts.CommitMessage, "commit-message", "", "Commit message for the component update")
	flags.StringVar(&opts.GitName, "git-name", opts.GitName, "Commit author name")
	flags.StringVar(&opts.GitEmail, "git-email", opts.GitEmail, "Commit author email")
	flags.StringVar(&opts.Actor, "actor", opts.Actor, "Login the pull request is published as")
	flags.StringVar(&opts.AppIDPath, "app-id-file", "", "File holding the GitHub App ID")
	flags.StringVar(&opts.AppKeyPath, "app-key-file", "", "File holding the GitHub App private key")
	flags.StringVar(&opts.TokenPath, "token-file", "", "File holding a GitHub token, instead of App credentials")
	flags.StringVar(&opts.ArtifactDir, "artifact-dir", "", "Directory for the JSON report")
	flags.StringVar(&opts.JobURL, "job-url", "", "Job URL linked from the report and the body")
	flags.StringVar(&opts.SubscriptionID, "subscription-id", "", "Azure subscription ID (optional if the credential sees exactly one Enabled subscription)")
	flags.DurationVar(&opts.Timeout, "timeout", opts.Timeout, "Overall discovery, rendering and publication timeout")
	flags.BoolVar(&opts.DryRun, "dry-run", false, "Commit locally and skip the push and publication")

	for _, name := range []string{"config", "component", "base-commit"} {
		if err := cmd.MarkFlagRequired(name); err != nil {
			return fmt.Errorf("mark --%s required: %w", name, err)
		}
	}
	return nil
}

// validatedReleaseOptions is a private wrapper that enforces Validate before Complete.
type validatedReleaseOptions struct {
	*RawReleaseOptions
}

// ValidatedReleaseOptions contains validated release inputs.
type ValidatedReleaseOptions struct {
	*validatedReleaseOptions
}

// Validate checks the input before any file or repository is read.
func (o *RawReleaseOptions) Validate(_ context.Context) (*ValidatedReleaseOptions, error) {
	if strings.TrimSpace(o.Component) == "" || strings.Contains(o.Component, ",") {
		return nil, fmt.Errorf("--component must name exactly one component; an empty or comma-separated selection cannot be published as one pull request")
	}
	if !commitPattern.MatchString(o.BaseCommit) {
		return nil, fmt.Errorf("--base-commit must be a full 40-character lowercase commit SHA")
	}
	if o.Timeout <= 0 {
		return nil, fmt.Errorf("--timeout must be positive")
	}
	info, err := os.Stat(o.Repo)
	if err != nil {
		return nil, fmt.Errorf("--repo %s is not readable: %w", o.Repo, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("--repo %s is not a directory", o.Repo)
	}
	if strings.TrimSpace(o.Actor) != o.Actor || o.Actor == "" || strings.ContainsAny(o.Actor, "/\r\n\t ") {
		return nil, fmt.Errorf("--actor must be a GitHub login without spaces")
	}
	if !repositoryPattern.MatchString(o.HeadRepo) {
		return nil, fmt.Errorf("--head-repo must be an owner/name repository reference")
	}
	if o.BaseRepo != "" && !repositoryPattern.MatchString(o.BaseRepo) {
		return nil, fmt.Errorf("--base-repo must be an owner/name repository reference")
	}
	if o.Branch != "" && !strings.HasPrefix(o.Branch, "bot/component-updater-") {
		return nil, fmt.Errorf("--branch is constrained to the bot/component-updater- prefix (got %q)", o.Branch)
	}
	if o.Base == "" || strings.HasPrefix(o.Base, "-") {
		return nil, fmt.Errorf("--base must name a branch")
	}
	if o.Marker != "" && !validMarker(o.Marker) {
		return nil, fmt.Errorf("--marker must be one standalone HTML comment like <!-- name -->")
	}
	branch := o.Branch
	if branch == "" {
		branch = defaultBranch(o.Component)
	}
	if branch == o.Base {
		return nil, fmt.Errorf("the publication branch %q must not equal --base", branch)
	}
	if !o.DryRun {
		if o.TokenPath == "" && (o.AppIDPath == "" || o.AppKeyPath == "") {
			return nil, fmt.Errorf("publication requires --token-file or both --app-id-file and --app-key-file")
		}
		if o.TokenPath == "" && o.BaseRepo != "" && o.BaseRepo != o.HeadRepo {
			return nil, fmt.Errorf("--app-id-file/--app-key-file mint an installation token for %s that cannot push to the fork head %s; use --token-file", o.BaseRepo, o.HeadRepo)
		}
		if o.TokenPath != "" {
			if _, err := os.Stat(o.TokenPath); err != nil {
				return nil, fmt.Errorf("read the GitHub token: %w", err)
			}
		} else {
			for _, path := range []string{o.AppIDPath, o.AppKeyPath} {
				if _, err := os.Stat(path); err != nil {
					return nil, fmt.Errorf("read the GitHub App credential: %w", err)
				}
			}
		}
	}
	return &ValidatedReleaseOptions{validatedReleaseOptions: &validatedReleaseOptions{RawReleaseOptions: o}}, nil
}

// completedReleaseOptions is a private wrapper that enforces Complete before Run.
type completedReleaseOptions struct {
	Request release.Request
	Deps    release.Dependencies
}

// CompletedReleaseOptions contains the component request and its dependencies.
type CompletedReleaseOptions struct {
	*completedReleaseOptions
}

// Complete loads the component configuration and the publication dependencies.
func (v *ValidatedReleaseOptions) Complete(ctx context.Context) (*CompletedReleaseOptions, error) {
	baseRepo := v.BaseRepo
	if baseRepo == "" {
		// The robot pushes and targets the same repository; a fork run
		// overrides one side or the other.
		baseRepo = v.HeadRepo
	}
	branch := v.Branch
	if branch == "" {
		branch = defaultBranch(v.Component)
	}
	title := v.Title
	if title == "" {
		title = fmt.Sprintf("chore: update %s", v.Component)
	}
	marker := v.Marker
	if marker == "" {
		marker = fmt.Sprintf("<!-- aro-hcp-component-updater-%s -->", v.Component)
	}
	commitMessage := v.CommitMessage
	if commitMessage == "" {
		commitMessage = fmt.Sprintf("chore: update %s", v.Component)
	}

	// The reset, the clean paths and the render target all resolve against
	// the repository top level, so a subdirectory checkout is refused.
	// Symlinks are resolved on both sides: on macOS the temporary directory
	// is reached through /var while git reports /private/var.
	if topLevel, err := (gitCommand{repo: v.Repo}).TopLevel(ctx); err != nil {
		return nil, err
	} else if config.CanonicalPath(topLevel) != config.CanonicalPath(v.Repo) {
		return nil, fmt.Errorf("--repo %s is not the top level of the checkout (%s); run the release from %s", v.Repo, topLevel, topLevel)
	}

	if v.ArtifactDir != "" {
		if err := os.MkdirAll(v.ArtifactDir, 0o755); err != nil {
			return nil, fmt.Errorf("create the artifact directory: %w", err)
		}
	}

	token, err := publish.BuildTokenSource(v.DryRun, v.TokenPath, v.AppIDPath, v.AppKeyPath, baseRepo)
	if err != nil {
		return nil, err
	}
	if !v.DryRun {
		appIDPath := v.AppIDPath
		if v.TokenPath != "" {
			appIDPath = ""
		}
		if err := publish.Preflight(ctx, token, appIDPath, v.AppKeyPath, v.Actor); err != nil {
			return nil, fmt.Errorf("verify the GitHub identity: %w", err)
		}
	}

	return &CompletedReleaseOptions{completedReleaseOptions: &completedReleaseOptions{
		Request: release.Request{
			Component:     v.Component,
			Repo:          v.Repo,
			Base:          v.Base,
			BaseCommit:    v.BaseCommit,
			HeadRepo:      v.HeadRepo,
			BaseRepo:      baseRepo,
			Branch:        branch,
			Title:         title,
			Marker:        marker,
			CommitMessage: commitMessage,
			GitName:       v.GitName,
			GitEmail:      v.GitEmail,
			Actor:         v.Actor,
			ArtifactDir:   v.ArtifactDir,
			JobURL:        v.JobURL,
			DryRun:        v.DryRun,
			AllowedPaths:  regexp.MustCompile(defaultAllowedPaths),
		},
		Deps: release.Dependencies{
			Git: gitCommand{repo: v.Repo, log: v.err},
			NewUpdater: func(ctx context.Context) (release.Updater, error) {
				// Read the configuration after the reset restored it.
				fresh, err := config.Load(v.ConfigPath)
				if err != nil {
					return nil, fmt.Errorf("reload the configuration: %w", err)
				}
				// Exact match: the branch and marker derive from this spelling,
				// so a case variant would open a second rolling proposal.
				component, ok := fresh.Components[v.Component]
				if !ok {
					return nil, fmt.Errorf("unknown component %q at the base commit (names are case-sensitive)", v.Component)
				}
				// Change detection and rendering run in --repo, so a target in
				// another checkout would be edited unseen.
				repoRoot := config.CanonicalPath(v.Repo)
				for _, target := range component.Targets {
					file := target.FilePath
					if !filepath.IsAbs(file) {
						file = filepath.Join(filepath.Dir(v.ConfigPath), file)
					}
					if rel, err := filepath.Rel(repoRoot, config.CanonicalPath(file)); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
						return nil, fmt.Errorf("target %s (%s) is outside --repo %s; use the configuration of the checkout being released", target.JsonPath, target.FilePath, v.Repo)
					}
				}
				// Azure is initialized only when a provider is needed, so a
				// paused component reports a no-op without Azure configuration.
				var (
					once           sync.Once
					cred           *azidentity.DefaultAzureCredential
					subscriptionID string
					azureErr       error
				)
				factory := func(providerName string) (providers.VersionProvider, error) {
					once.Do(func() {
						cred, azureErr = azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{
							RequireAzureTokenCredentials: true,
						})
						if azureErr != nil {
							azureErr = fmt.Errorf("creating Azure credential: %w", azureErr)
							return
						}
						subscriptionID = strings.TrimSpace(v.SubscriptionID)
						if subscriptionID == "" {
							subscriptionID = strings.TrimSpace(os.Getenv("AZURE_SUBSCRIPTION_ID"))
						}
						if subscriptionID == "" {
							subscriptionID, azureErr = providers.ResolveSubscriptionID(ctx, cred)
						}
					})
					if azureErr != nil {
						return nil, azureErr
					}
					return providers.New(providerName, subscriptionID, cred)
				}
				selection := []string{v.Component}
				configDir := filepath.Dir(v.ConfigPath)
				return updaterFunc(func(ctx context.Context) ([]updater.ComponentResult, error) {
					return updater.Update(ctx, fresh, configDir, factory, selection)
				}), nil
			},
			Renderer:  makeRenderer{repo: v.Repo},
			Publisher: publishCommand{token: token, log: v.err},
		},
	}}, nil
}

// Run publishes the component and reports its result.
func (c *CompletedReleaseOptions) Run(ctx context.Context) (release.Result, error) {
	return release.Run(ctx, c.Request, c.Deps)
}

// updaterFunc adapts the updater function to the release dependency.
type updaterFunc func(ctx context.Context) ([]updater.ComponentResult, error)

// Update resolves and writes the component version bump.
func (u updaterFunc) Update(ctx context.Context) ([]updater.ComponentResult, error) {
	return u(ctx)
}

// gitCommand runs git in the checkout.
type gitCommand struct {
	repo string
	// log receives the paths the reset removes.
	log io.Writer
}

// Reset verifies a clean checkout exactly at revision and removes untracked
// files under config/ and the Helm fixture paths, so a previous release cannot
// leave outputs behind. It never discards tracked changes and never moves HEAD.
func (g gitCommand) Reset(ctx context.Context, revision string) error {
	entries, err := g.status(ctx)
	if err != nil {
		return err
	}
	var strays []string
	for _, entry := range entries {
		if entry.state != "??" {
			return fmt.Errorf("git reset refused: the checkout at %s is dirty (%s %s); commit or stash before releasing; if this is left over from a failed release run, discard it (git -C %s restore --staged --worktree -- config) or use a fresh checkout", g.repo, entry.state, entry.path, g.repo)
		}
		if !componentOutput(entry.path) {
			strays = append(strays, entry.path)
		}
	}
	if len(strays) > 0 {
		return fmt.Errorf("git reset refused: untracked files outside the component outputs are present (%s); stash or remove them before releasing", strings.Join(strays, ", "))
	}
	head, err := exec.CommandContext(ctx, "git", "-C", g.repo, "rev-parse", "HEAD").Output()
	if err != nil {
		return fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	if strings.TrimSpace(string(head)) != revision {
		return fmt.Errorf("git reset refused: HEAD is not the base commit %s; check out the base commit before releasing", revision)
	}
	command := exec.CommandContext(ctx, "git", "-C", g.repo, "reset", "--quiet", "--hard", revision)
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("git reset: %w: %s", err, strings.TrimSpace(string(output)))
	}
	// Untracked leftovers under config/ and the fixture paths come from earlier
	// runs; the tool's own directory, and any untracked work in it, is left alone.
	for _, pathspec := range [][]string{
		{"--", "config"},
		{"--", "*zz_fixture_TestHelmTemplate*"},
	} {
		args := append([]string{"-C", g.repo, "clean", "-fd"}, pathspec...)
		output, err := exec.CommandContext(ctx, "git", args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("git clean: %w: %s", err, strings.TrimSpace(string(output)))
		}
		if removed := strings.TrimSpace(string(output)); removed != "" && g.log != nil {
			_, _ = fmt.Fprintln(g.log, removed)
		}
	}
	return nil
}

// statusEntry is one entry of the git status report.
type statusEntry struct {
	state string
	path  string
}

// status reports every working-tree change, listing each file inside an
// untracked directory and resolving rename sources to their destinations.
func (g gitCommand) status(ctx context.Context) ([]statusEntry, error) {
	command := exec.CommandContext(ctx, "git", "-C", g.repo, "status", "--porcelain", "-z", "--untracked-files=all")
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("git status: %w", err)
	}
	var entries []statusEntry
	fields := strings.Split(string(output), "\x00")
	for index := 0; index < len(fields); index++ {
		field := fields[index]
		if field == "" {
			continue
		}
		if len(field) < 4 {
			return nil, fmt.Errorf("unexpected git status entry %q", field)
		}
		entry := statusEntry{state: field[:2], path: field[3:]}
		// A rename or copy record carries its source path in the next field.
		if entry.state[0] == 'R' || entry.state[0] == 'C' {
			index++
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// ChangedPaths returns the paths git reports as modified, added or deleted.
func (g gitCommand) ChangedPaths(ctx context.Context) ([]string, error) {
	entries, err := g.status(ctx)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, entry.path)
	}
	return paths, nil
}

// Anchor verifies revision is reachable from the fetched tip of ref in
// repository, so a commit that is not on the base fails before any write.
func (g gitCommand) Anchor(ctx context.Context, repository, ref, revision string) error {
	return g.anchor(ctx, "https://github.com/"+repository+".git", ref, revision)
}

// anchor is Anchor with an explicit remote, so tests can use a local path.
func (g gitCommand) anchor(ctx context.Context, remote, ref, revision string) error {
	fetch := exec.CommandContext(ctx, "git", "-C", g.repo, "fetch", "--quiet", remote, ref)
	if output, err := fetch.CombinedOutput(); err != nil {
		return fmt.Errorf("fetch %s: %w: %s", remote, err, strings.TrimSpace(string(output)))
	}
	tip, err := exec.CommandContext(ctx, "git", "-C", g.repo, "rev-parse", "FETCH_HEAD").Output()
	if err != nil {
		return fmt.Errorf("rev-parse FETCH_HEAD: %w", err)
	}
	ancestor := exec.CommandContext(ctx, "git", "-C", g.repo, "merge-base", "--is-ancestor", revision, "FETCH_HEAD")
	if err := ancestor.Run(); err != nil {
		return fmt.Errorf("--base-commit %s is not on %s (tip %s); run from a clean checkout of %s", revision, ref, strings.TrimSpace(string(tip)), ref)
	}
	return nil
}

// componentOutput reports whether a path is one of the untracked outputs the
// reset removes: rendered configuration or a Helm fixture.
func componentOutput(path string) bool {
	return path == "config" || strings.HasPrefix(path, "config/") || strings.Contains(path, "zz_fixture_TestHelmTemplate")
}

// makeRenderer runs the repository render targets.
type makeRenderer struct {
	repo string
}

// Render runs make materialize in the configuration directory.
func (m makeRenderer) Render(ctx context.Context) error {
	executable, err := makeexec.LookPath()
	if err != nil {
		return err
	}
	directory := filepath.Join(m.repo, "config")
	command := exec.CommandContext(ctx, executable, "-C", directory, "materialize")
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("source configuration was updated, but materialization failed; rerun make -C %q materialize: %w: %s", directory, err, strings.TrimSpace(string(output)))
	}
	return nil
}

// TopLevel returns the repository's top-level directory.
func (g gitCommand) TopLevel(ctx context.Context) (string, error) {
	output, err := exec.CommandContext(ctx, "git", "-C", g.repo, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --show-toplevel: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

// publishCommand adapts the publish package to the release dependency.
type publishCommand struct {
	token publish.TokenSource
	log   io.Writer
}

// Publish commits the change set and returns the pull request URL, its head,
// a human-readable detail and what the publication did.
func (p publishCommand) Publish(ctx context.Context, input publish.Input) (string, string, string, release.Outcome, error) {
	var receipt bytes.Buffer
	options, err := publish.NewOptions(input, publish.WithToken(p.token), publish.WithWriter(&receipt), publish.WithLog(p.log))
	if err != nil {
		return "", "", "", 0, err
	}
	if err := options.Run(ctx); err != nil {
		if outcome, mapped := mapPublicationError(err); mapped {
			published := receiptPublication(&receipt)
			return published.URL, published.HeadSHA, err.Error(), outcome, nil
		}
		return "", "", "", 0, err
	}
	published := receiptPublication(&receipt)
	return published.URL, published.HeadSHA, "", release.Published, nil
}

// mapPublicationError classifies the error of a finished publication run.
// The held and needs-attention checks come first because those errors wrap
// both sentinels.
func mapPublicationError(err error) (release.Outcome, bool) {
	if errors.Is(err, publish.ErrHeld) {
		return release.Held, true
	}
	if errors.Is(err, publish.ErrNeedsAttention) {
		return release.NeedsAttention, true
	}
	if errors.Is(err, publish.ErrUnchanged) {
		return release.Unchanged, true
	}
	return 0, false
}

// receiptPublication extracts the pull request URL and head from the receipt
// the publish package wrote. A dry run writes a progress line instead, so it
// parses to empty values.
func receiptPublication(receipt *bytes.Buffer) (published struct {
	URL     string `json:"URL"`
	HeadSHA string `json:"HeadSHA"`
}) {
	_ = json.Unmarshal(receipt.Bytes(), &published)
	return published
}

// validMarker mirrors the shared library's marker rule, so a marker it would
// reject fails here before anything is pushed: one standalone HTML comment.
func validMarker(marker string) bool {
	return strings.HasPrefix(marker, "<!-- ") && strings.HasSuffix(marker, " -->") &&
		!strings.ContainsAny(marker, "\r\n") &&
		strings.Count(marker, "<!--") == 1 && strings.Count(marker, "-->") == 1
}
