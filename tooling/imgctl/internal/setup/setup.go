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

// Package setup builds the registry, YAML and credential dependencies of a run.
package setup

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/clients"
	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/config"
	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/publish"
	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/updater"
	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/yaml"
)

// BuildUpdater resolves the registry clients and YAML editors a configuration needs.
func BuildUpdater(cfg *config.Config, dryRun, forceUpdate bool, outputFile, outputFormat string, out io.Writer) (*updater.Updater, error) {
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
	return updater.New(cfg, registryClients, yamlEditors,
		updater.WithDryRun(dryRun),
		updater.WithForceUpdate(forceUpdate),
		updater.WithOutput(outputFile, outputFormat),
		updater.WithOut(out),
	), nil
}

// BuildTokenSource returns the GitHub credential publication uses.
func BuildTokenSource(dryRun bool, tokenPath, appIDPath, appKeyPath, headRepo string) (publish.TokenSource, error) {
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
