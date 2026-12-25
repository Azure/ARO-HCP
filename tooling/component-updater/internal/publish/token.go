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

package publish

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// BuildTokenSource resolves the credential a publication uses: a static token
// file, GitHub App credentials, or the dry-run guard that never authenticates.
// A dry run never reads a credential file, whatever flags it was given.
func BuildTokenSource(dryRun bool, tokenPath, appIDPath, appKeyPath, repository string) (TokenSource, error) {
	if dryRun {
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
	source := AppTokenSource{AppID: strings.TrimSpace(string(appID)), KeyPath: appKeyPath}
	return func(ctx context.Context) (string, error) {
		return source.Token(ctx, repository)
	}, nil
}
