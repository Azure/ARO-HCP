// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"errors"
	"strings"
	"testing"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// InterruptedPublication leaves a robot branch behind without a pull request and advances main.
func interruptedPublication(t *testing.T) (*nativeIntegrationFixture, string, *NativePublicationRequest) {
	t.Helper()
	f := newNativeIntegrationFixture(t)
	f.failWrite = "POST pulls"
	if _, err := f.publish(f.request("v1.1.0", "2", 1)); !errors.Is(err, githublib.ErrIndeterminate) {
		t.Fatalf("expected interrupted publication: %v", err)
	}
	stale := f.remoteGit("rev-parse", "refs/heads/"+f.branch)
	if stale == "" {
		t.Fatal("interrupted publication did not create a branch")
	}
	f.failWrite, f.writes = "", nil
	f.write("notes/advance.txt", "advance\n")
	f.commit("advance main")
	f.git("push", f.remote, "HEAD:refs/heads/main")
	nextBase := f.git("rev-parse", "HEAD")
	if nextBase == f.base {
		t.Fatal("main did not advance")
	}
	f.base = nextBase
	return f, stale, f.request("v1.1.0", "2", 1)
}

// PublicationBranch is the base-scoped branch a new publication must use.
func publicationBranch(f *nativeIntegrationFixture, base string) string {
	return f.branch + "-" + base[:12]
}

// TestNativePublicationIntegrationPublishesBesideStaleOrphan leaves an unreferenced stale branch and publishes a new one.
func TestNativePublicationIntegrationPublishesBesideStaleOrphan(t *testing.T) {
	f, stale, next := interruptedPublication(t)
	result := f.published(next)
	head, _ := result["head_sha"].(string)
	branch := publicationBranch(f, f.base)
	if result["number"] != 100 || head == "" || head == stale {
		t.Fatalf("stale publication result: %v", result)
	}
	if got := f.remoteGit("rev-parse", "refs/heads/"+f.branch); got != stale {
		t.Fatalf("stale branch changed: %s", got)
	}
	if got := f.remoteGit("rev-parse", "refs/heads/"+branch); got != head {
		t.Fatalf("new branch head = %s, want %s", got, head)
	}
	if parents := f.remoteGit("show", "-s", "--format=%P", head); parents != f.base {
		t.Fatalf("replacement parents = %s, want %s", parents, f.base)
	}
	if ref := f.pulls[100]["head"].(map[string]any)["ref"]; ref != branch {
		t.Fatalf("replacement PR head = %v, want %s", ref, branch)
	}
}

// TestNativePublicationIntegrationRefusesHumanPRBranch never publishes over or beside a branch a human PR claims.
func TestNativePublicationIntegrationRefusesHumanPRBranch(t *testing.T) {
	f, stale, next := interruptedPublication(t)
	human := f.pull(42, "human", f.branch, stale, "human proposal", "")
	human["user"] = map[string]any{"login": "human", "type": "User"}
	f.pulls[42] = human
	if _, err := f.publish(next); err == nil || !strings.Contains(err.Error(), "orphan branch does not match exact authorized publication") {
		t.Fatalf("human branch = %v", err)
	}
	if got := f.remoteGit("rev-parse", "refs/heads/"+f.branch); got != stale {
		t.Fatalf("human branch changed: %s", got)
	}
	if pull := f.pulls[42]; pull["state"] != "open" || pull["head"].(map[string]any)["sha"] != stale {
		t.Fatalf("human PR changed: %v", pull)
	}
	if refs := strings.TrimSpace(f.remoteGit("for-each-ref", "--format=%(refname)", "refs/heads/native-dependabot-*")); refs != "refs/heads/"+f.branch {
		t.Fatalf("unexpected branches: %q", refs)
	}
}

// TestNativePublicationIntegrationPublishesBesideMergedBranchPR ignores a merged publication on the same group branch.
func TestNativePublicationIntegrationPublishesBesideMergedBranchPR(t *testing.T) {
	f, stale, next := interruptedPublication(t)
	merged := f.pull(43, nativePublicationRobot, f.branch, f.git("rev-parse", f.base), "chore(deps): bump example", "")
	merged["state"], merged["merged"] = "closed", true
	f.pulls[43] = merged
	result := f.published(next)
	if result["number"] != 100 {
		t.Fatalf("merged reference result: %v", result)
	}
	if got := f.remoteGit("rev-parse", "refs/heads/"+f.branch); got != stale {
		t.Fatalf("merged reference branch changed: %s", got)
	}
	if ref := f.pulls[100]["head"].(map[string]any)["ref"]; ref != publicationBranch(f, f.base) {
		t.Fatalf("replacement branch = %v", ref)
	}
}

// TestNativePublicationIntegrationReusesPublishedBranch retries a scoped publication on the authorized PR branch.
func TestNativePublicationIntegrationReusesPublishedBranch(t *testing.T) {
	f, _, next := interruptedPublication(t)
	first := f.published(next)
	branch := publicationBranch(f, f.base)
	head := f.remoteGit("rev-parse", "refs/heads/"+branch)
	second := f.published(f.request("v1.1.0", "2", 1))
	if second["number"] != first["number"] || second["reused"] != true || second["head_sha"] != head || second["unchanged"] != true {
		t.Fatalf("retry result: %v", second)
	}
	if len(f.pulls) != 2 {
		t.Fatalf("retry created another PR: %v", f.pulls)
	}
	if got := f.remoteGit("rev-parse", "refs/heads/"+branch); got != head {
		t.Fatalf("retry moved the scoped branch: %s", got)
	}
}

// TestNativePublicationIntegrationRefusesClosedScopedReplacement never revives a closed scoped replacement.
func TestNativePublicationIntegrationRefusesClosedScopedReplacement(t *testing.T) {
	f, _, next := interruptedPublication(t)
	result := f.published(next)
	f.pulls[result["number"].(int)]["state"] = "closed"
	f.writes = nil
	if _, err := f.publish(f.request("v1.1.0", "2", 1)); err == nil || !strings.Contains(err.Error(), "closed-unmerged replacement branch must not be revived") {
		t.Fatalf("closed scoped replacement = %v", err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("closed refusal wrote: %v", f.writes)
	}
}

// TestNativePublicationIntegrationPublishesSuccessorAfterScopedMerge keeps publishing beside the abandoned branch across bases.
func TestNativePublicationIntegrationPublishesSuccessorAfterScopedMerge(t *testing.T) {
	f, stale, next := interruptedPublication(t)
	f.published(next)
	f.mergePublication(100)
	f.write("main-only.txt", "trusted intervening main change\n")
	f.commit("advance main")
	f.base = f.git("rev-parse", "HEAD")
	f.git("push", f.remote, "HEAD:refs/heads/main")
	f.addSource(2, "backend/go.mod", strings.ReplaceAll(f.git("show", f.base+":backend/go.mod")+"\n", "v1.1.0", "v1.2.0"))
	result := f.published(f.request("v1.2.0", "3", 2))
	if result["number"] != 101 {
		t.Fatalf("successor result: %v", result)
	}
	ref := f.pulls[101]["head"].(map[string]any)["ref"]
	if ref != publicationBranch(f, f.base) {
		t.Fatalf("successor ref = %v", ref)
	}
	if got := f.remoteGit("rev-parse", "refs/heads/"+f.branch); got != stale {
		t.Fatalf("abandoned branch changed: %s", got)
	}
}
