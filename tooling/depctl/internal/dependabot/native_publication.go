// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	gh "github.com/google/go-github/v69/github"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// NativePublisher publishes authorized native dependency replacements with explicit credentials.
type NativePublisher struct {
	repository, owner, repo string
	api, ci, writer         *gh.Client
	shared                  *githublib.Client
}

// NativePublisherOption configures an authenticated publisher dependency without reading credentials.
type NativePublisherOption func(*NativePublisher) error

// WithNativePublicationClients injects separate App readers/writers and the CI evidence reader.
func WithNativePublicationClients(api, ci, writer *gh.Client) NativePublisherOption {
	return func(p *NativePublisher) error {
		if api == nil || ci == nil || writer == nil {
			return fmt.Errorf("native publication requires API, CI and writer clients")
		}
		p.api, p.ci, p.writer = api, ci, writer
		return nil
	}
}

// WithNativeInventoryClients supplies read-only API and CI clients without enabling publication.
func WithNativeInventoryClients(api, ci *gh.Client) NativePublisherOption {
	return func(p *NativePublisher) error {
		if api == nil || ci == nil {
			return fmt.Errorf("native inventory requires API and CI clients")
		}
		p.api, p.ci, p.writer = api, ci, nil
		return nil
	}
}

var nativePublicationRepository = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// NewNativePublisher binds one repository to caller-supplied SDK clients without authentication side effects.
func NewNativePublisher(slug string, options ...NativePublisherOption) (*NativePublisher, error) {
	if !nativePublicationRepository.MatchString(slug) {
		return nil, fmt.Errorf("repository must be OWNER/REPO")
	}
	parts := strings.Split(slug, "/")
	p := &NativePublisher{repository: slug, owner: parts[0], repo: parts[1]}
	for _, option := range options {
		if option == nil {
			return nil, fmt.Errorf("nil native publisher option")
		}
		if err := option(p); err != nil {
			return nil, fmt.Errorf("configure native publisher: %w", err)
		}
	}
	if p.api == nil || p.ci == nil {
		return nil, fmt.Errorf("native maintenance requires injected API and CI clients")
	}
	shared, err := githublib.NewClient(slug, p.api)
	if err != nil {
		return nil, fmt.Errorf("construct publication reader: %w", err)
	}
	shared, err = shared.WithCIReader(p.ci)
	if err != nil {
		return nil, fmt.Errorf("construct publication CI reader: %w", err)
	}
	p.shared = shared
	if p.writer != nil {
		shared, err = shared.WithWriter(p.writer)
		if err != nil {
			return nil, fmt.Errorf("construct publication writer: %w", err)
		}
		p.shared, err = shared.WithActor(nativePublicationRobot)
		if err != nil {
			return nil, fmt.Errorf("bind publication actor: %w", err)
		}
	}
	return p, nil
}

// PublicationBranch selects the authorized replacement head, or a base-scoped branch beside an abandoned one.
func (p *NativePublisher) publicationBranch(ctx context.Context, git repository.PublicationGit, request nativePublicationRequest, authorization nativePublicationAuthorization) (string, error) {
	branch := "native-dependabot-" + authorization.group["group"].(string)
	if authorization.existing != nil {
		return authorization.existing.GetHead().GetRef(), nil
	}
	old, err := git.RemoteHead(ctx, branch)
	if err != nil || old == "" {
		return branch, err
	}
	if err := git.Fetch(ctx, branch); err != nil {
		return "", err
	}
	message, err := git.Run(ctx, nil, "show", "-s", "--format=%B", old)
	if err != nil {
		return "", fmt.Errorf("read publication branch message: %w", err)
	}
	meta, err := nativePublicationMetadata(message)
	if err != nil || meta["group"] != authorization.group["group"] {
		return branch, nil
	}
	parents, err := git.Run(ctx, nil, "show", "-s", "--format=%P", old)
	if err != nil {
		return "", fmt.Errorf("read publication branch parents: %w", err)
	}
	base := ""
	for _, line := range strings.Split(message, "\n") {
		if strings.HasPrefix(line, "native-dependabot-base: ") {
			base = strings.TrimPrefix(line, "native-dependabot-base: ")
		}
	}
	if base == "" || base == request.ExpectedBaseSHA || strings.TrimSpace(parents) != base {
		return branch, nil
	}
	used, err := p.branchTipClaims(ctx, branch, old)
	if err != nil {
		return "", err
	}
	if used {
		return branch, nil
	}
	suffix := request.ExpectedBaseSHA
	if len(suffix) > 12 {
		suffix = suffix[:12]
	}
	return branch + "-" + suffix, nil
}

// BranchTipClaims reports whether any pull request owns the exact branch tip, and fails closed on error.
func (p *NativePublisher) branchTipClaims(ctx context.Context, branch, tip string) (bool, error) {
	options := &gh.PullRequestListOptions{State: "all", Head: p.owner + ":" + branch, ListOptions: gh.ListOptions{PerPage: 100}}
	pulls, _, err := p.api.PullRequests.List(ctx, p.owner, p.repo, options)
	if err != nil {
		return false, fmt.Errorf("list publication branch references: %w", err)
	}
	for _, pull := range pulls {
		if pull.GetHead().GetRef() == branch && pull.GetHead().GetSHA() == tip && pull.GetHead().GetRepo().GetFullName() == p.repository {
			return true, nil
		}
	}
	return false, nil
}

// NativePublishOptions identifies a validated request and the checkout whose exact origin is trusted.
type NativePublishOptions struct {
	Root    string
	Request *NativePublicationRequest
}

// Publish prepares an isolated Git tree, defers stale candidates before pushing, and publishes through the shared PR library.
func (p *NativePublisher) Publish(ctx context.Context, options NativePublishOptions) (result map[string]any, err error) {
	defer func() {
		if errors.Is(err, repository.ErrPublicationBaseMoved) && !errors.Is(err, githublib.ErrIndeterminate) {
			result = map[string]any{"status": "deferred", "reason": err.Error()}
			err = nil
		}
	}()
	if options.Request == nil {
		return map[string]any{"status": "no-request"}, nil
	}
	if p.writer == nil {
		return nil, fmt.Errorf("native publication requires an injected writer client")
	}
	request := options.Request.request
	paths, err := nativeValidatePublicationRequest(request)
	if err != nil {
		return nil, fmt.Errorf("validate publication request: %w", err)
	}
	if options.Root == "" {
		return nil, fmt.Errorf("publication checkout is required")
	}
	root, err := filepath.Abs(options.Root)
	if err != nil {
		return nil, fmt.Errorf("resolve publication checkout: %w", err)
	}
	authorization, err := p.authorize(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("authorize native publication: %w", err)
	}
	marker, err := nativeEncodePublicationMarker(authorization.group["group"], request.SourcePRs)
	if err != nil {
		return nil, err
	}
	title, _ := nativeSafeText(request.Title, true)
	summary, _ := nativeSafeText(request.Body, false)
	// Quote supplied Markdown so its headings stay inside What.
	quoteLines := strings.NewReplacer("\r\n", "\n> ", "\r", "\n> ", "\n", "\n> ")
	body := (githublib.PRDescription{
		What:    "> " + quoteLines.Replace(strings.TrimSpace(summary)),
		Why:     "Consolidates related Dependabot updates so affected consumers are checked together.",
		Testing: "depctl revalidates source PR heads, dependency coverage, and the candidate patch. The PR runs its normal CI checks.",
	}).Markdown() + "\n\n" + marker
	source := &repository.Repo{Path: root}
	origin, err := source.NativeGit(ctx, nil, "", "config", "--get", "remote.origin.url")
	if err != nil {
		return nil, fmt.Errorf("read publication origin: %w", err)
	}
	remote := strings.TrimSpace(string(origin))
	if remote != "https://github.com/"+p.repository && remote != "https://github.com/"+p.repository+".git" && remote != "git@github.com:"+p.repository+".git" {
		return nil, fmt.Errorf("publication origin is not the exact repository")
	}
	directory, err := os.MkdirTemp("", "native-dependabot-")
	if err != nil {
		return nil, fmt.Errorf("create isolated publication repository: %w", err)
	}
	defer os.RemoveAll(directory)
	git := repository.PublicationGit{Repo: &repository.Repo{Path: directory}, Remote: "https://github.com/" + p.repository + ".git"}
	if _, err := git.Run(ctx, nil, "init", "--quiet", "--template="); err != nil {
		return nil, fmt.Errorf("initialize publication repository: %w", err)
	}
	branch, err := p.publicationBranch(ctx, git, request, authorization)
	if err != nil {
		return nil, err
	}
	head, old, previous, unchanged, err := p.preparePublication(ctx, git, request, authorization, paths, marker, title, branch)
	if err != nil {
		return nil, err
	}
	if err := p.ensurePublicationLabel(ctx); err != nil {
		return nil, err
	}
	if err := p.recheckPublication(ctx, request, authorization, old, previous); err != nil {
		return nil, err
	}
	if err := git.Push(ctx, request.ExpectedBaseSHA, branch, old, head, unchanged); err != nil {
		return nil, err
	}
	if err := p.recheckPublication(ctx, request, authorization, head, previous); err != nil {
		return nil, fmt.Errorf("recheck after branch publication; inspect remote before retry: %w: %w", githublib.ErrIndeterminate, err)
	}
	previousMarker := ""
	if authorization.existing != nil {
		for _, line := range strings.Split(authorization.existing.GetBody(), "\n") {
			if strings.HasPrefix(line, "<!-- "+nativePublicationMarker) {
				previousMarker = line
			}
		}
	}
	receipt, err := p.shared.Publish(ctx, githublib.PublicationRequest{
		ExpectedNumber: authorization.existing.GetNumber(),
		ExpectedTitle:  authorization.existing.GetTitle(), ExpectedBody: authorization.existing.GetBody(),
		HeadRepository: p.repository, HeadRef: branch, ExpectedHead: head,
		BaseRef: "main", ExpectedBase: request.ExpectedBaseSHA,
		Actor: nativePublicationRobot, Marker: marker, PreviousMarker: previousMarker,
		Title: title, Body: body, ExpectedFiles: paths, ReadyForReview: true, RecordWorkflowRun: true,
	})
	if err != nil {
		return nil, fmt.Errorf("publish replacement PR: %w", err)
	}
	if authorization.existing == nil || !nativePublicationHasLabel(authorization.existing, nativePublicationLabel) {
		if _, _, err := p.writer.Issues.AddLabelsToIssue(ctx, p.owner, p.repo, receipt.Number, []string{nativePublicationLabel}); err != nil {
			return nil, fmt.Errorf("label replacement; inspect before retry: %w: %w", githublib.ErrIndeterminate, err)
		}
	}
	final, err := p.pullDetail(ctx, receipt.Number)
	if err != nil {
		return nil, fmt.Errorf("read published replacement: %w: %w", githublib.ErrIndeterminate, err)
	}
	metadata, err := p.validateReplacement(final, false, false)
	expected, decodeErr := nativePublicationMetadata(marker)
	if err != nil || decodeErr != nil || final.GetHead().GetSHA() != head || final.GetTitle() != title || final.GetBody() != receipt.ObservedBody || !reflect.DeepEqual(metadata, expected) {
		return nil, fmt.Errorf("published replacement verification failed: %w", githublib.ErrIndeterminate)
	}
	return map[string]any{"number": receipt.Number, "head_sha": head, "group": authorization.group["group"], "reused": authorization.existing != nil, "unchanged": unchanged}, nil
}

// Native marker serialization matches the existing canonical sorted JSON ownership protocol.
func nativeEncodePublicationMarker(group, sources any) (string, error) {
	if typed, ok := sources.([]nativePublicationSource); ok {
		canonical := make([]map[string]any, len(typed))
		for i, source := range typed {
			canonical[i] = map[string]any{"head_sha": source.HeadSHA, "number": source.Number}
		}
		sources = canonical
	}
	var body strings.Builder
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(map[string]any{"group": group, "sources": sources}); err != nil {
		return "", fmt.Errorf("encode native ownership marker: %w", err)
	}
	return "<!-- " + nativePublicationMarker + strings.TrimSuffix(body.String(), "\n") + " -->", nil
}

// Native publication history retains only identities that authorize predecessor reuse.
type nativePublicationHistory struct {
	number                           int
	authorLogin, authorType          string
	state                            string
	merged, draft                    bool
	headRepository, headRef, headSHA string
	baseRepository, baseRef          string
	mergeCommitSHA                   string
	hasMarker, hasLabel              bool
	ownership                        map[string]any
}

// NativePublicationHistoryIdentity excludes mutable repository metadata and unrelated PR prose.
func nativePublicationHistoryIdentity(pull *gh.PullRequest) (nativePublicationHistory, error) {
	identity := nativePublicationHistory{
		number:      pull.GetNumber(),
		authorLogin: pull.GetUser().GetLogin(), authorType: pull.GetUser().GetType(),
		state: pull.GetState(), merged: pull.GetMerged(), draft: pull.GetDraft(),
		headRepository: pull.GetHead().GetRepo().GetFullName(), headRef: pull.GetHead().GetRef(), headSHA: pull.GetHead().GetSHA(),
		baseRepository: pull.GetBase().GetRepo().GetFullName(), baseRef: pull.GetBase().GetRef(),
		mergeCommitSHA: pull.GetMergeCommitSHA(),
		hasMarker:      strings.Contains(pull.GetBody(), nativePublicationMarker),
		hasLabel:       nativePublicationHasLabel(pull, nativePublicationLabel),
	}
	ownership, err := nativePublicationMetadata(pull.GetBody())
	if err != nil {
		// Closed-unmerged entries block revival structurally, even without a valid ownership marker.
		if !pull.GetMerged() {
			return identity, nil
		}
		return identity, fmt.Errorf("read replacement #%d history ownership: %w", pull.GetNumber(), err)
	}
	identity.ownership = ownership
	return identity, nil
}

// NativePublicationHistoryInventory compares complete histories by PR number, independent of API ordering.
func nativePublicationHistoryInventory(merged, closed []*gh.PullRequest) (map[int]nativePublicationHistory, error) {
	if len(merged)+len(closed) == 0 {
		return nil, nil
	}
	history := make(map[int]nativePublicationHistory, len(merged)+len(closed))
	for _, inventory := range [][]*gh.PullRequest{merged, closed} {
		for _, pull := range inventory {
			identity, err := nativePublicationHistoryIdentity(pull)
			if err != nil {
				return nil, fmt.Errorf("read replacement history inventory: %w", err)
			}
			history[pull.GetNumber()] = identity
		}
	}
	return history, nil
}

// RecheckPublication repeats complete source/replacement inventory and hold authorization at each write boundary.
func (p *NativePublisher) recheckPublication(ctx context.Context, request nativePublicationRequest, original nativePublicationAuthorization, head string, previous *gh.PullRequest) error {
	fresh, err := p.authorize(ctx, request)
	if err != nil {
		return fmt.Errorf("recheck publication authorization: %w", err)
	}
	if !reflect.DeepEqual(fresh.group, original.group) {
		return fmt.Errorf("source intent changed before publication")
	}
	if (fresh.existing == nil) != (original.existing == nil) {
		return fmt.Errorf("replacement inventory changed before publication")
	}
	if original.existing != nil && (fresh.existing.GetNumber() != original.existing.GetNumber() || fresh.existing.GetHead().GetSHA() != head || fresh.existing.GetBody() != original.existing.GetBody() || fresh.existing.GetTitle() != original.existing.GetTitle()) {
		return fmt.Errorf("replacement authorization changed before publication")
	}
	freshHistory, err := nativePublicationHistoryInventory(fresh.merged, fresh.closed)
	if err != nil {
		return fmt.Errorf("recheck replacement history: %w", err)
	}
	originalHistory, err := nativePublicationHistoryInventory(original.merged, original.closed)
	if err != nil {
		return fmt.Errorf("read original replacement history: %w", err)
	}
	if !reflect.DeepEqual(freshHistory, originalHistory) {
		return fmt.Errorf("replacement history changed before publication")
	}
	if previous != nil {
		detail, err := p.pullDetail(ctx, previous.GetNumber())
		if err != nil {
			return fmt.Errorf("reread merged predecessor: %w", err)
		}
		currentIdentity, err := nativePublicationHistoryIdentity(detail)
		if err != nil {
			return fmt.Errorf("reread merged predecessor identity: %w", err)
		}
		previousIdentity, err := nativePublicationHistoryIdentity(previous)
		if err != nil {
			return fmt.Errorf("read original merged predecessor identity: %w", err)
		}
		if !reflect.DeepEqual(currentIdentity, previousIdentity) {
			return fmt.Errorf("merged predecessor authorization changed")
		}
		if _, err := p.validateReplacement(detail, true, false); err != nil {
			return fmt.Errorf("revalidate merged predecessor: %w", err)
		}
	}
	return nil
}

// EnsurePublicationLabel creates only the fixed label and verifies its immutable positive identity.
func (p *NativePublisher) ensurePublicationLabel(ctx context.Context) error {
	label, _, err := p.api.Issues.GetLabel(ctx, p.owner, p.repo, nativePublicationLabel)
	var response *gh.ErrorResponse
	if errors.As(err, &response) && response.Response != nil && response.Response.StatusCode == http.StatusNotFound {
		_, _, createErr := p.writer.Issues.CreateLabel(ctx, p.owner, p.repo, &gh.Label{Name: gh.Ptr(nativePublicationLabel), Color: gh.Ptr("0366d6"), Description: gh.Ptr("Validated native Dependabot replacement maintained by gh-aw-recompile")})
		response = nil
		if createErr != nil && (!errors.As(createErr, &response) || response.Response == nil || response.Response.StatusCode != http.StatusUnprocessableEntity) {
			return fmt.Errorf("create fixed label; inspect before retry: %w: %w", githublib.ErrIndeterminate, createErr)
		}
		label, _, err = p.api.Issues.GetLabel(ctx, p.owner, p.repo, nativePublicationLabel)
	}
	if err != nil {
		return fmt.Errorf("read fixed publication label: %w", err)
	}
	if label == nil || label.GetName() != nativePublicationLabel || label.GetID() <= 0 {
		return fmt.Errorf("fixed dependency-upgrade label could not be verified")
	}
	return nil
}
