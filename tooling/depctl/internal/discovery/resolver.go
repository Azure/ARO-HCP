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

package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// CLiResolver resolves upstream versions with the tools the repository already
// uses: gh for GitHub releases and go list for module versions.
//
// It is constructed only by an online command; offline discovery never reaches
// this type.
type CLiResolver struct {
	// Directory is the Go module directory used for module lookups.
	Directory string
}

// NewCLIResolver returns a resolver rooted at the checkout.
func NewCLIResolver(root string) *CLiResolver {
	return &CLiResolver{Directory: filepath.Join(root, ".bingo")}
}

// LatestRelease returns the newest stable GitHub release tag.
func (r *CLiResolver) LatestRelease(ctx context.Context, repository string) (string, error) {
	runContext, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	command := exec.CommandContext(runContext, "gh", "api", "repos/"+repository+"/releases/latest")
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("gh api releases for %s: %w: %s", repository, err, strings.TrimSpace(stderr.String()))
	}
	var release map[string]json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &release); err != nil || release == nil {
		return "", fmt.Errorf("decode release for %s: %w", repository, err)
	}
	// Missing or null stability fields are not stable evidence: decoding them
	// into plain booleans would silently accept an incomplete response.
	for _, field := range []string{"draft", "prerelease"} {
		raw, present := release[field]
		if !present || isNullJSON(raw) {
			return "", fmt.Errorf("latest release for %s is missing or not stable", repository)
		}
		var value bool
		if err := json.Unmarshal(raw, &value); err != nil || value {
			return "", fmt.Errorf("latest release for %s is missing or not stable", repository)
		}
	}
	var tag string
	if err := json.Unmarshal(release["tag_name"], &tag); err != nil || tag == "" {
		return "", fmt.Errorf("latest release for %s is missing or not stable", repository)
	}
	return strings.TrimPrefix(tag, "v"), nil
}

// Reports whether a raw JSON value is explicitly null.
func isNullJSON(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// LatestModule returns the newest module version known to the Go toolchain.
func (r *CLiResolver) LatestModule(ctx context.Context, modulePath string) (string, error) {
	m, err := r.lookupModule(ctx, modulePath, "latest", false)
	if err != nil {
		return "", fmt.Errorf("resolve latest module: %w", err)
	}
	return m.Version, nil
}

type moduleRelease struct {
	Path, Version string
	Time          time.Time
	Versions      []string
	Error         *struct{ Err string }
}

// Ask Go for non-retracted versions only when planning routine updates.
func (r *CLiResolver) lookupModule(ctx context.Context, modulePath, query string, versions bool) (moduleRelease, error) {
	runContext, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	args := []string{"list", "-m", "-json"}
	if versions {
		args = append(args, "-versions")
	}
	command := exec.CommandContext(runContext, "go", append(args, modulePath+"@"+query)...)
	command.Dir = r.Directory
	command.Env = append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local", "GOFLAGS=")
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return moduleRelease{}, fmt.Errorf("go list %s@%s: %w: %s", modulePath, query, err, strings.TrimSpace(stderr.String()))
	}
	var m moduleRelease
	if err := json.Unmarshal(stdout.Bytes(), &m); err != nil {
		return moduleRelease{}, fmt.Errorf("decode module %s: %w", modulePath, err)
	}
	if m.Error != nil {
		return moduleRelease{}, fmt.Errorf("module lookup for %s failed: %s", modulePath, m.Error.Err)
	}
	if m.Path != modulePath || m.Version == "" || (query != "latest" && m.Version != query) {
		return moduleRelease{}, fmt.Errorf("module lookup for %s@%s returned an unexpected result", modulePath, query)
	}
	return m, nil
}

// BingoPin returns the module path and pinned version of one tool module.
//
// Trusted validation uses it to confirm that a plan's edit site and current
// version come from the repository, instead of trusting the record.
func BingoPin(ctx context.Context, root, tool string) (string, string, error) {
	return bingoRequirement(ctx, filepath.Join(root, ".bingo"), tool+".mod")
}

// CIToolVariables returns the CI version variables the repository maps to
// upstream repositories.
func CIToolVariables(ctx context.Context, root string) (map[string]string, error) {
	metadata, err := toolMetadata(ctx, filepath.Join(root, "dev-infrastructure", "openshift-ci", "update-tool-versions.sh"))
	if err != nil {
		return nil, err
	}
	variables := make(map[string]string, len(metadata))
	for _, tool := range metadata {
		if tool.Variable != "" && tool.Repository != "" {
			variables[tool.Variable] = tool.Repository
		}
	}
	if len(variables) == 0 {
		return nil, fmt.Errorf("no CI tool variables were discovered")
	}
	return variables, nil
}

// CIPin returns the version currently pinned for one CI tool variable.
//
// Trusted validation uses it to bind a plan's recorded baseline to the
// repository instead of an inventory record.
func CIPin(ctx context.Context, root, variable string) (string, error) {
	content, err := os.ReadFile(filepath.Join(root, "dev-infrastructure", "openshift-ci", "versions.mk"))
	if err != nil {
		return "", err
	}
	value, ok := makeVariable(string(content), variable)
	if !ok {
		return "", fmt.Errorf("variable %s is not assigned exactly once", variable)
	}
	return value, nil
}

// CIArg returns the Dockerfile default of one CI build argument.
//
// The image and versions.mk must agree, so validation checks both sides of the
// pair against the repository instead of trusting a plan record.
func CIArg(ctx context.Context, root, variable string) (string, error) {
	content, err := os.ReadFile(filepath.Join(root, "dev-infrastructure", "openshift-ci", "Dockerfile"))
	if err != nil {
		return "", err
	}
	pattern := regexp.MustCompile(`(?m)^ARG ` + regexp.QuoteMeta(variable) + `=(\S+)\s*$`)
	matches := pattern.FindAllStringSubmatch(string(content), -1)
	if len(matches) != 1 {
		return "", fmt.Errorf("ARG %s is not defined exactly once", variable)
	}
	return matches[0][1], nil
}
