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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	builderResultsRoot = "https://storage.googleapis.com/test-platform-results-public/logs/periodic-ci-Azure-ARO-HCP-main-go-builder-readiness/"
	builderMarker      = "ARO_HCP_PROW_GO_VERSION="
	// The Prow job runs daily at 02:50 UTC; allow six hours for scheduling and completion.
	builderMaxAge      = 30 * time.Hour
	builderMetadataMax = 16 << 10
	builderLogMax      = 16 << 20
	builderLineMax     = 256 << 10
)

var builderBuildID = regexp.MustCompile(`^[1-9][0-9]*$`)

// BuilderEvidence identifies the successful Prow job that observed the builder Go version.
type BuilderEvidence struct {
	Version    string    `json:"version"`
	BuildID    string    `json:"build_id"`
	FinishedAt time.Time `json:"finished_at"`
}

// ReadBuilderEvidence resolves the latest job and accepts only fresh, successful proof.
func readBuilderEvidence(ctx context.Context, client *http.Client) (BuilderEvidence, error) {
	// Never let an artifact redirect proof retrieval outside the trusted job root.
	artifactClient := *client
	artifactClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	latest, err := readBuilderMetadata(ctx, &artifactClient, "latest-build.txt")
	if err != nil {
		return BuilderEvidence{}, fmt.Errorf("resolve latest Prow builder readiness build: %w", err)
	}
	buildID := strings.TrimSpace(string(latest))
	if !builderBuildID.MatchString(buildID) {
		return BuilderEvidence{}, blockedf("Prow builder readiness latest-build.txt does not contain a decimal build ID")
	}

	finishedData, err := readBuilderMetadata(ctx, &artifactClient, buildID+"/finished.json")
	if err != nil {
		return BuilderEvidence{}, fmt.Errorf("read Prow builder readiness result for build %s: %w", buildID, err)
	}
	var finished struct {
		Result    string `json:"result"`
		Passed    bool   `json:"passed"`
		Timestamp int64  `json:"timestamp"`
	}
	if err := json.Unmarshal(finishedData, &finished); err != nil {
		return BuilderEvidence{}, blockedf("Prow builder readiness build %s has malformed finished.json: %v", buildID, err)
	}
	if finished.Result != "SUCCESS" || !finished.Passed {
		return BuilderEvidence{}, blockedf("Prow builder readiness build %s did not pass (result %q, passed %t)", buildID, finished.Result, finished.Passed)
	}
	finishedAt := time.Unix(finished.Timestamp, 0).UTC()
	now := time.Now()
	if finished.Timestamp <= 0 || finishedAt.After(now) {
		return BuilderEvidence{}, blockedf("Prow builder readiness build %s has an invalid completion timestamp", buildID)
	}
	if finishedAt.Before(now.Add(-builderMaxAge)) {
		return BuilderEvidence{}, blockedf("Prow builder readiness build %s finished at %s, more than %s ago", buildID, finishedAt.Format(time.RFC3339), builderMaxAge)
	}

	body, err := openBuilderArtifact(ctx, &artifactClient, buildID+"/artifacts/test/build-log.txt")
	if err != nil {
		return BuilderEvidence{}, fmt.Errorf("open Prow builder readiness log for build %s: %w", buildID, err)
	}
	defer body.Close()
	observed, err := scanBuilderVersion(body)
	if err != nil {
		return BuilderEvidence{}, fmt.Errorf("read Prow builder readiness log for build %s: %w", buildID, err)
	}
	return BuilderEvidence{Version: observed, BuildID: buildID, FinishedAt: finishedAt}, nil
}

// OpenBuilderArtifact fetches an exact artifact from the public Prow results bucket.
func openBuilderArtifact(ctx context.Context, client *http.Client, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, builderResultsRoot+path, nil)
	if err != nil {
		return nil, fmt.Errorf("construct artifact request for %s: %w", path, err)
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", path, err)
	}
	if res.StatusCode == http.StatusOK {
		return res.Body, nil
	}
	res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, blockedf("Prow builder readiness artifact %s is not available yet", path)
	}
	return nil, fmt.Errorf("fetch %s: HTTP %d", path, res.StatusCode)
}

// ReadBuilderMetadata reads a small artifact, rejecting truncation at the size limit.
func readBuilderMetadata(ctx context.Context, client *http.Client, path string) ([]byte, error) {
	body, err := openBuilderArtifact(ctx, client, path)
	if err != nil {
		return nil, fmt.Errorf("open builder metadata: %w", err)
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, builderMetadataMax+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(data) > builderMetadataMax {
		return nil, fmt.Errorf("builder readiness artifact %s exceeds %d bytes", path, builderMetadataMax)
	}
	return data, nil
}

// ScanBuilderVersion requires exactly one valid line and verifies the entire bounded log.
func scanBuilderVersion(log io.Reader) (string, error) {
	limited := &io.LimitedReader{R: log, N: builderLogMax + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(nil, builderLineMax)
	var observed string
	markers := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.HasPrefix(line, []byte(builderMarker)) {
			continue
		}
		markers++
		candidate := line[len(builderMarker):]
		if markers == 1 && bytes.HasPrefix(candidate, []byte("go1.")) && patchVersion.Match(candidate) {
			observed = string(candidate)
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("scan builder log: %w", err)
	}
	if limited.N == 0 {
		return "", fmt.Errorf("builder readiness log exceeds %d bytes", builderLogMax)
	}
	if markers != 1 || observed == "" {
		return "", blockedf("Prow builder readiness log must contain exactly one valid %sgo1.x.y marker line", builderMarker)
	}
	return observed, nil
}
