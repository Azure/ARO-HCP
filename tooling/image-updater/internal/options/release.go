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

package options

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

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/image-updater/internal/clients"
	"github.com/Azure/ARO-HCP/tooling/image-updater/internal/config"
	"github.com/Azure/ARO-HCP/tooling/image-updater/internal/publish"
	"github.com/Azure/ARO-HCP/tooling/image-updater/internal/release"
	"github.com/Azure/ARO-HCP/tooling/image-updater/internal/updater"
	"github.com/Azure/ARO-HCP/tooling/image-updater/internal/yaml"
)

// defaultAllowedPaths are the paths a digest update may change.
const defaultAllowedPaths = `^(tooling/image-updater/config\.yaml|config/.*|.*zz_fixture_TestHelmTemplate.*)$`

// RawReleaseOptions holds the release command input.
type RawReleaseOptions struct {
	ConfigPath    string
	Bundle        string
	Repo          string
	Base          string
	BaseCommit    string
	HeadRepo      string
	Branch        string
	Title         string
	Marker        string
	CommitMessage string
	GitName       string
	GitEmail      string
	Actor         string
	AppIDPath     string
	AppKeyPath    string
	TokenPath     string
	UpdatesPath   string
	ArtifactDir   string
	JobURL        string
	DryRun        bool
	Prebuilt      bool
}

// DefaultReleaseOptions returns defaults for the release command.
func DefaultReleaseOptions() *RawReleaseOptions {
	return &RawReleaseOptions{
		Repo:     ".",
		Base:     "main",
		HeadRepo: "Azure/ARO-HCP",
		GitName:  "aro-hcp-robot[bot]",
		GitEmail: "aro-hcp-robot[bot]@users.noreply.github.com",
		Actor:    "aro-hcp-robot[bot]",
	}
}

// BindReleaseOptions binds the release flags to the raw options.
func BindReleaseOptions(opts *RawReleaseOptions, cmd *cobra.Command) error {
	flags := cmd.Flags()
	flags.StringVar(&opts.ConfigPath, "config", "", "Path to image-updater configuration file")
	flags.StringVar(&opts.Bundle, "bundle", "", "Bundle to publish")
	flags.StringVar(&opts.Repo, "repo", opts.Repo, "Checkout holding the intended changes")
	flags.StringVar(&opts.Base, "base", opts.Base, "Base branch of the pull request")
	flags.StringVar(&opts.BaseCommit, "base-commit", "", "Full SHA the update is prepared from")
	flags.StringVar(&opts.HeadRepo, "head-repo", opts.HeadRepo, "Repository the bundle branch is pushed to")
	flags.StringVar(&opts.Branch, "branch", "", "Branch the bundle is published from (default bot/image-updater-<bundle>)")
	flags.StringVar(&opts.Title, "title", "", "Pull request title (default chore: update <bundle> image digests)")
	flags.StringVar(&opts.Marker, "marker", "", "Standalone HTML comment identifying the bundle pull request")
	flags.StringVar(&opts.CommitMessage, "commit-message", "", "Commit message for the bundle update")
	flags.StringVar(&opts.GitName, "git-name", opts.GitName, "Commit author name")
	flags.StringVar(&opts.GitEmail, "git-email", opts.GitEmail, "Commit author email")
	flags.StringVar(&opts.Actor, "actor", opts.Actor, "Login the pull request is published as")
	flags.StringVar(&opts.AppIDPath, "app-id-file", "", "File holding the GitHub App ID")
	flags.StringVar(&opts.AppKeyPath, "app-key-file", "", "File holding the GitHub App private key")
	flags.StringVar(&opts.TokenPath, "token-file", "", "File holding a GitHub token, instead of App credentials")
	flags.StringVar(&opts.UpdatesPath, "updates", "", "Path the updater writes its JSON results to (default /tmp/image-updater-updates-<bundle>.json)")
	flags.StringVar(&opts.ArtifactDir, "artifact-dir", "", "Directory for the bundle card and JSON report")
	flags.StringVar(&opts.JobURL, "job-url", "", "Job URL linked from the card and the body")
	flags.BoolVar(&opts.DryRun, "dry-run", false, "Commit locally and skip the push and publication")
	flags.BoolVar(&opts.Prebuilt, "prebuilt", false, "Whether the image provides the prebuilt templatize")

	for _, name := range []string{"config", "bundle", "base-commit"} {
		if err := cmd.MarkFlagRequired(name); err != nil {
			return err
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
	if strings.TrimSpace(o.Bundle) == "" {
		return nil, fmt.Errorf("--bundle is required")
	}
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(o.BaseCommit) {
		return nil, fmt.Errorf("--base-commit must be a full 40-character lowercase commit SHA")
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
	if !o.DryRun {
		if o.TokenPath == "" && (o.AppIDPath == "" || o.AppKeyPath == "") {
			return nil, fmt.Errorf("publication requires --token-file or both --app-id-file and --app-key-file")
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

// CompletedReleaseOptions contains the bundle request and its dependencies.
type CompletedReleaseOptions struct {
	*completedReleaseOptions
}

// Complete loads the bundle, its components and the publication dependencies.
func (v *ValidatedReleaseOptions) Complete(_ context.Context) (*CompletedReleaseOptions, error) {
	// The starting checkout may differ from the base commit; the configuration
	// is loaded and the bundle resolved after the reset restores the files.
	updatesPath := v.UpdatesPath
	if updatesPath == "" {
		updatesPath = filepath.Join(os.TempDir(), fmt.Sprintf("image-updater-updates-%s.json", v.Bundle))
	}
	branch := v.Branch
	if branch == "" {
		branch = "bot/image-updater-" + v.Bundle
	}
	title := v.Title
	if title == "" {
		title = fmt.Sprintf("chore: update %s image digests", v.Bundle)
	}
	marker := v.Marker
	if marker == "" {
		marker = fmt.Sprintf("<!-- aro-hcp-image-updater-%s -->", v.Bundle)
	}
	commitMessage := v.CommitMessage
	if commitMessage == "" {
		commitMessage = fmt.Sprintf("chore: update %s image digests", v.Bundle)
	}

	token, err := buildTokenSource(v.DryRun, v.TokenPath, v.AppIDPath, v.AppKeyPath, v.HeadRepo)
	if err != nil {
		return nil, err
	}

	return &CompletedReleaseOptions{completedReleaseOptions: &completedReleaseOptions{
		Request: release.Request{
			Bundle:        v.Bundle,
			Repo:          v.Repo,
			Base:          v.Base,
			BaseCommit:    v.BaseCommit,
			HeadRepo:      v.HeadRepo,
			Branch:        branch,
			Title:         title,
			Marker:        marker,
			CommitMessage: commitMessage,
			GitName:       v.GitName,
			GitEmail:      v.GitEmail,
			Actor:         v.Actor,
			UpdatesPath:   updatesPath,
			ArtifactDir:   v.ArtifactDir,
			JobURL:        v.JobURL,
			Prebuilt:      v.Prebuilt,
			DryRun:        v.DryRun,
			AllowedPaths:  regexp.MustCompile(defaultAllowedPaths),
		},
		Deps: release.Dependencies{
			Git: gitCommand{repo: v.Repo},
			NewUpdater: func(context.Context) (release.Updater, error) {
				// Read the configuration, its bundle and its targets after the reset restored them.
				fresh, err := config.LoadStrict(v.ConfigPath)
				if err != nil {
					return nil, fmt.Errorf("reload the configuration: %w", err)
				}
				if err := fresh.ValidateBundles(); err != nil {
					return nil, fmt.Errorf("invalid bundles at the base commit: %w", err)
				}
				freshGroups, ok := fresh.Bundles[v.Bundle]
				if !ok {
					return nil, fmt.Errorf("bundle %q is not configured at the base commit", v.Bundle)
				}
				if len(freshGroups) == 0 {
					return nil, fmt.Errorf("bundle %q has no groups at the base commit", v.Bundle)
				}
				filtered, err := fresh.FilterByGroups(freshGroups)
				if err != nil {
					return nil, fmt.Errorf("filter the %s bundle: %w", v.Bundle, err)
				}
				if err := validateTargetsInsideRepo(filtered, v.Repo); err != nil {
					return nil, err
				}
				prepared, err := buildUpdater(filtered, false, false, updatesPath, "json")
				if err != nil {
					return nil, err
				}
				return releaseUpdater{updater: prepared}, nil
			},
			Renderer:  makeRenderer{repo: v.Repo, prebuilt: v.Prebuilt},
			Publisher: publishCommand{headRepo: v.HeadRepo, token: token, log: os.Stderr},
		},
	}}, nil
}

// Run publishes the bundle and reports its result.
func (c *CompletedReleaseOptions) Run(ctx context.Context) (release.Result, error) {
	return release.Run(ctx, c.Request, c.Deps)
}

// Bundle returns the bundle this release publishes.
func (c *CompletedReleaseOptions) Bundle() string {
	return c.Request.Bundle
}

// gitCommand runs git in the checkout.
type gitCommand struct{ repo string }

// Reset moves the checkout to revision and removes untracked digest outputs,
// so a previous bundle cannot leave files behind for the next one.
func (g gitCommand) Reset(ctx context.Context, revision string) error {
	command := exec.CommandContext(ctx, "git", "-C", g.repo, "reset", "--quiet", "--hard", revision)
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("git reset: %w: %s", err, strings.TrimSpace(string(output)))
	}
	for _, pathspec := range [][]string{
		{"--", "config", "tooling/image-updater"},
		{"--", "*zz_fixture_TestHelmTemplate*"},
	} {
		args := append([]string{"-C", g.repo, "clean", "--quiet", "-fd"}, pathspec...)
		if output, err := exec.CommandContext(ctx, "git", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("git clean: %w: %s", err, strings.TrimSpace(string(output)))
		}
	}
	return nil
}

// ChangedPaths returns the paths git reports as modified, added or deleted.
func (g gitCommand) ChangedPaths(ctx context.Context) ([]string, error) {
	command := exec.CommandContext(ctx, "git", "-C", g.repo, "status", "--porcelain")
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("git status: %w", err)
	}
	var paths []string
	for _, line := range strings.Split(strings.TrimRight(string(output), "\n"), "\n") {
		if line == "" {
			continue
		}
		if len(line) < 4 {
			return nil, fmt.Errorf("unexpected git status line %q", line)
		}
		entry := strings.TrimSpace(line[2:])
		if index := strings.Index(entry, " -> "); index >= 0 {
			entry = entry[index+4:]
		}
		paths = append(paths, entry)
	}
	return paths, nil
}

// releaseUpdater adapts the updater to the release dependency.
type releaseUpdater struct{ updater *updater.Updater }

// Update resolves and writes the bundle digests.
func (r releaseUpdater) Update(ctx context.Context) error {
	return r.updater.UpdateImages(ctx)
}

// makeRenderer runs the repository render targets.
type makeRenderer struct {
	repo     string
	prebuilt bool
}

// Render runs the render targets in order.
func (m makeRenderer) Render(ctx context.Context) error {
	for _, args := range [][]string{
		{"yamlfmt"},
		{"-C", "config", "materialize"},
	} {
		command := exec.CommandContext(ctx, "make", args...)
		command.Dir = m.repo
		if m.prebuilt && args[0] == "-C" {
			command.Env = append(os.Environ(), "TEMPLATIZE_USE_PREBUILT=1")
		}
		if output, err := command.CombinedOutput(); err != nil {
			return fmt.Errorf("make %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
		}
	}
	return nil
}

// publishCommand adapts publication to the release dependency.
type publishCommand struct {
	headRepo string
	token    publish.TokenSource
	log      io.Writer
}

// Publish commits the bundle and reports its pull request URL and outcome.
func (p publishCommand) Publish(ctx context.Context, input publish.Input) (string, release.Outcome, error) {
	var receipt bytes.Buffer
	log := p.log
	if log == nil {
		log = os.Stderr
	}
	options, err := publish.NewOptions(input, publish.WithToken(p.token), publish.WithWriter(&receipt), publish.WithLog(log))
	if err != nil {
		return "", release.Published, err
	}
	outcome := release.Published
	if err := options.Run(ctx); err != nil {
		switch {
		case errors.Is(err, publish.ErrHeld):
			outcome = release.Held
		case errors.Is(err, publish.ErrUnchanged):
			outcome = release.Unchanged
		default:
			return "", release.Published, err
		}
	}
	if input.DryRun {
		return "", release.Published, nil
	}
	var decoded struct {
		URL string
	}
	if err := json.Unmarshal(receipt.Bytes(), &decoded); err != nil {
		return "", release.Published, fmt.Errorf("parse the publish receipt: %w", err)
	}
	if decoded.URL == "" {
		if outcome != release.Published {
			return "", outcome, nil
		}
		return "", release.Published, fmt.Errorf("publish returned no pull request URL")
	}
	return decoded.URL, outcome, nil
}

// buildUpdater resolves the registry clients and YAML editors a configuration needs.
func buildUpdater(cfg *config.Config, dryRun, forceUpdate bool, outputFile, outputFormat string) (*updater.Updater, error) {
	registryClients := make(map[string]clients.RegistryClient)
	for _, imageConfig := range cfg.Images {
		registry, _, err := imageConfig.Source.ParseImageReference()
		if err != nil {
			return nil, fmt.Errorf("parse image reference: %w", err)
		}
		useAuth := false
		if imageConfig.Source.UseAuth != nil {
			useAuth = *imageConfig.Source.UseAuth
		}
		clientKey := fmt.Sprintf("%s:%t", registry, useAuth)
		if _, exists := registryClients[clientKey]; !exists {
			client, err := clients.NewRegistryClient(registry, useAuth)
			if err != nil {
				return nil, fmt.Errorf("create registry client for %s (useAuth=%t): %w", registry, useAuth, err)
			}
			registryClients[clientKey] = client
		}
	}
	yamlEditors := make(map[string]yaml.EditorInterface)
	for _, imageConfig := range cfg.Images {
		for _, target := range imageConfig.Targets {
			if _, exists := yamlEditors[target.FilePath]; !exists {
				editor, err := yaml.NewEditor(target.FilePath)
				if err != nil {
					return nil, fmt.Errorf("create YAML editor for %s: %w", target.FilePath, err)
				}
				yamlEditors[target.FilePath] = editor
			}
		}
	}
	return updater.New(cfg, dryRun, forceUpdate, registryClients, yamlEditors, outputFile, outputFormat), nil
}

// buildTokenSource returns the GitHub credential publication uses.
func buildTokenSource(dryRun bool, tokenPath, appIDPath, appKeyPath, headRepo string) (publish.TokenSource, error) {
	if dryRun && tokenPath == "" && appIDPath == "" {
		return func(context.Context) (string, error) {
			return "", fmt.Errorf("a dry run never authenticates")
		}, nil
	}
	if tokenPath != "" {
		data, err := os.ReadFile(tokenPath)
		if err != nil {
			return nil, fmt.Errorf("read the GitHub token: %w", err)
		}
		value := strings.TrimSpace(string(data))
		if value == "" {
			return nil, fmt.Errorf("the GitHub token file is empty")
		}
		return func(context.Context) (string, error) { return value, nil }, nil
	}
	appID, err := os.ReadFile(appIDPath)
	if err != nil {
		return nil, fmt.Errorf("read the GitHub App ID: %w", err)
	}
	source := publish.AppTokenSource{AppID: strings.TrimSpace(string(appID)), KeyPath: appKeyPath}
	return func(ctx context.Context) (string, error) {
		return source.Token(ctx, headRepo)
	}, nil
}

// validateTargetsInsideRepo rejects target paths that resolve outside the checkout,
// which the tool would otherwise edit relative to the process working directory.
func validateTargetsInsideRepo(cfg *config.Config, repo string) error {
	root, err := filepath.Abs(repo)
	if err != nil {
		return fmt.Errorf("resolve --repo %s: %w", repo, err)
	}
	prefix := root + string(os.PathSeparator)
	for name, image := range cfg.Images {
		for _, target := range image.Targets {
			absolute, err := filepath.Abs(target.FilePath)
			if err != nil {
				return fmt.Errorf("resolve the %s target %s: %w", name, target.FilePath, err)
			}
			if !strings.HasPrefix(absolute, prefix) {
				return fmt.Errorf("target %s of %s resolves to %s, outside --repo %s; run the command from the directory the configuration targets are relative to", target.FilePath, name, absolute, repo)
			}
		}
	}
	return nil
}
