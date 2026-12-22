// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-github/v69/github"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
)

const nativeReconcileFailure = "https://prow.ci.openshift.org/view/failed"
const nativeReconcileEvidence = "Resolved transient infrastructure issue shown by " + nativeReconcileFailure + "; verified in https://prow.ci.openshift.org/view/comparison."

type nativeReconcileFixture struct {
	*nativeInventoryTestFixture
	writes         []string
	closes         []string
	ciReads        int
	beforeCI       func(*nativeReconcileFixture)
	duringCoverage func(map[string]any)
	invalidReceipt bool
}

// Publisher exposes separate real SDK transports and allows only the fixed issue-comment write.
func (f *nativeReconcileFixture) publisher() *NativePublisher {
	f.t.Helper()
	client := func(handler http.HandlerFunc) *github.Client {
		server := httptest.NewServer(handler)
		f.t.Cleanup(server.Close)
		api := github.NewClient(server.Client())
		api.BaseURL, _ = url.Parse(server.URL + "/")
		return api
	}
	reader := client(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("recursive") {
			f.t.Errorf("unexpected recursive tree query: %s", r.URL)
		}
		if f.duringCoverage != nil && strings.HasSuffix(r.URL.Path, "/compare/"+nativeInventoryTestSHA(101)+"..."+nativeInventoryTestSHA(0)) {
			f.duringCoverage(f.api["pulls/100"].body.(map[string]any))
		}
		f.serve(w, r, false)
	})
	ci := client(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/statuses") {
			f.ciReads++
			if f.beforeCI != nil {
				f.beforeCI(f)
			}
		}
		f.serve(w, r, true)
	})
	writer := client(func(w http.ResponseWriter, r *http.Request) {
		if pullNumber, found := strings.CutPrefix(r.URL.Path, "/repos/"+nativeInventoryTestRepository+"/pulls/"); found && r.Method == http.MethodPatch && !strings.Contains(pullNumber, "/") {
			var fields map[string]string
			if err := json.NewDecoder(r.Body).Decode(&fields); err != nil || len(fields) != 1 || fields["state"] != "closed" {
				f.t.Errorf("unexpected close payload: %v (%v)", fields, err)
				http.Error(w, "malformed close", http.StatusBadRequest)
				return
			}
			number, err := strconv.Atoi(pullNumber)
			if err != nil {
				f.t.Errorf("unexpected close target: %s", pullNumber)
				http.NotFound(w, r)
				return
			}
			f.closes = append(f.closes, pullNumber)
			if pull, ok := f.api["pulls/"+strconv.Itoa(number)]; ok {
				pull.body.(map[string]any)["state"] = "closed"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(f.api["pulls/"+strconv.Itoa(number)].body)
			return
		}
		const prefix = "/repos/" + nativeInventoryTestRepository + "/issues/"
		rawNumber, prefixOK := strings.CutPrefix(r.URL.Path, prefix)
		rawNumber, suffixOK := strings.CutSuffix(rawNumber, "/comments")
		number, err := strconv.Atoi(rawNumber)
		if r.Method != http.MethodPost || !prefixOK || !suffixOK || err != nil {
			f.t.Errorf("unauthorized writer request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		var input map[string]string
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input) != 1 || input["body"] == "" {
			f.t.Errorf("unexpected comment payload: %v (%v)", input, err)
			http.Error(w, "malformed comment", http.StatusBadRequest)
			return
		}
		f.writes = append(f.writes, input["body"])
		f.addComment(number, nativePublicationRobot, input["body"])
		w.Header().Set("Content-Type", "application/json")
		if f.invalidReceipt {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 0, "body": input["body"]})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 100, "body": input["body"]})
	})
	p, err := NewNativePublisher(nativeInventoryTestRepository, WithNativePublicationClients(reader, ci, writer))
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// Tree models only the requested direct directory entries; unrelated subtrees remain unreachable.
func (f *nativeReconcileFixture) tree(ref string, entries ...map[string]any) {
	if entries == nil {
		entries = []map[string]any{}
	}
	f.set("git/trees/"+ref, map[string]any{"truncated": false, "tree": entries})
}

// NativeReconcileTreeEntry gives each fixture directory or file an immutable object ID.
func nativeReconcileTreeEntry(path, kind, mode, sha string) map[string]any {
	return map[string]any{"path": path, "mode": mode, "type": kind, "sha": sha}
}

// ActionSource supplies an immutable official update to a handwritten workflow.
func (f *nativeReconcileFixture) actionSource() {
	file := ".github/workflows/unit.yml"
	f.addPull(1, nativePublicationBot, "dependabot/actions", "native Actions pin", "", file, false)
	current, previous := nativeInventoryTestSHA(107), nativeInventoryTestSHA(106)
	f.set("contents/"+file+"?ref="+nativeInventoryTestSHA(0), nativePublicationFixtureBlob("    - uses: actions/checkout@"+previous+" # v4.1.0\n"))
	f.set("contents/"+file+"?ref="+nativeInventoryTestSHA(1), nativePublicationFixtureBlob("    - uses: actions/checkout@"+current+" # v4.2.0\n"))
	f.set("/repos/actions/checkout/tags", []any{map[string]any{"name": "v4.2.0", "commit": map[string]any{"sha": current}}})
	githubTree, workflowsTree := nativeInventoryTestSHA(200), nativeInventoryTestSHA(201)
	for _, ref := range []string{nativeInventoryTestSHA(0), nativeInventoryTestSHA(1)} {
		f.tree(ref, nativeReconcileTreeEntry(".github", "tree", "040000", githubTree), nativeReconcileTreeEntry("vendor", "tree", "040000", nativeInventoryTestSHA(999)))
	}
	f.tree(githubTree, nativeReconcileTreeEntry("workflows", "tree", "040000", workflowsTree))
	f.tree(workflowsTree, nativeReconcileTreeEntry("unit.yml", "blob", "100644", nativeInventoryTestSHA(202)))
}

// GeneratedActionSource records a compiled pin change whose editable source must independently cover the target.
func (f *nativeReconcileFixture) generatedActionSource(sourcePin string) {
	f.actionSource()
	main, head := nativeInventoryTestSHA(0), nativeInventoryTestSHA(1)
	workflowsTree, headGitHubTree, headWorkflowsTree := nativeInventoryTestSHA(201), nativeInventoryTestSHA(203), nativeInventoryTestSHA(204)
	blob := nativeInventoryTestSHA(202)
	f.set("pulls/1/files", []any{map[string]any{"filename": ".github/workflows/unit.lock.yml", "status": "modified"}})
	for _, ref := range []string{main, head} {
		f.set("contents/.github/workflows/unit.lock.yml?ref="+ref, f.api["contents/.github/workflows/unit.yml?ref="+ref].body)
	}
	lockEntry := nativeReconcileTreeEntry("unit.lock.yml", "blob", "100644", blob)
	sourceEntry := nativeReconcileTreeEntry("unit.md", "blob", "100644", blob)
	f.tree(workflowsTree, lockEntry, sourceEntry)
	f.tree(head, nativeReconcileTreeEntry(".github", "tree", "040000", headGitHubTree))
	f.tree(headGitHubTree, nativeReconcileTreeEntry("workflows", "tree", "040000", headWorkflowsTree))
	if sourcePin == "" {
		f.tree(headWorkflowsTree, lockEntry)
		return
	}
	f.tree(headWorkflowsTree, lockEntry, sourceEntry)
	f.set("contents/.github/workflows/unit.md?ref="+head, nativePublicationFixtureBlob("    - uses: actions/checkout@"+sourcePin+"\n"))
}

// NPMSource records a native manifest bump and optionally an attributed lock consumer.
func (f *nativeReconcileFixture) npmSource(withLock bool) {
	f.addPull(1, nativePublicationBot, "dependabot/npm", "native npm", "", "package.json", false)
	head := nativeInventoryTestSHA(1)
	entry := nativeReconcileTreeEntry("package.json", "blob", "100644", nativeInventoryTestSHA(200))
	for _, version := range []struct {
		number  int
		version string
	}{{0, "1.0.0"}, {1, "1.1.0"}} {
		ref := nativeInventoryTestSHA(version.number)
		f.set("contents/package.json?ref="+ref, nativePublicationFixtureBlob(fmt.Sprintf(`{"dependencies":{"lodash":%q}}`, version.version)))
		if withLock {
			f.set("contents/package-lock.json?ref="+ref, nativePublicationFixtureBlob(fmt.Sprintf(`{"lockfileVersion":3,"packages":{"node_modules/lodash":{"version":%q}}}`, version.version)))
		}
	}
	if !withLock {
		f.tree(head, entry)
		return
	}
	f.api["pulls/1"].body.(map[string]any)["changed_files"] = 2
	f.set("pulls/1/files", []any{
		map[string]any{"filename": "package.json", "status": "modified"},
		map[string]any{"filename": "package-lock.json", "status": "modified"},
	})
	f.tree(head, entry, nativeReconcileTreeEntry("package-lock.json", "blob", "100644", nativeInventoryTestSHA(201)))
}

// RetryHold supplies the exact unedited merge-bot evidence and trusted label provenance.
func (f *nativeReconcileFixture) retryHold(number int) {
	f.addComment(number, policy.MergeBot, fmt.Sprintf("/hold\n\nRevision %s was retested 3 times: holding", nativeInventoryTestSHA(number)))
	pull := f.api[fmt.Sprintf("pulls/%d", number)].body.(map[string]any)
	pull["labels"] = append(pull["labels"].([]any), map[string]any{"name": policy.HoldLabel})
	f.set(fmt.Sprintf("issues/%d/events", number), []any{map[string]any{
		"id": 1, "event": "labeled", "actor": map[string]any{"login": policy.ProwBot},
		"label": map[string]any{"name": policy.HoldLabel}, "created_at": nativeInventoryTestTime,
	}})
}

// Statuses supplies current-head required status evidence to the separate CI reader.
func (f *nativeReconcileFixture) statuses(number int, pipeline, e2e string) {
	f.ci["commits/"+nativeInventoryTestSHA(number)+"/statuses"] = nativeInventoryTestResponse{body: []any{
		map[string]any{"id": 1, "context": "ci/pipeline-gate", "state": pipeline, "created_at": nativeInventoryTestTime},
		map[string]any{"id": 2, "context": "ci/prow/e2e-parallel", "state": e2e, "target_url": nativeReconcileFailure, "created_at": nativeInventoryTestTime},
	}}
}

// MergedReplacement proves ancestry and version coverage at the replacement, merge, and main.
func (f *nativeReconcileFixture) mergedReplacement() {
	pull := f.addReplacement(100, true, nativePublicationSource{Number: 1, HeadSHA: nativeInventoryTestSHA(1)})
	merge, main, directory := nativeInventoryTestSHA(101), nativeInventoryTestSHA(0), nativeInventoryTestSHA(200)
	before := nativeInventoryTestSHA(102)
	f.set("contents/backend/go.mod?ref="+before, f.api["contents/backend/go.mod?ref="+main].body)
	f.set("compare/"+main+"..."+nativeInventoryTestSHA(1), map[string]any{"merge_base_commit": map[string]any{"sha": before}})
	pull["merge_commit_sha"] = merge
	f.set("compare/"+merge+"..."+main, map[string]any{"status": "ahead", "merge_base_commit": map[string]any{"sha": merge}})
	covered := nativePublicationFixtureBlob("module example.test/component\n\ngo 1.26.0\n\nrequire example.com/library v1.2.0\n")
	for _, ref := range []string{nativeInventoryTestSHA(100), merge, main} {
		f.tree(ref, nativeReconcileTreeEntry("backend", "tree", "040000", directory))
		f.set("contents/backend/go.mod?ref="+ref, covered)
	}
	f.tree(directory, nativeReconcileTreeEntry("go.mod", "blob", "100644", nativeInventoryTestSHA(201)))
}

const staleActionFamily = "goreleaser/goreleaser-action"
const staleActionFile = ".github/workflows/release.yml"

// Renders a workflow with an inline comment that may differ from the release proved by the pin.
func staleActionWorkflow(pin, comment string) string {
	return "jobs:\n  release:\n    steps:\n    - uses: " + staleActionFamily + "@" + pin + " # " + comment + "\n"
}

// StaleActionTags supplies the old release, the intended target, and a newer same-major release.
func (f *nativeReconcileFixture) staleActionTags(targetVersion, targetSHA string) {
	tag := func(version, sha string) map[string]any {
		return map[string]any{"name": version, "commit": map[string]any{"sha": sha}}
	}
	f.set("/repos/"+staleActionFamily+"/tags", []any{
		tag("v6.4.0", nativeInventoryTestSHA(106)), tag(targetVersion, targetSHA), tag("v7.3.0", nativeInventoryTestSHA(108)),
	})
}

// StaleActionReplacement models a native pin bump with a stale comment and a later same-major bump on main.
func (f *nativeReconcileFixture) staleActionReplacement(group string, merged bool, mapped nativePublicationSource) {
	f.sources = []any{}
	f.addPull(1, nativePublicationBot, "dependabot/actions", "Bump goreleaser/goreleaser-action", "", staleActionFile, false)
	main, sourceBase, replacement, merge := nativeInventoryTestSHA(0), nativeInventoryTestSHA(102), nativeInventoryTestSHA(100), nativeInventoryTestSHA(101)
	head, old, intended, newer := nativeInventoryTestSHA(1), nativeInventoryTestSHA(106), nativeInventoryTestSHA(107), nativeInventoryTestSHA(108)
	f.set("compare/"+main+"..."+head, map[string]any{"merge_base_commit": map[string]any{"sha": sourceBase}})
	f.set("contents/"+staleActionFile+"?ref="+sourceBase, nativePublicationFixtureBlob(staleActionWorkflow(old, "v6.4.0")))
	f.set("contents/"+staleActionFile+"?ref="+head, nativePublicationFixtureBlob(staleActionWorkflow(intended, "v6.4.0")))
	f.staleActionTags("v7.2.3", intended)
	if group == "" {
		return
	}
	pull := f.addReplacementForGroup(100, merged, group, mapped)
	pull["merge_commit_sha"] = merge
	f.set("compare/"+merge+"..."+main, map[string]any{"status": "ahead", "merge_base_commit": map[string]any{"sha": merge}})
	githubTree, workflowsTree := nativeInventoryTestSHA(200), nativeInventoryTestSHA(201)
	for _, ref := range []string{main, merge, replacement} {
		f.tree(ref, nativeReconcileTreeEntry(".github", "tree", "040000", githubTree))
		content := staleActionWorkflow(intended, "v7.2.3")
		if ref == main {
			content = staleActionWorkflow(newer, "v7.3.0")
		}
		f.set("contents/"+staleActionFile+"?ref="+ref, nativePublicationFixtureBlob(content))
	}
	f.tree(githubTree, nativeReconcileTreeEntry("workflows", "tree", "040000", workflowsTree))
	f.tree(workflowsTree, nativeReconcileTreeEntry("release.yml", "blob", "100644", nativeInventoryTestSHA(202)))
}

// Replaces the handwritten workflow with an editable source and compiled workflow at the same stem.
func (f *nativeReconcileFixture) migrateStaleActionWorkflow(mainCompiled string) {
	const source = ".github/workflows/release.md"
	const compiled = ".github/workflows/release.lock.yml"
	f.tree(nativeInventoryTestSHA(201),
		nativeReconcileTreeEntry("release.md", "blob", "100644", nativeInventoryTestSHA(203)),
		nativeReconcileTreeEntry("release.lock.yml", "blob", "100644", nativeInventoryTestSHA(204)),
	)
	upgraded := staleActionWorkflow(nativeInventoryTestSHA(107), "v7.2.3")
	for _, number := range []int{0, 100, 101} {
		ref := nativeInventoryTestSHA(number)
		f.set("contents/"+source+"?ref="+ref, nativePublicationFixtureBlob(upgraded))
		text := upgraded
		if number == 0 {
			text = mainCompiled
		}
		f.set("contents/"+compiled+"?ref="+ref, nativePublicationFixtureBlob(text))
	}
}

// TestNativeStaleActionCleanup checks discovery and authorization independently against the same immutable evidence.
func TestNativeStaleActionCleanup(t *testing.T) {
	ctx := context.Background()
	head := nativeInventoryTestSHA(1)
	exact := nativePublicationSource{Number: 1, HeadSHA: head}
	group := fmt.Sprintf("%x", sha256.Sum256([]byte("actions:"+staleActionFamily)))[:24]
	closeBody := "<!-- " + nativePublicationMarker + "close:" + head + ":100 -->\nCovered by merged replacement https://github.com/" + nativeInventoryTestRepository + "/pull/100.\n\n/close"
	closeNote := "<!-- " + nativePublicationMarker + "close-note:" + head + ":100 -->\nSuperseded by merged replacement https://github.com/" + nativeInventoryTestRepository + "/pull/100; closing through the App API."
	tests := []struct {
		name, group       string
		mapped            nativePublicationSource
		open              bool
		discovered, close bool
		note              bool
		change            func(*nativeReconcileFixture)
	}{
		{name: "exact mapping and newer pin on main", group: group, mapped: exact, discovered: true, close: true},
		{name: "compiled replacement executes the target alongside an older bundled pin", group: group, mapped: exact, discovered: true, close: true, change: func(f *nativeReconcileFixture) {
			f.migrateStaleActionWorkflow(staleActionWorkflow(nativeInventoryTestSHA(107), "v7.2.3") + "    - uses: " + staleActionFamily + "@" + nativeInventoryTestSHA(106) + "\n")
		}},
		{name: "compiled replacement reverted on main despite an updated editable source", group: group, mapped: exact, discovered: true, change: func(f *nativeReconcileFixture) {
			f.migrateStaleActionWorkflow(staleActionWorkflow(nativeInventoryTestSHA(106), "v6.4.0"))
		}},
		{name: "strict path accepts exact coverage of an uncommented prerelease pin", group: group, mapped: exact, discovered: true, close: true, change: func(f *nativeReconcileFixture) {
			const version = "v7.2.3-beta.1"
			pin := nativeInventoryTestSHA(107)
			f.staleActionTags(version, pin)
			for _, ref := range []string{head, nativeInventoryTestSHA(0), nativeInventoryTestSHA(100), nativeInventoryTestSHA(101)} {
				f.set("contents/"+staleActionFile+"?ref="+ref, nativePublicationFixtureBlob("jobs:\n  release:\n    steps:\n    - uses: "+staleActionFamily+"@"+pin+"\n"))
			}
		}},
		{name: "ordinary workflow with a reverted step after a folded condition", group: group, mapped: exact, discovered: true, change: func(f *nativeReconcileFixture) {
			main := staleActionWorkflow(nativeInventoryTestSHA(107), "v7.2.3") + "    - if: >-\n        success()\n      uses: " + staleActionFamily + "@" + nativeInventoryTestSHA(106) + "\n"
			f.set("contents/"+staleActionFile+"?ref="+nativeInventoryTestSHA(0), nativePublicationFixtureBlob(main))
		}},
		{name: "one compiled job reverts while another retains the target", group: group, mapped: exact, discovered: true, change: func(f *nativeReconcileFixture) {
			const compiled = ".github/workflows/release.lock.yml"
			first := staleActionWorkflow(nativeInventoryTestSHA(107), "v7.2.3")
			second := "  verify:\n    steps:\n    - uses: " + staleActionFamily + "@"
			f.migrateStaleActionWorkflow(first + second + nativeInventoryTestSHA(106) + "\n")
			for _, number := range []int{100, 101} {
				f.set("contents/"+compiled+"?ref="+nativeInventoryTestSHA(number), nativePublicationFixtureBlob(first+second+nativeInventoryTestSHA(107)+"\n"))
			}
		}},
		{name: "wrong source number", group: group, mapped: nativePublicationSource{Number: 2, HeadSHA: head}},
		{name: "source head changed since merge", group: group, mapped: nativePublicationSource{Number: 1, HeadSHA: nativeInventoryTestSHA(8)}},
		{name: "replacement group does not match", group: strings.Repeat("a", 24), mapped: exact},
		{name: "open replacement is not cleanup authority", group: group, mapped: exact, open: true},
		{name: "unknown target", group: group, mapped: exact, change: func(f *nativeReconcileFixture) {
			f.staleActionTags("v7.2.3", nativeInventoryTestSHA(109))
		}},
		{name: "prerelease only target", group: group, mapped: exact, change: func(f *nativeReconcileFixture) {
			f.staleActionTags("v7.2.3-rc.1", nativeInventoryTestSHA(107))
		}},
		{name: "non-pin workflow edit", group: group, mapped: exact, change: func(f *nativeReconcileFixture) {
			f.set("contents/"+staleActionFile+"?ref="+head, nativePublicationFixtureBlob(staleActionWorkflow(nativeInventoryTestSHA(107), "v6.4.0")+"    - run: make release\n"))
		}},
		{name: "replacement head lacks consumer", group: group, mapped: exact, discovered: true, change: func(f *nativeReconcileFixture) {
			f.tree(nativeInventoryTestSHA(100))
		}},
		{name: "merge lacks consumer", group: group, mapped: exact, discovered: true, change: func(f *nativeReconcileFixture) {
			f.tree(nativeInventoryTestSHA(101))
		}},
		{name: "merge is not an ancestor of main", group: group, mapped: exact, discovered: true, change: func(f *nativeReconcileFixture) {
			f.set("compare/"+nativeInventoryTestSHA(101)+"..."+nativeInventoryTestSHA(0), map[string]any{"status": "diverged", "merge_base_commit": map[string]any{"sha": nativeInventoryTestSHA(102)}})
		}},
		{name: "coverage reverted on main", group: group, mapped: exact, discovered: true, change: func(f *nativeReconcileFixture) {
			f.set("contents/"+staleActionFile+"?ref="+nativeInventoryTestSHA(0), nativePublicationFixtureBlob(staleActionWorkflow(nativeInventoryTestSHA(106), "v6.4.0")))
		}},
		{name: "human hold blocks cleanup", group: group, mapped: exact, change: func(f *nativeReconcileFixture) {
			f.hold(1)
		}},
		{name: "audit marker already posted posts the closure note", group: group, mapped: exact, discovered: true, close: true, note: true, change: func(f *nativeReconcileFixture) {
			f.addComment(1, nativePublicationRobot, closeBody)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := &nativeReconcileFixture{nativeInventoryTestFixture: newNativeInventoryTestFixture(t)}
			f.staleActionReplacement(test.group, !test.open, test.mapped)
			if test.change != nil {
				test.change(f)
			}
			inventory, err := f.nativeInventoryTestFixture.publisher().Inventory(ctx)
			if err != nil {
				t.Fatal(err)
			}
			groups := inventory["groups"].([]*nativeInventoryGroupRecord)
			if len(groups) != 1 {
				t.Fatalf("inventory groups = %v, want one", groups)
			}
			decision := groups[0].NextAction
			if test.discovered {
				if decision.Action != "close_superseded" || decision.ReplacementPR != 100 || !reflect.DeepEqual(decision.SourcePRs, []nativePublicationSource{exact}) {
					t.Fatalf("inventory did not select the exact closure: %+v", decision)
				}
			} else if decision.Action != "blocked" {
				t.Fatalf("inventory must block unmapped or unsafe source: %+v", decision)
			}
			result, err := f.publisher().Reconcile(ctx, &NativeActionRequest{number: 1, head: head, action: "close-superseded", replacement: 100})
			if test.close {
				wantBody := closeBody
				if test.note {
					wantBody = closeNote
				}
				if err != nil || !reflect.DeepEqual(result, expectedResult(1, "close-superseded")) || !reflect.DeepEqual(f.writes, []string{wantBody}) || !reflect.DeepEqual(f.closes, []string{"1"}) {
					t.Fatalf("expected one exact closure, got %v, error %v, writes %v, closes %v", result, err, f.writes, f.closes)
				}
				return
			}
			var rejection *policy.EvidenceRejection
			if !errors.As(err, &rejection) || len(f.writes) != 0 || len(f.closes) != 0 {
				t.Fatalf("expected policy rejection before any writes, got %v, error %v, writes %v, closes %v", result, err, f.writes, f.closes)
			}
		})
	}
}

// TestNativeStaleActionCannotPublishOrRecover verifies cleanup evidence cannot authorize other operations.
func TestNativeStaleActionCannotPublishOrRecover(t *testing.T) {
	ctx := context.Background()
	head := nativeInventoryTestSHA(1)
	exact := nativePublicationSource{Number: 1, HeadSHA: head}
	group := fmt.Sprintf("%x", sha256.Sum256([]byte("actions:"+staleActionFamily)))[:24]
	for _, action := range []string{"admit", "recover-retry", "release-hold", "publish"} {
		t.Run(action, func(t *testing.T) {
			f := &nativeReconcileFixture{nativeInventoryTestFixture: newNativeInventoryTestFixture(t)}
			f.staleActionReplacement(group, true, exact)
			f.statuses(1, "success", "failure")
			p := f.publisher()
			var result map[string]any
			var err error
			if action == "publish" {
				request := nativePublicationTestRequest()
				request.ExpectedBaseSHA = nativeInventoryTestSHA(0)
				request.SourcePRs = []nativePublicationSource{exact}
				request.Patch = fmt.Sprintf("diff --git a/%[1]s b/%[1]s\n--- a/%[1]s\n+++ b/%[1]s\n@@ -1 +1 @@\n-%s+%s", staleActionFile,
					staleActionWorkflow(nativeInventoryTestSHA(108), "v7.3.0"), staleActionWorkflow(nativeInventoryTestSHA(109), "v7.3.1"))
				result, err = p.Publish(ctx, NativePublishOptions{Root: t.TempDir(), Request: &NativePublicationRequest{request: request}})
			} else {
				result, err = p.Reconcile(ctx, &NativeActionRequest{number: 1, head: head, action: action, evidence: nativeReconcileEvidence})
			}
			var rejection *policy.EvidenceRejection
			if !errors.As(err, &rejection) || result != nil || len(f.writes) != 0 || len(f.closes) != 0 {
				t.Fatalf("expected %s policy rejection without mutations, got %v, error %v, writes %v, closes %v", action, result, err, f.writes, f.closes)
			}
		})
	}
}

// NativeReconcileOutput writes the machine envelope and reads it through the production validator.
func nativeReconcileOutput(t *testing.T, raw string, nested bool) (*NativeActionRequest, error) {
	t.Helper()
	item := map[string]any{"type": "native_action", "request": raw, "output_id": "opaque"}
	if nested {
		delete(item, "request")
		item["data"] = map[string]string{"request": raw}
	}
	payload, err := json.Marshal(map[string]any{"items": []any{item}})
	if err != nil {
		t.Fatal(err)
	}
	return nativeReconcileRead(t, string(payload))
}

// NativeReconcileRead uses a real bounded regular file for untrusted output.
func nativeReconcileRead(t *testing.T, payload string) (*NativeActionRequest, error) {
	t.Helper()
	filename := filepath.Join(t.TempDir(), "output.json")
	if err := os.WriteFile(filename, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	return ReadNativeActionRequest(filename)
}

// TestNativeActionRequest checks both runtime envelope shapes and local rejection before any credentials exist.
func TestNativeActionRequest(t *testing.T) {
	valid := fmt.Sprintf(`{"number":1,"expected_head_sha":%q,"action":"admit"}`, nativeInventoryTestSHA(1))
	for _, nested := range []bool{false, true} {
		request, err := nativeReconcileOutput(t, valid, nested)
		if err != nil || request == nil {
			t.Fatalf("nested=%v: %v, %v", nested, request, err)
		}
	}
	for _, raw := range []string{
		`{}`, `null`, `[]`, `{"action":"admit"}`, strings.Replace(valid, `"number":1`, `"number":true`, 1),
		strings.Replace(valid, `"number":1`, `"number":1.0`, 1), strings.Replace(valid, `"number":1`, `"number":1,"number":2`, 1),
		strings.Replace(valid, nativeInventoryTestSHA(1), "aaaa", 1), strings.Replace(valid, "admit", "merge", 1),
		strings.Replace(valid, "admit", "close-superseded", 1), strings.TrimSuffix(valid, "}") + `,"replacement_pr":2}`,
		strings.TrimSuffix(valid, "}") + `,"unknown":1}`, strings.TrimSuffix(valid, "}") + `,"evidence":"\ud800"}`,
	} {
		if _, err := nativeReconcileOutput(t, raw, false); err == nil {
			t.Errorf("accepted invalid request %s", raw)
		}
	}
	for _, evidence := range []string{
		"try again",
		nativeReconcileEvidence + "\n\t/retest",
		nativeReconcileEvidence + "\n\u00a0/approve",
		nativeReconcileEvidence + " @reviewer",
		nativeReconcileEvidence + " <!-- " + nativePublicationMarker + " -->",
		nativeReconcileEvidence + " <!-- " + policy.RecoveryMarker + " -->",
	} {
		payload, err := json.Marshal(map[string]any{"number": 1, "expected_head_sha": nativeInventoryTestSHA(1), "action": "recover-retry", "evidence": evidence})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := nativeReconcileOutput(t, string(payload), false); err == nil {
			t.Errorf("accepted unsafe recovery justification %q", evidence)
		}
	}
	for _, output := range []string{
		`{}`, `{"items":[{"request":"{}"}]}`, `{"items":[],"errors":["agent error"]}`, `{"items":[],"errors":{}}`,
		`{"items":[{"type":"native_action","request":"{}"},{"type":"native_action","request":"{}"}]}`,
		`{"items":[{"type":"native_action","request":"{}"},{"type":"native_replacement","request_sha256":"hash"}]}`,
		`{"items":[{"type":"native_action","request":"{}","data":{"request":"{}"}}]}`,
		`{"items":[{"type":"native_action","request":{}}]}`,
	} {
		if _, err := nativeReconcileRead(t, output); err == nil {
			t.Errorf("accepted invalid envelope %s", output)
		}
	}
	if request, err := nativeReconcileRead(t, `{"items":[{"type":"native_replacement"}]}`); request != nil || err != nil {
		t.Fatalf("no action = %v, %v", request, err)
	}
}

// ExpectedResult gives the exact receipt for one authorized action.
func expectedResult(number int, action string) map[string]any {
	if action == "close-superseded" {
		return map[string]any{"status": "closed", "number": number, "action": action, "comment_id": 0}
	}
	return map[string]any{"status": "requested", "number": number, "action": action, "comment_id": int64(100)}
}

// TestNativeReconcile exercises fixed writes, idempotency, and fail-closed evidence against real SDK HTTP clients.
func TestNativeReconcile(t *testing.T) {
	head := nativeInventoryTestSHA(1)
	admit := "<!-- " + nativePublicationMarker + "admit:" + head + " -->\n/ok-to-test"
	closeBody := "<!-- " + nativePublicationMarker + "close:" + head + ":100 -->\nCovered by merged replacement https://github.com/" + nativeInventoryTestRepository + "/pull/100.\n\n/close"
	closeNote := "<!-- " + nativePublicationMarker + "close-note:" + head + ":100 -->\nSuperseded by merged replacement https://github.com/" + nativeInventoryTestRepository + "/pull/100; closing through the App API."
	recovery := "<!-- " + nativePublicationMarker + "recovery:" + head + " -->\n" + nativeReconcileEvidence + "\n\n"
	tests := []struct {
		name, action, evidence, body, reject, repeated string
		number, replacement                            int
		setup                                          func(*nativeReconcileFixture)
	}{
		{name: "fixed native admission and idempotency", action: "admit", body: admit, repeated: "already-admitted", setup: (*nativeReconcileFixture).actionSource},
		{name: "foreign author", action: "admit", reject: "foreign", setup: func(f *nativeReconcileFixture) {
			f.api["pulls/1"].body.(map[string]any)["user"] = map[string]any{"login": "human", "type": "User"}
		}},
		{name: "foreign fork", action: "admit", reject: "foreign", setup: func(f *nativeReconcileFixture) {
			f.api["pulls/1"].body.(map[string]any)["head"].(map[string]any)["repo"] = map[string]any{"full_name": "other/fork"}
		}},
		{name: "human hold", action: "admit", reject: "human/unknown", setup: func(f *nativeReconcileFixture) { f.actionSource(); f.hold(1) }},
		{name: "manifest-only Go", action: "admit", reject: "workspace/vendor", setup: func(f *nativeReconcileFixture) { f.tree(head) }},
		{name: "manifest-only npm", action: "admit", reject: "updated lock", setup: func(f *nativeReconcileFixture) { f.npmSource(false) }},
		{name: "complete npm consumers", action: "admit", body: admit, setup: func(f *nativeReconcileFixture) { f.npmSource(true) }},
		{name: "compiled lock and editable source coverage", action: "admit", body: admit, setup: func(f *nativeReconcileFixture) { f.generatedActionSource(nativeInventoryTestSHA(107)) }},
		{name: "compiled lock with stale editable source", action: "admit", reject: "source tag lacks intended", setup: func(f *nativeReconcileFixture) { f.generatedActionSource(nativeInventoryTestSHA(106)) }},
		{name: "compiled lock with lost live source", action: "admit", reject: "lost its existing source", setup: func(f *nativeReconcileFixture) { f.generatedActionSource("") }},
		{name: "partial commits", action: "admit", reject: "remote evidence is incomplete", setup: func(f *nativeReconcileFixture) { f.set("pulls/1/commits", []any{}) }},
		{name: "stale requested head", action: "admit", reject: "stale head", setup: func(f *nativeReconcileFixture) {
			f.api["pulls/1"].body.(map[string]any)["head"].(map[string]any)["sha"] = nativeInventoryTestSHA(2)
		}},
		{name: "unofficial action pin", action: "admit", reject: "official", setup: func(f *nativeReconcileFixture) { f.actionSource(); f.set("/repos/actions/checkout/tags", []any{}) }},
		{name: "truncated targeted tree", action: "admit", reject: "incomplete targeted", setup: func(f *nativeReconcileFixture) {
			f.actionSource()
			f.set("git/trees/"+head, map[string]any{"truncated": true, "tree": []any{}})
		}},
		{name: "recovery requires both causal links", action: "recover-retry", evidence: "Resolved by comparing this unrelated https://github.com/some/comparison.", reject: "current failure", setup: func(f *nativeReconcileFixture) { f.retryHold(1); f.statuses(1, "success", "failure") }},
		{name: "recovery held and bounded", action: "recover-retry", evidence: nativeReconcileEvidence, body: recovery + "/hold cancel\n/retest-required", repeated: "error:hold cancellation pending", setup: func(f *nativeReconcileFixture) { f.retryHold(1); f.statuses(1, "success", "failure") }},
		{name: "recovery unheld and bounded", action: "recover-retry", evidence: nativeReconcileEvidence, body: recovery + "/retest-required", repeated: "error:budget", setup: func(f *nativeReconcileFixture) { f.statuses(1, "success", "failure") }},
		{name: "pending CI preserves budget", action: "recover-retry", evidence: nativeReconcileEvidence, reject: "pending", setup: func(f *nativeReconcileFixture) { f.retryHold(1); f.statuses(1, "pending", "failure") }},
		{name: "pending discovered in fresh sample", action: "recover-retry", evidence: nativeReconcileEvidence, reject: "pending", setup: func(f *nativeReconcileFixture) {
			f.retryHold(1)
			f.statuses(1, "success", "failure")
			f.beforeCI = func(f *nativeReconcileFixture) {
				if f.ciReads == 2 {
					f.statuses(1, "pending", "failure")
				}
			}
		}},
		{name: "foreign head check fails closed", action: "release-hold", reject: "check", setup: func(f *nativeReconcileFixture) {
			f.retryHold(1)
			f.statuses(1, "success", "success")
			f.ci["commits/"+head+"/check-runs"] = nativeInventoryTestResponse{body: map[string]any{"total_count": 1, "check_runs": []any{map[string]any{"id": 1, "name": "foreign", "head_sha": nativeInventoryTestSHA(2), "status": "completed", "conclusion": "success"}}}}
		}},
		{name: "unexplained hold cannot release green head", action: "release-hold", reject: "human/unknown", setup: func(f *nativeReconcileFixture) {
			f.retryHold(1)
			f.api["issues/1/comments"].body.([]any)[0].(map[string]any)["body"] = "/hold unexplained"
			f.statuses(1, "success", "success")
		}},
		{name: "red required CI", action: "release-hold", reject: "required current-head CI", setup: func(f *nativeReconcileFixture) { f.retryHold(1); f.statuses(1, "success", "failure") }},
		{name: "verified robot release", number: 100, action: "release-hold", body: "/hold cancel", repeated: "not-held-or-cancel-pending", setup: func(f *nativeReconcileFixture) {
			pull := f.addReplacement(100, false, nativePublicationSource{Number: 1, HeadSHA: head})
			pull["labels"] = []any{map[string]any{"name": nativePublicationLabel}}
			f.retryHold(100)
			f.statuses(100, "success", "success")
		}},
		{name: "robot cannot admit", number: 100, action: "admit", reject: "only recovery", setup: (*nativeReconcileFixture).mergedReplacement},
		{name: "robot release requires exact ownership", number: 100, action: "release-hold", reject: "unverified replacement", setup: func(f *nativeReconcileFixture) {
			f.addReplacement(100, false, nativePublicationSource{Number: 1, HeadSHA: head})
			f.retryHold(100)
			f.statuses(100, "success", "success")
		}},
		{name: "unmerged cannot close source", action: "close-superseded", replacement: 100, reject: "state", setup: func(f *nativeReconcileFixture) {
			f.addReplacement(100, false, nativePublicationSource{Number: 1, HeadSHA: head})
		}},
		{name: "merged closure through the App API", action: "close-superseded", replacement: 100, body: closeBody, setup: (*nativeReconcileFixture).mergedReplacement},
		{name: "audit comment already posted posts the closure note and closes through the App API", action: "close-superseded", replacement: 100, body: closeNote, setup: func(f *nativeReconcileFixture) {
			f.mergedReplacement()
			f.addComment(1, nativePublicationRobot, closeBody)
		}},
		{name: "closure note already posted skips a duplicate note and closes through the App API", action: "close-superseded", replacement: 100, setup: func(f *nativeReconcileFixture) {
			f.mergedReplacement()
			f.addComment(1, nativePublicationRobot, closeBody)
			f.addComment(1, nativePublicationRobot, closeNote)
		}},
		{name: "human-copied closure marker does not consume request", action: "close-superseded", replacement: 100, body: closeBody, setup: func(f *nativeReconcileFixture) {
			f.mergedReplacement()
			f.addComment(1, "human", closeBody)
		}},
		{name: "old-head robot closure marker does not consume request", action: "close-superseded", replacement: 100, body: closeBody, setup: func(f *nativeReconcileFixture) {
			f.mergedReplacement()
			f.addComment(1, nativePublicationRobot, strings.Replace(closeBody, head, nativeInventoryTestSHA(88), 1))
		}},
		{name: "robot quoted marker and command does not consume request", action: "close-superseded", replacement: 100, body: closeBody, setup: func(f *nativeReconcileFixture) {
			f.mergedReplacement()
			f.addComment(1, nativePublicationRobot, "Example:\n"+closeBody)
			f.addComment(1, nativePublicationRobot, closeBody+"\n```")
			f.addComment(1, nativePublicationRobot, strings.TrimSuffix(closeBody, "/close"))
		}},
		{name: "wrong immutable marker source", action: "close-superseded", replacement: 100, reject: "exact native source", setup: func(f *nativeReconcileFixture) {
			f.addReplacement(100, true, nativePublicationSource{Number: 1, HeadSHA: nativeInventoryTestSHA(7)})
		}},
		{name: "coverage reverted on main", action: "close-superseded", replacement: 100, reject: "not covered", setup: func(f *nativeReconcileFixture) {
			f.mergedReplacement()
			f.set("contents/backend/go.mod?ref="+nativeInventoryTestSHA(0), nativePublicationFixtureBlob("module example.test/component\n\ngo 1.26.0\n\nrequire example.com/library v1.0.0\n"))
		}},
		{name: "main moved during coverage", action: "close-superseded", replacement: 100, reject: "coverage evidence changed", setup: func(f *nativeReconcileFixture) { f.mergedReplacement(); f.moveMain = true }},
		{name: "repository activity does not block closure", action: "close-superseded", replacement: 100, body: closeBody, setup: func(f *nativeReconcileFixture) {
			f.mergedReplacement()
			f.duringCoverage = func(pull map[string]any) {
				repo := pull["base"].(map[string]any)["repo"].(map[string]any)
				repo["pushed_at"] = "2026-11-25T00:00:00Z"
			}
		}},
		{name: "merge identity changed during coverage", action: "close-superseded", replacement: 100, reject: "coverage evidence changed", setup: func(f *nativeReconcileFixture) {
			f.mergedReplacement()
			f.duringCoverage = func(pull map[string]any) {
				pull["merge_commit_sha"] = nativeInventoryTestSHA(104)
			}
		}},
		{name: "ownership changed during coverage", action: "close-superseded", replacement: 100, reject: "coverage evidence changed", setup: func(f *nativeReconcileFixture) {
			f.mergedReplacement()
			f.duringCoverage = func(pull map[string]any) {
				pull["body"] = strings.ReplaceAll(pull["body"].(string), nativeInventoryTestSHA(1), nativeInventoryTestSHA(7))
			}
		}},
		{name: "malformed write receipt is not retried", action: "admit", body: admit, reject: "comment response incomplete", setup: func(f *nativeReconcileFixture) { f.actionSource(); f.invalidReceipt = true }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := &nativeReconcileFixture{nativeInventoryTestFixture: newNativeInventoryTestFixture(t)}
			test.setup(f)
			number := test.number
			if number == 0 {
				number = 1
			}
			payload := map[string]any{"number": number, "expected_head_sha": nativeInventoryTestSHA(number), "action": test.action}
			if test.evidence != "" {
				payload["evidence"] = test.evidence
			}
			if test.replacement != 0 {
				payload["replacement_pr"] = test.replacement
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			request, err := nativeReconcileOutput(t, string(raw), true)
			if err != nil {
				t.Fatal(err)
			}
			p := f.publisher()
			result, err := p.Reconcile(context.Background(), request)
			if test.reject != "" {
				if err == nil || !strings.Contains(err.Error(), test.reject) {
					t.Fatalf("expected %q error, got %v (%v)", test.reject, result, err)
				}
			} else if err != nil || !reflect.DeepEqual(result, expectedResult(number, test.action)) {
				t.Fatalf("unexpected result %v, error %v", result, err)
			}
			if test.repeated != "" {
				result, err := p.Reconcile(context.Background(), request)
				if reject, ok := strings.CutPrefix(test.repeated, "error:"); ok {
					if err == nil || !strings.Contains(err.Error(), reject) {
						t.Fatalf("repeat error = %v, want %q", err, reject)
					}
				} else if err != nil || result["status"] != test.repeated {
					t.Fatalf("repeat = %v (%v), want %q", result, err, test.repeated)
				}
			}
			if test.body == "" && len(f.writes) != 0 || test.body != "" && !reflect.DeepEqual(f.writes, []string{test.body}) {
				t.Fatalf("writes = %q, want at most the exact comment %q", f.writes, test.body)
			}
			if test.action == "close-superseded" && test.reject == "" && len(f.closes) != 1 {
				t.Fatalf("closes = %v, want exactly one App close", f.closes)
			}
		})
	}
}
