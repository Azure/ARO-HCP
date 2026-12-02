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

package metricgate

import (
	"fmt"
	"strings"
)

// localUpstreams are the remote-tracking branches a local run compares
// against. CONTRIBUTING.md names the Azure/ARO-HCP remote "upstream" (with
// "origin" being a fork), while direct clones name it "origin".
var localUpstreams = []string{"upstream/main", "origin/main"}

// Base is the outcome of base commit resolution.
type Base struct {
	// Commit is the full SHA of the base commit; empty when Skip is set.
	Commit string
	// Source says where the base commit came from, for the log.
	Source string
	// Skip is set when the gate does not apply to this run; Reason says why.
	Skip bool
	// Warn is set when a local run is skipped because no base commit could be
	// found. Such a skip is reported as a warning.
	Warn   bool
	Reason string
}

// commitResolver is the subset of git operations that base resolution needs.
type commitResolver interface {
	// ResolveCommit returns the full SHA of a commit that exists locally.
	ResolveCommit(ref string) (string, error)
	// MergeBase returns the best common ancestor of two commits.
	MergeBase(a, b string) (string, error)
	// IsAncestor reports whether commit a is an ancestor of commit b.
	IsAncestor(a, b string) bool
}

// ResolveBase determines the commit the working tree is compared against:
//
//  1. an explicit reference (the --base-ref flag, BASE_REF in make);
//  2. Prow rehearsals (JOB_NAME=rehearse-*) are skipped: their PULL_BASE_SHA
//     belongs to openshift/release, not to this repository;
//  3. other Prow jobs that do not test a pull request (JOB_TYPE periodic or
//     postsubmit) are skipped;
//  4. presubmit and batch jobs use PULL_BASE_SHA, which must be set and present
//     in the local clone. There is no silent fallback in CI;
//  5. local runs (no JOB_TYPE) use the merge base of HEAD with upstream/main
//     or origin/main, whichever is newer, so a stale fork main does not widen
//     the comparison. When neither exists the gate is skipped with a warning,
//     so make still works on clones without them.
func ResolveBase(explicitRef string, getenv func(string) string, git commitResolver) (Base, error) {
	if explicitRef != "" {
		commit, err := git.ResolveCommit(explicitRef)
		if err != nil {
			return Base{}, fmt.Errorf("base reference %q: %w", explicitRef, err)
		}
		return Base{Commit: commit, Source: "--base-ref " + explicitRef}, nil
	}

	jobName, jobType := getenv("JOB_NAME"), getenv("JOB_TYPE")
	if strings.HasPrefix(jobName, "rehearse-") {
		return Base{Skip: true, Reason: "rehearsal run, no ARO-HCP base SHA"}, nil
	}
	switch jobType {
	case "":
		return localBase(git), nil
	case "presubmit", "batch":
		baseSHA := getenv("PULL_BASE_SHA")
		if baseSHA == "" {
			return Base{}, fmt.Errorf("JOB_TYPE=%s but PULL_BASE_SHA is not set; cannot determine the base commit", jobType)
		}
		commit, err := git.ResolveCommit(baseSHA)
		if err != nil {
			return Base{}, fmt.Errorf("PULL_BASE_SHA=%s is not present in the local clone: %w", baseSHA, err)
		}
		return Base{Commit: commit, Source: "PULL_BASE_SHA"}, nil
	default:
		return Base{Skip: true, Reason: fmt.Sprintf("JOB_TYPE=%s does not test a pull request", jobType)}, nil
	}
}

// localBase picks the newest merge base of HEAD with one of localUpstreams.
func localBase(git commitResolver) Base {
	var commit, upstream string
	var failures []string
	for _, candidate := range localUpstreams {
		mergeBase, err := git.MergeBase("HEAD", candidate)
		if err != nil {
			failures = append(failures, fmt.Sprintf("git merge-base HEAD %s: %v", candidate, err))
			continue
		}
		// Prefer the newer merge base when both upstreams exist.
		if commit == "" || (mergeBase != commit && git.IsAncestor(commit, mergeBase)) {
			commit, upstream = mergeBase, candidate
		}
	}
	if commit == "" {
		return Base{Skip: true, Warn: true, Reason: fmt.Sprintf("cannot determine the base commit (%s); set BASE_REF to the commit to compare against", strings.Join(failures, "; "))}
	}
	return Base{Commit: commit, Source: "git merge-base HEAD " + upstream}
}
