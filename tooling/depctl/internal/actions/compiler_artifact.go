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

package actions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

const artifactAction = "actions/download-artifact"
const compilerCachePath = ".github/aw/actions-lock.json"

// PrepareCompilerArtifact returns an updated compiler cache and its target SHA only when the generated pin is outdated.
func PrepareCompilerArtifact(ctx context.Context, read ReadFunc, repo *repository.Repo, ref string) ([]byte, string, error) {
	pins, err := compilerArtifactPins(ctx, repo, ref)
	if err != nil || len(pins) == 0 {
		return nil, "", err
	}
	resolved, err := actionResolve(ctx, read, artifactAction, pins)
	if err != nil {
		return nil, "", fmt.Errorf("resolve compiler artifact pin: %w", err)
	}
	latest := resolved.latest
	current := true
	for _, pin := range pins {
		current = current && pin.Pin == latest.SHA
	}
	if current {
		return nil, "", nil
	}
	data, err := repo.NativeGit(ctx, nil, "", "show", ref+":"+compilerCachePath)
	if err != nil {
		return nil, "", fmt.Errorf("read compiler cache: %w", err)
	}
	value, err := policy.DecodeEvidence(data)
	if err != nil {
		return nil, "", fmt.Errorf("decode compiler cache: %w", err)
	}
	cache, err := policy.EvidenceObject(value)
	if err != nil {
		return nil, "", fmt.Errorf("read compiler cache object: %w", err)
	}
	entries, ok := cache["entries"].(map[string]any)
	if !ok {
		return nil, "", errors.New("compiler cache has no entries object")
	}
	for key := range entries {
		if strings.HasPrefix(key, artifactAction+"@") {
			delete(entries, key)
		}
	}
	entries[artifactAction+"@"+latest.Tag] = map[string]string{"repo": artifactAction, "version": latest.Tag, "sha": latest.SHA}
	data, err = json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return nil, "", fmt.Errorf("encode compiler cache: %w", err)
	}
	return append(data, '\n'), latest.SHA, nil
}

// VerifyCompilerArtifact checks the staged compiler cache and every staged artifact pin.
func VerifyCompilerArtifact(ctx context.Context, repo *repository.Repo, sha string, prepared []byte) error {
	want, err := policy.DecodeEvidence(prepared)
	if err != nil {
		return fmt.Errorf("decode prepared compiler cache: %w", err)
	}
	data, err := repo.NativeGit(ctx, nil, "", "show", ":"+compilerCachePath)
	if err != nil {
		return fmt.Errorf("read staged compiler cache: %w", err)
	}
	got, err := policy.DecodeEvidence(data)
	if err != nil {
		return fmt.Errorf("decode staged compiler cache: %w", err)
	}
	if !reflect.DeepEqual(got, want) {
		return errors.New("staged compiler cache differs from the prepared cache")
	}
	pins, err := compilerArtifactPins(ctx, repo, "")
	if err != nil {
		return err
	}
	if len(pins) == 0 {
		return errors.New("compiler did not emit any download-artifact pins")
	}
	for _, pin := range pins {
		if pin.Pin != sha {
			return fmt.Errorf("compiler emitted download-artifact pin %q, want %s", pin.Pin, sha)
		}
	}
	return nil
}

// Reads artifact uses lines from generated workflows in a commit or the index.
func compilerArtifactPins(ctx context.Context, repo *repository.Repo, ref string) ([]actionPin, error) {
	args := []string{"grep", "-h"}
	if ref == "" {
		args = append(args, "--cached")
	}
	args = append(args, "-E", `^[[:space:]]*(-[[:space:]]*)?uses:[[:space:]]*['"]?actions/download-artifact@`)
	if ref != "" {
		args = append(args, ref)
	}
	args = append(args, "--", ":(glob).github/workflows/**/*.lock.yml")
	data, err := repo.NativeGit(ctx, nil, "", args...)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil, nil // Git grep found no references.
		}
		return nil, fmt.Errorf("read compiled download-artifact references: %w", err)
	}
	var pins []actionPin
	for line := range strings.Lines(string(data)) {
		match := usesLine.FindStringSubmatch(strings.TrimRight(line, "\r\n"))
		if match == nil || !repository.IsCommit(match[3]) {
			return nil, errors.New("compiled download-artifact reference is not SHA-pinned")
		}
		pins = append(pins, actionPin{Pin: match[3]})
	}
	return pins, nil
}
