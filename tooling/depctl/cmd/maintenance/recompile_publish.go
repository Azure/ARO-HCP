// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	gh "github.com/google/go-github/v69/github"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge/ghapi"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/orchestration"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

const recompileMarker = "<!-- agentic-workflow-compiler-upgrade -->"

type recompilePublisher struct {
	params     orchestration.RecompileParams
	client     *githublib.Client
	maintain   func(context.Context, orchestration.MaintenanceAction) error
	push       func(context.Context, string, string, string, string, bool) error
	remoteHead func(context.Context, string) (string, error)
}

// Supplies the shared publisher, no-force Git push and existing maintenance guard.
func completeRecompilePublisher(params orchestration.RecompileParams) (*recompilePublisher, error) {
	maintenance, err := ghapi.NewMaintenance(params.Repository)
	if err != nil {
		return nil, fmt.Errorf("build compiler maintenance client: %w", err)
	}
	api := gh.NewClient(&http.Client{Timeout: 2 * time.Minute}).WithAuthToken(os.Getenv("GH_TOKEN"))
	client, err := githublib.NewClient(params.Repository, api)
	if err != nil {
		return nil, fmt.Errorf("build compiler publisher: %w", err)
	}
	client, err = client.WithActor(orchestration.RecompileActor)
	if err != nil {
		return nil, fmt.Errorf("bind compiler publisher to the repository robot: %w", err)
	}
	repo, err := repository.Open(".")
	if err != nil {
		return nil, fmt.Errorf("open compiler publication checkout: %w", err)
	}
	git := repository.PublicationGit{Repo: repo, Remote: "https://github.com/" + params.Repository + ".git", BaseRef: params.Base}
	engine := orchestration.New(orchestration.Deps{Forge: maintenance})
	return &recompilePublisher{params: params, client: client, push: git.Push, remoteHead: git.RemoteHead, maintain: func(ctx context.Context, action orchestration.MaintenanceAction) error {
		_, _, err := engine.ExecuteMaintenance(ctx, action, maintenance)
		return err
	}}, nil
}

// Installs the chosen official compiler and sets the author in the workflow checkout.
func (p recompilePreparation) bootstrap(ctx context.Context, version string) (string, error) {
	env := p.readTokenEnv()
	if version != "" {
		raw, err := runPreparationCommand(ctx, env, "gh", "api", "repos/github/gh-aw/releases/tags/"+version, "--jq", `select(.prerelease == false and .draft == false) | .tag_name`)
		if err != nil {
			return "", fmt.Errorf("read compiler release %s: %w", version, err)
		}
		if strings.TrimSpace(string(raw)) != version {
			return "", fmt.Errorf("compiler release %s is not stable", version)
		}
	}
	if version == "" {
		raw, err := runPreparationCommand(ctx, env, "gh", "api", "repos/github/gh-aw/releases/latest", "--jq", ".tag_name")
		if err != nil {
			return "", err
		}
		version = strings.TrimSpace(string(raw))
		if !recompileVersion.MatchString(version) {
			return "", fmt.Errorf("upstream compiler release %q is not a stable version", version)
		}
	}
	if err := p.step(ctx, env, "gh", "extension", "install", "github/gh-aw", "--pin", version); err != nil {
		return "", err
	}
	const actor = orchestration.RecompileActor
	value, err := runPreparationCommand(ctx, env, "gh", "api", "users/"+actor, "--jq", ".id")
	if err != nil {
		return "", err
	}
	id, err := strconv.ParseUint(strings.TrimSpace(string(value)), 10, 64)
	if err != nil || id == 0 {
		return "", errors.New("could not resolve the repository robot's user ID")
	}
	if err := p.step(ctx, nil, "git", "config", "--local", "user.name", actor); err != nil {
		return "", err
	}
	if err := p.step(ctx, nil, "git", "config", "--local", "user.email", fmt.Sprintf("%d+%s@users.noreply.github.com", id, actor)); err != nil {
		return "", err
	}
	return version, nil
}

// Checks the live base before spending effort on, or releasing a hold for, a pinned request.
func (p recompilePublisher) checkBase(ctx context.Context, expected string) error {
	head, err := p.remoteHead(ctx, p.params.Base)
	if err != nil {
		return fmt.Errorf("read live compiler base: %w", err)
	}
	if head == "" {
		return fmt.Errorf("compiler base %s is missing", p.params.Base)
	}
	if head != expected {
		return repository.ErrPublicationBaseMoved
	}
	return nil
}

// Publishes the exact verified commit or refreshes the existing robot branch without rewriting its PR body.
func (p recompilePublisher) publish(ctx context.Context, target orchestration.RecompileTarget, regenerated bool, baseRef string, pinned bool) (string, error) {
	refs, err := runPreparationCommand(ctx, nil, "git", "rev-parse", baseRef, "HEAD")
	if err != nil {
		return "", err
	}
	base, head, _ := strings.Cut(strings.TrimSpace(string(refs)), "\n")
	// GitHub reports only the destination filename for a rename. Preparation
	// checks both paths independently before allowing publication.
	files, err := recompileChangedPaths(ctx, "--find-renames", base+"..."+head)
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", errors.New("verified compiler candidate has no pull request changes")
	}
	old := target.Head
	unchanged := false
	if target.Existing {
		observed, err := p.client.PullRequest(ctx, target.Number)
		if err != nil {
			return "", fmt.Errorf("verify compiler proposal #%d before publication: %w", target.Number, err)
		}
		if observed.Author != orchestration.RecompileActor || observed.HeadRef != target.Branch || observed.State != "open" || observed.HeadSHA != target.Head {
			return "", fmt.Errorf("compiler proposal #%d changed before publication", target.Number)
		}
		action := orchestration.MaintenanceAction{Mode: "verify-upgrade", Repository: p.params.Repository, Number: target.Number, Head: target.Head, Kind: "upgrade"}
		if err := p.maintain(ctx, action); err != nil {
			return "", fmt.Errorf("verify compiler proposal #%d before publication: %w", target.Number, err)
		}
	} else {
		// A run branch already at the candidate head is an interrupted
		// publication; the same run resumes it instead of failing.
		old, err = p.remoteHead(ctx, target.Branch)
		if err != nil {
			return "", fmt.Errorf("read remote compiler branch before publication: %w", err)
		}
		unchanged = old == head
		if unchanged {
			old = head
		}
	}
	if err := p.push(ctx, base, target.Branch, old, head, unchanged); err != nil {
		return "", fmt.Errorf("publish verified compiler branch: %w", err)
	}
	if target.Existing {
		observed, err := p.client.PullRequest(ctx, target.Number)
		if err != nil {
			return "", fmt.Errorf("verify refreshed compiler proposal: %w", err)
		}
		if observed.State != "open" || observed.Author != orchestration.RecompileActor || observed.HeadRepo != p.params.Repository ||
			observed.HeadRef != target.Branch || observed.BaseRef != p.params.Base || observed.HeadSHA != head {
			return "", errors.New("refreshed compiler proposal does not match the verified branch and head")
		}
		if pinned {
			if err := p.checkBase(ctx, base); err != nil {
				return "", err
			}
		}
		if regenerated {
			action := orchestration.MaintenanceAction{Mode: "release-regenerated", Repository: p.params.Repository, Number: target.Number, Head: head, Kind: "upgrade", PreviousHead: old}
			if err := p.maintain(ctx, action); err != nil {
				return "", fmt.Errorf("release regenerated compiler proposal #%d: %w", target.Number, err)
			}
		}
		return observed.URL(p.params.Repository), nil
	}
	body := "[AROSLSRE-2267](https://redhat.atlassian.net/browse/AROSLSRE-2267)\n\n" + (githublib.PRDescription{
		What:    "Reconciles the agentic workflow compiler, download-artifact pin, or Copilot compiler setup.",
		Why:     "Keeps scheduled workflows on a supported gh-aw release and a current artifact download action.",
		Testing: "YAML formatting and config checks pass before publication. Compiler and artifact updates also run strict workflow compilation. Normal PR CI gates the merge.",
	}).Markdown() + "\n\n" + recompileMarker
	receipt, err := p.client.Publish(ctx, githublib.PublicationRequest{
		HeadRepository: p.params.Repository, HeadRef: target.Branch, ExpectedHead: head,
		BaseRef: p.params.Base, ExpectedBase: base, Actor: orchestration.RecompileActor,
		Title: orchestration.RecompileTitle, Body: body, Marker: recompileMarker, ExpectedFiles: files,
		ReadyForReview: true, RecordWorkflowRun: true,
	})
	if err != nil {
		return "", fmt.Errorf("publish compiler proposal: %w", err)
	}
	return receipt.URL, nil
}
