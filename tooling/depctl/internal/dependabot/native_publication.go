// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"fmt"
	"regexp"
	"strings"

	gh "github.com/google/go-github/v69/github"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

const (
	nativePublicationBot    = "dependabot[bot]"
	nativePublicationRobot  = "aro-hcp-robot[bot]"
	nativePublicationLabel  = "agentic-dependency-upgrade"
	nativePublicationMarker = "native-dependabot-maintenance:"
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
