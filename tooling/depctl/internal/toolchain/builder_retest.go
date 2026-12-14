// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package toolchain

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/version"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	automation "github.com/Azure/ARO-HCP/tooling/github"
)

const builderRetestKey = "go-builder-retest"

var (
	compilerJobName  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	compilerRunID    = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	compilerMismatch = regexp.MustCompile(`^go: (?:[^ ]*/)?go\.work requires go >= ([0-9.]+) \(running go ([0-9.]+); GOTOOLCHAIN=local\)\r?$`)
)

// Selects current, immutable Prow failures older than the promoted compiler observation.
func compilerRetestTargets(snapshot automation.Snapshot, target string, evidence BuilderEvidence) []automation.Status {
	pull := snapshot.Pull
	if pull.State != "open" || pull.Draft || pull.Merged || pull.Author != goUpgradeActor ||
		pull.HeadRepo != Repository || pull.BaseRepo != Repository || pull.BaseRef != "main" ||
		!strings.HasPrefix(pull.HeadRef, goUpgradeBranchPrefix+target+"-") ||
		!slices.Contains(strings.Split(pull.Body, "\n"), "<!-- depctl-go-toolchain:"+target+" -->") ||
		slices.Contains(pull.Labels, "do-not-merge/hold") {
		return nil
	}
	marker := automation.CommentMarker(builderRetestKey, pull.HeadSHA)
	if marker == "" {
		return nil
	}
	for _, comment := range snapshot.Comments {
		if comment.Author == goUpgradeActor && slices.Contains(strings.Split(comment.Body, "\n"), marker) {
			return nil
		}
	}
	latest := make(map[string]automation.Status)
	for _, status := range snapshot.Statuses {
		if strings.HasPrefix(status.Context, "ci/prow/") && status.ID > latest[status.Context].ID {
			latest[status.Context] = status
		}
	}
	var failures []automation.Status
	for _, status := range latest {
		// Prow reports untriggered optional jobs as pending without a run URL.
		if (status.State == "pending" || status.State == "expected") && status.TargetURL != "" {
			return nil
		}
		if status.State != "failure" || compilerFailurePath(pull.Number, status) == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, status.CreatedAt)
		if err == nil && at.Before(evidence.FinishedAt) {
			failures = append(failures, status)
		}
	}
	slices.SortFunc(failures, func(a, b automation.Status) int { return strings.Compare(a.Context, b.Context) })
	return failures
}

// Accepts only canonical Prow artifacts for this PR and the named status context.
func compilerFailurePath(number int, status automation.Status) string {
	job := strings.TrimPrefix(status.Context, "ci/prow/")
	if !compilerJobName.MatchString(job) {
		return ""
	}
	prefix := "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/" +
		strconv.Itoa(number) + "/pull-ci-Azure-ARO-HCP-main-" + job + "/"
	id, ok := strings.CutPrefix(status.TargetURL, prefix)
	if !ok || !compilerRunID.MatchString(id) {
		return ""
	}
	return strings.TrimPrefix(status.TargetURL, "https://prow.ci.openshift.org/view/gs/")
}

// Confirms that the exact failed Prow run hit the Go version guard on this PR head.
func compilerFailure(ctx context.Context, client *http.Client, path, head, target string, evidence BuilderEvidence) (bool, error) {
	metadata, err := compilerArtifact(ctx, client, path+"/finished.json")
	if err != nil {
		return false, err
	}
	var finished struct {
		Result    string `json:"result"`
		Revision  string `json:"revision"`
		Timestamp int64  `json:"timestamp"`
	}
	err = json.NewDecoder(io.LimitReader(metadata, 64<<10)).Decode(&finished)
	metadata.Close()
	if err != nil {
		return false, fmt.Errorf("decode Prow failure metadata: %w", err)
	}
	if finished.Result != "FAILURE" || finished.Revision != head || finished.Timestamp <= 0 || !time.Unix(finished.Timestamp, 0).Before(evidence.FinishedAt) {
		return false, nil
	}
	log, err := compilerArtifact(ctx, client, path+"/build-log.txt")
	if err != nil {
		return false, err
	}
	defer log.Close()
	scanner := bufio.NewScanner(io.LimitReader(log, 8<<20))
	scanner.Buffer(make([]byte, 4096), 256<<10)
	for scanner.Scan() {
		match := compilerMismatch.FindStringSubmatch(scanner.Text())
		if len(match) > 0 && match[1] == target && patchVersion.MatchString("go"+match[2]) && version.Compare("go"+match[2], "go"+target) < 0 {
			return true, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return false, fmt.Errorf("read compiler failure from Prow log: %w", err)
	}
	return false, nil
}

// Opens one artifact in the trusted public Prow bucket.
func compilerArtifact(ctx context.Context, client *http.Client, path string) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://storage.googleapis.com/"+path, nil)
	if err != nil {
		return nil, fmt.Errorf("construct Prow artifact request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("get Prow artifact: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("get Prow artifact %s: HTTP %d", path, response.StatusCode)
	}
	return response.Body, nil
}

// Requests one head-bound retry for the jobs whose failure predates builder readiness.
func retestBuilderFailures(ctx context.Context, client *automation.Client, httpClient *http.Client, pull automation.PullRequest, plan *Plan) (string, error) {
	target, evidence := plan.Target, *plan.Builder
	snapshot, err := client.Snapshot(ctx, pull.Number, pull.HeadSHA)
	if err != nil {
		return "", fmt.Errorf("read Go upgrade PR for builder recovery: %w", err)
	}
	var jobs, links []string
	for _, status := range compilerRetestTargets(snapshot, target, evidence) {
		failed, err := compilerFailure(ctx, httpClient, compilerFailurePath(pull.Number, status), pull.HeadSHA, target, evidence)
		if err != nil {
			return "", fmt.Errorf("diagnose %s: %w", status.Context, err)
		}
		if !failed {
			continue
		}
		job := strings.TrimPrefix(status.Context, "ci/prow/")
		jobs = append(jobs, job)
		links = append(links, "["+job+"]("+status.TargetURL+")")
	}
	if len(jobs) == 0 {
		return "", nil
	}
	base, err := defaultHead(ctx, plan.Repo)
	if err != nil {
		return "", fmt.Errorf("resolve current base before compiler retest: %w", err)
	}
	if err := checkPublicationBase(ctx, *plan, base); err != nil {
		if errors.Is(err, ErrBlocked) {
			return err.Error(), nil
		}
		return "", fmt.Errorf("recheck Go target before compiler retest: %w", err)
	}
	fresh, err := client.Snapshot(ctx, pull.Number, pull.HeadSHA)
	if err != nil {
		return "", fmt.Errorf("recheck Go upgrade PR before retry: %w", err)
	}
	if !slices.Equal(compilerRetestTargets(snapshot, target, evidence), compilerRetestTargets(fresh, target, evidence)) {
		return "", nil
	}
	body := "/test " + strings.Join(jobs, " ") + "\n\n" +
		"These Prow runs used a compiler older than Go " + target + ": " + strings.Join(links, ", ") + ".\n" +
		"The [published builder check](https://prow.ci.openshift.org/view/gs/test-platform-results-public/logs/periodic-ci-Azure-ARO-HCP-main-go-builder-readiness/" + evidence.BuildID + ") reports `" + evidence.Version + "`."
	receipt, err := client.PostComment(ctx, pull.Number, pull.HeadSHA, builderRetestKey, body)
	if err != nil {
		return "", fmt.Errorf("request builder recovery for Go PR %d: %w", pull.Number, err)
	}
	return "Builder recovery comment: " + receipt.Outcome, nil
}
