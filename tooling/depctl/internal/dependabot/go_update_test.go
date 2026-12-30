// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/model"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// TestDirectUpdateSlots keeps unrelated ecosystems independent until a proposal merges.
func TestDirectUpdateSlots(t *testing.T) {
	updates := []discovery.Update{{Package: "example.com/next"}}
	for _, ecosystem := range []string{"go", "npm", "docker"} {
		t.Run(ecosystem, func(t *testing.T) {
			const base = "0123456789ab"
			pr := githublib.PullRequest{Number: 42, Author: policy.Robot, BaseRef: "main", HeadRef: updateBranchPrefix(ecosystem, "other") + base + "-abc"}
			if _, busy := openUpdate([]githublib.PullRequest{pr}, ecosystem, map[int]bool{42: true}, updates); ecosystem != "docker" && busy != 0 {
				t.Fatal("covered proposal blocked an unrelated family")
			}
			for _, lane := range []string{"go", "npm", "docker"} {
				match, busy := openUpdate([]githublib.PullRequest{pr}, lane, nil, updates)
				if match != 0 || (busy == 42) != (lane == ecosystem) {
					t.Fatalf("open %s proposal reserved %s: match=%d busy=%d", ecosystem, lane, match, busy)
				}
			}
			pr.Labels = []string{"do-not-merge/hold"}
			if _, busy := openUpdate([]githublib.PullRequest{pr}, ecosystem, nil, updates); ecosystem != "docker" && busy != 0 {
				t.Fatal("held proposal blocked an unrelated routine family")
			}
			if match, busy := openUpdate(nil, ecosystem, nil, updates); match != 0 || busy != 0 {
				t.Fatal("merged proposal still reserves the slot")
			}
		})
	}
}

// TestSecuritySlot keeps a held family reserved without blocking independent fixes.
func TestSecuritySlot(t *testing.T) {
	pr := githublib.PullRequest{Number: 42, Author: policy.Robot, BaseRef: "main", HeadRef: updateBranchPrefix("go", "example.com/held") + "abc", Labels: []string{"do-not-merge/hold"}}
	for _, tc := range []struct {
		name string
		want int
	}{{"example.com/held", 42}, {"example.com/independent", 0}} {
		match, busy := openUpdate([]githublib.PullRequest{pr}, "go", nil, []discovery.Update{{Package: tc.name, Alerts: []int{17}}})
		if match != tc.want || busy != 0 {
			t.Fatalf("%s: match=%d busy=%d", tc.name, match, busy)
		}
	}
}

// TestSecurityOverlap keeps unrelated packages in the same manifest eligible.
func TestSecurityOverlap(t *testing.T) {
	const repo = "Azure/ARO-HCP"
	pull := githublib.PullRequest{Number: 22, Author: policy.Robot, HeadRepo: repo, BaseRepo: repo, BaseRef: "main", Labels: []string{policy.SecurityLabel, "do-not-merge/hold"}}
	plan := discovery.UpdatePlan{Ecosystem: "go"}
	for _, name := range []string{"example.com/held", "example.com/independent"} {
		plan.Updates = append(plan.Updates, discovery.Update{Package: name, Status: model.VersionOutdated, Consumers: []discovery.Consumer{{Manifest: "go.mod"}}})
	}
	proposals, err := proposalFiles(t.Context(), repo, []githublib.PullRequest{pull}, "go", func(context.Context, string) ([]byte, error) {
		return []byte(`[{"filename":"go.mod","status":"modified","patch":"@@ -1 +1 @@\n-require example.com/held v1.0.0\n+require example.com/held v1.1.0"}]`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	reserved := reservations(proposals, "go", plan.Updates)
	if reserved["example.com/held"] != 22 || reserved["example.com/independent"] != 0 {
		t.Fatalf("reservations=%v", reserved)
	}
}

// Serve a real Go module from a local file proxy, without GitHub or a public registry.
func addGoRelease(t *testing.T, proxy, name, version, requires string) {
	t.Helper()
	dir := filepath.Join(proxy, name, "@v")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := "module " + name + "\n\ngo 1.26.0\n" + requires
	var data bytes.Buffer
	w := zip.NewWriter(&data)
	for path, content := range map[string]string{"go.mod": file, "library.go": "package library\n"} {
		entry, err := w.Create(name + "@" + version + "/" + path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{version + ".mod": file, version + ".zip": data.String(), version + ".info": `{"Version":"` + version + `","Time":"2026-01-01T00:00:00Z"}`, "list": version + "\n"} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestDirectGoUpdate checks a companion upgrade, failure isolation, publication and repeat runs.
func TestDirectGoUpdate(t *testing.T) {
	proxy := t.TempDir()
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOPROXY", "file://"+proxy)
	t.Setenv("GONOPROXY", "none")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", "-modcacherw")
	for _, version := range []string{"v1.0.0", "v1.1.0"} {
		addGoRelease(t, proxy, "example.com/companion", version, "")
		addGoRelease(t, proxy, "example.com/other", version, "")
		addGoRelease(t, proxy, "example.com/library", version, "require example.com/companion "+version+"\n")
	}
	const notice = "vendor/github.com/microsoftgraph/msgraph-sdk-go/THIRD PARTY NOTICES"
	f := newNativeIntegrationFixture(t, func(f *nativeIntegrationFixture) {
		f.write(notice, "old license\n")
		f.write("backend/go.mod", "module example.test/backend\n\ngo 1.26.0\nrequire (\nexample.com/library v1.0.0\nexample.com/companion v1.0.0\nexample.com/other v1.0.0\n)\n")
		f.write("backend/main.go", "package main\nimport (\n_ \"example.com/companion\"\n_ \"example.com/library\"\n_ \"example.com/other\"\n)\nfunc main() {}\n")
		// The new companion release renames this file to library.go.
		f.write("vendor/example.com/companion/old.go", "package library\n")
		f.write("Makefile", "vendor:\n\tcd backend && GOWORK=off go mod tidy && GOWORK=off go mod vendor -o ../vendor\nverify-vendor:\n\tgrep -E 'example.com/(companion|other) v1.1.0' vendor/modules.txt\n.PHONY: vendor verify-vendor\n")
	})
	delete(f.pulls, 1)
	repo := &repository.Repo{Path: f.root}
	update := discovery.Update{Package: "example.com/library", Target: "v1.1.0", Status: model.VersionOutdated, Consumers: []discovery.Consumer{{Manifest: "backend/go.mod", Current: "v1.0.0"}}}
	broken := update
	broken.Package = "example.com/z-broken"
	broken.Alerts = []int{10}
	plan := discovery.UpdatePlan{Ecosystem: "go", BaseSHA: f.base, Updates: []discovery.Update{update, broken}}
	var log bytes.Buffer
	request, err := PrepareUpdate(t.Context(), repo, plan, t.TempDir(), nil, "", nil, &log)
	if err != nil {
		t.Fatal(err)
	}
	if request == nil || len(request.Updates) != 1 || request.Updates[0].Package != update.Package || !strings.Contains(log.String(), broken.Package) {
		t.Fatalf("request=%+v, diagnostics=%s", request, log.String())
	}
	if f.git("rev-parse", "HEAD") != f.base || f.git("status", "--porcelain") != "" {
		t.Fatal("preparation changed source checkout")
	}
	bad := *request
	bad.Metadata = bad.Tree
	if _, err := f.publisher.PublishUpdate(t.Context(), repo, bad); err == nil || len(f.writes) != 0 {
		t.Fatalf("mixed metadata and vendor accepted: %v", err)
	}
	f.failWrite = "POST pulls"
	if _, err := f.publisher.PublishUpdate(t.Context(), repo, *request); err == nil {
		t.Fatal("expected interrupted PR creation")
	}
	f.failWrite = ""
	ref := f.remoteGit("for-each-ref", "--format=%(refname)", "refs/heads/depctl-go-*")
	pushed := f.remoteGit("rev-parse", ref)
	if deleted := f.remoteGit("diff", "--name-only", "--diff-filter=D", f.base, pushed, "--", notice); deleted != notice {
		t.Fatalf("missing vendor deletion: %q", deleted)
	}
	first, err := f.publisher.PublishUpdate(t.Context(), repo, *request)
	if err != nil {
		t.Fatal(err)
	}
	if first.Number != 100 || f.pulls[100]["draft"] != false {
		t.Fatalf("expected ready robot PR: %+v", first)
	}
	head := first.HeadSHA
	if head != pushed {
		t.Fatalf("retry replaced %s with %s", pushed, head)
	}
	if f.remoteGit("rev-parse", head+"^^") != f.base || !strings.Contains(f.remoteGit("show", head+"^:backend/go.mod"), "example.com/companion v1.1.0") {
		t.Fatal("missing resolver-selected companion upgrade in first commit")
	}
	if diff := f.remoteGit("diff", "--name-only", head+"^", head, "--", ".", ":!vendor"); diff != "" {
		t.Fatalf("last commit includes non-vendor changes: %s", diff)
	}
	if !strings.Contains(f.remoteGit("show", head+":vendor/modules.txt"), "example.com/library v1.1.0") {
		t.Fatal("vendor tree did not reach requested target")
	}
	pr := f.detail(first.Number)
	kind, err := policy.OwnedKind(policy.PullRequest{Author: policy.Robot, Base: "main", HeadRepo: "owner/repo", BaseRepo: "owner/repo", HeadRef: pr["head"].(map[string]any)["ref"].(string), Title: pr["title"].(string), Body: pr["body"].(string)}, "owner/repo")
	if err != nil || kind != policy.KindDependency {
		t.Fatalf("not routed to dependency maintenance: %s %v", kind, err)
	}
	second, err := f.publisher.PublishUpdate(t.Context(), repo, *request)
	if err != nil || second.Number != first.Number || second.Outcome != "existing" || len(f.pulls) != 1 {
		t.Fatalf("repeat publication = %+v, %v", second, err)
	}
	open, err := f.publisher.shared.OpenPullRequests(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	changes, err := request.changedPins(t.Context(), repo, []string{"backend/go.mod"})
	if err != nil || !slices.ContainsFunc(changes, func(row discovery.Update) bool { return row.Package == "example.com/companion" }) {
		t.Fatalf("missing companion: %+v, %v", changes, err)
	}
	for _, tc := range []struct{ target, outcome string }{{"v1.0.1", "existing"}, {"v1.2.0", "busy"}} {
		security := update
		security.Alerts, security.Target = []int{11}, tc.target
		proposal := *request
		proposal.Updates = []discovery.Update{security}
		receipt, err := f.publisher.updateReceipt(t.Context(), open, first.Number, proposal)
		if err != nil || receipt.Outcome != tc.outcome {
			t.Fatalf("target %s: %+v, %v", tc.target, receipt, err)
		}
		if err := proposal.validateGo(t.Context(), repo, []string{"backend/go.mod"}); (err == nil) != (tc.outcome == "existing") {
			t.Fatalf("target %s: %v", tc.target, err)
		}
	}
	// A new alert on the routine proposal must not open a competing branch.
	update.Alerts = []int{11}
	plan.Updates = []discovery.Update{update}
	raw := func(_ context.Context, endpoint string) ([]byte, error) {
		if strings.Contains(endpoint, "/files") {
			return []byte(`[{"filename":"backend/go.mod","status":"modified","patch":"@@ -1 +1 @@\n-require example.com/library v1.0.0\n+require example.com/library v1.1.0"}]`), nil
		}
		return json.Marshal(nativePublicationFixtureBlob(f.remoteGit("show", head+":backend/go.mod")))
	}
	proposals, err := proposalFiles(t.Context(), "owner/repo", open, "go", raw)
	if err != nil {
		t.Fatal(err)
	}
	f.write("docs.txt", "docs only\n")
	f.commit("docs only")
	docs := f.git("rev-parse", "HEAD")
	for _, tc := range []struct {
		base    string
		covered bool
	}{{docs, false}, {request.Tree, true}} {
		covered := coveredProposals(t.Context(), repo, tc.base, "go", proposals, raw)
		if covered[first.Number] != tc.covered {
			t.Fatalf("main %s: covered=%v", tc.base, covered)
		}
	}
	f.git("checkout", "--detach", f.base)
	for _, kind := range []string{"direct", "remediation"} {
		pull := open[0]
		pull.HeadRef = updateBranchPrefix("go", "example.com/companion") + f.base[:12] + "-abc"
		pull.Labels = []string{policy.HoldLabel}
		if kind == "remediation" {
			pull.HeadRef = "security-fix"
			pull.Labels = append(pull.Labels, policy.SecurityLabel)
		}
		companion := func(context.Context, string) ([]byte, error) {
			return []byte(`[{"filename":"backend/go.mod","status":"modified","patch":"@@ -1 +1 @@\n-require example.com/companion v1.0.0\n+require example.com/companion v1.1.0"}]`), nil
		}
		log.Reset()
		other := update
		other.Package = "example.com/other"
		both := plan
		both.Updates = []discovery.Update{update, other}
		next, err := PrepareUpdate(t.Context(), repo, both, t.TempDir(), []githublib.PullRequest{pull}, "owner/repo", companion, &log)
		if err != nil || next == nil || next.Updates[0].Package != other.Package || !strings.Contains(log.String(), "resolved dependency blocked by open PR #100") {
			t.Fatalf("%s companion: %+v, %v, %s", kind, next, err, log.String())
		}
	}
	open[0].Labels = []string{policy.HoldLabel}
	for _, target := range []string{"v1.1.0", "v1.2.0"} {
		log.Reset()
		plan.Updates[0].Target = target
		next, err := PrepareUpdate(t.Context(), repo, plan, t.TempDir(), open, "owner/repo", raw, &log)
		if err != nil || next != nil || strings.Contains(log.String(), "backend/go.mod uncovered") != (target == "v1.2.0") {
			t.Fatalf("target %s: %+v, %v, %s", target, next, err, log.String())
		}
	}
	delete(f.pulls, first.Number)
	other := f.remoteGit("rev-parse", head+"^")
	f.remoteGit("update-ref", ref, other)
	if _, err := f.publisher.PublishUpdate(t.Context(), repo, *request); err == nil || len(f.pulls) != 0 || f.remoteGit("rev-parse", ref) != other {
		t.Fatalf("retry did not preserve a different branch: %v", err)
	}
	f.remoteGit("update-ref", ref, head)
	f.git("push", f.remote, head+":refs/heads/main")
	// A main tip that contains the prepared base is accepted: the proposal
	// publishes instead of failing on unrelated forward movement.
	if _, err := f.publisher.PublishUpdate(t.Context(), repo, *request); err != nil {
		t.Fatalf("main advanced: %v", err)
	}
}

// TestGoPlanPinMismatch rejects a downgrade or an indirect pin before invoking Go.
func TestGoPlanPinMismatch(t *testing.T) {
	t.Setenv("GOPROXY", "off")
	for _, tc := range []struct{ name, requirement string }{
		{"newer direct", "v1.2.0"},
		{"indirect", "v1.0.0 // indirect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeIntegrationFixture(t, func(f *nativeIntegrationFixture) {
				f.write("app/go.mod", "module example.test/app\nrequire example.com/library "+tc.requirement+"\n")
			})
			f.write("app/go.mod", "module example.test/app\nrequire example.com/library v1.0.0\n")
			update := discovery.Update{Package: "example.com/library", Target: "v1.1.0", Consumers: []discovery.Consumer{{Manifest: "app/go.mod", Current: "v1.0.0"}}}
			_, err := prepareFamily(t.Context(), &repository.Repo{Path: f.root}, f.base, t.TempDir(), "go", []discovery.Update{update}, nil)
			if err == nil || !strings.Contains(err.Error(), "app/go.mod does not directly require example.com/library@v1.0.0") {
				t.Fatalf("unexpected plan result: %v", err)
			}
		})
	}
}

// TestGoPublicationRenameLimit counts one renamed file while checking both vendor paths.
func TestGoPublicationRenameLimit(t *testing.T) {
	f := newNativeIntegrationFixture(t)
	repo := &repository.Repo{Path: f.root}
	f.write("backend/go.mod", "module example.test/backend\nrequire example.com/library v1.1.0\n")
	f.git("add", "backend/go.mod")
	r := UpdateRequest{Ecosystem: "go", Base: f.base, Metadata: f.git("write-tree"), Updates: []discovery.Update{{
		Package: "example.com/library", Target: "v1.1.0", Status: model.VersionOutdated,
		Consumers: []discovery.Consumer{{Manifest: "backend/go.mod", Current: "v1.0.0"}},
	}}}
	f.git("mv", "vendor/modules.txt", "vendor/renamed.txt")
	blob := f.git("rev-parse", f.base+":vendor/example.com/library/library.go")
	var entries bytes.Buffer
	for i := range githublib.MaxPublicationFiles - 3 {
		fmt.Fprintf(&entries, "100644 %s\tvendor/generated/%d.go\n", blob, i)
	}
	if _, err := repo.NativeGit(t.Context(), entries.Bytes(), "", "update-index", "--index-info"); err != nil {
		t.Fatal(err)
	}
	r.Tree = f.git("write-tree")
	paths, err := r.Validate(t.Context(), repo)
	if err != nil || len(paths) != githublib.MaxPublicationFiles-1 {
		t.Fatalf("rename below limit: %d paths, %v", len(paths), err)
	}
	f.git("update-index", "--add", "--cacheinfo", "100644,"+blob+",vendor/extra.go")
	r.Tree = f.git("write-tree")
	if _, err := r.Validate(t.Context(), repo); err == nil || !strings.Contains(err.Error(), "fewer than") {
		t.Fatalf("expected file limit, got %v", err)
	}
}

// TestGoUpdateHelmFixtures checks the consumer's tracked snapshots without staging other test output.
func TestGoUpdateHelmFixtures(t *testing.T) {
	const fixture = "backend/zz_fixture_TestHelmTemplate_backend.yaml"
	f := newNativeIntegrationFixture(t, func(f *nativeIntegrationFixture) {
		f.write(fixture, "old\n")
		f.write("go.work", "go 1.26.0\nuse ./tooling/helmtest\n")
		f.write("tooling/helmtest/go.mod", "module example.test/helmtest\n\ngo 1.26.0\n")
		f.write("tooling/helmtest/render_test.go", `package helmtest
import ("os"; "testing")
func TestHelmTemplate(t *testing.T) {
 if os.Getenv("UPDATE")!="true" {t.Fatal("expected update mode")}
 if err:=os.WriteFile("../../backend/zz_fixture_TestHelmTemplate_backend.yaml",[]byte("rendered\n"),0600);err!=nil{t.Fatal(err)}
 if err:=os.WriteFile("../../backend/Dockerfile",[]byte("unrelated\n"),0600);err!=nil{t.Fatal(err)}
}`)
	})
	t.Setenv("DEPCTL_HELM_TEST_IMAGE", "")
	t.Setenv("GOFLAGS", "")
	f.write("vendor/modules.txt", "")
	f.write("tooling/helmtest/go.mod", "module example.test/helmtest\n\ngo 1.26.0\n// dependency update\n")
	f.git("add", "tooling/helmtest/go.mod")
	v, err := newNativeCandidate(f.root, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.updateHelmFixtures(t.Context(), f.base, nil); err != nil {
		t.Fatal(err)
	}
	if f.git("show", ":"+fixture) != "rendered" || f.git("show", ":backend/Dockerfile") != f.git("show", f.base+":backend/Dockerfile") {
		t.Fatal("expected only the renderer's fixture change in the candidate")
	}
}

// TestDirectGoFamilies keeps unrelated modules separate from coordinated releases.
func TestDirectGoFamilies(t *testing.T) {
	for _, tc := range []struct {
		a, b     string
		together bool
	}{
		{"k8s.io/api", "sigs.k8s.io/controller-runtime", true},
		{"go.opentelemetry.io/otel", "go.opentelemetry.io/otel/sdk", true},
		{"github.com/Azure/azure-sdk-for-go/sdk/azcore", "github.com/Azure/azure-sdk-for-go/sdk/azidentity", true},
		{"github.com/Azure/ARO-Tools/config", "github.com/Azure/ARO-Tools/pipelines", true},
		{"helm.sh/helm/v4", "k8s.io/client-go", false},
	} {
		if (updateFamily("go", tc.a) == updateFamily("go", tc.b)) != tc.together {
			t.Errorf("incorrect grouping for %s and %s", tc.a, tc.b)
		}
	}
}

// TestStaleUpdateRejectsProtectedProposals verifies that only an exact,
// unprotected robot proposal on an older base is eligible for replacement.
func TestStaleUpdateRejectsProtectedProposals(t *testing.T) {
	const (
		repo   = "Azure/ARO-HCP"
		family = "example.com/library"
		base   = "0123456789abcdef0123456789abcdef01234567"
		old    = "1111111111111111111111111111111111111111"
		tree   = "2222222222222222222222222222222222222222"
	)
	branch := updateBranchPrefix("go", family) + "aaaa"
	eligible := githublib.PullRequest{
		Number: 42, Author: policy.Robot, State: "open", BaseRef: "main", BaseSHA: old,
		HeadRef: branch, HeadSHA: old, HeadRepo: repo, BaseRepo: repo,
	}
	raw := func(_ context.Context, endpoint string) ([]byte, error) {
		if strings.Contains(endpoint, "/compare/"+base+"..."+base) {
			return []byte(`{"status":"identical","merge_base_commit":{"sha":"` + base + `"}}`), nil
		}
		if strings.Contains(endpoint, "/compare/") {
			return []byte(`{"status":"diverged","merge_base_commit":{"sha":"aaaa"}}`), nil
		}
		sha := endpoint[strings.LastIndex(endpoint, "/")+1:]
		return json.Marshal(map[string]any{
			"sha":     sha,
			"author":  map[string]any{"login": nativePublicationRobot, "type": "Bot"},
			"commit":  map[string]any{"tree": map[string]any{"sha": tree}},
			"parents": []any{map[string]any{"sha": base}},
		})
	}
	for _, tc := range []struct {
		name   string
		mutate func(*githublib.PullRequest)
	}{
		{"eligible", func(*githublib.PullRequest) {}},
		{"human hold", func(pr *githublib.PullRequest) { pr.Labels = []string{policy.HoldLabel} }},
		{"lgtm", func(pr *githublib.PullRequest) { pr.Labels = []string{"lgtm"} }},
		{"human author", func(pr *githublib.PullRequest) { pr.Author = "octocat" }},
		{"fork head", func(pr *githublib.PullRequest) { pr.HeadRepo = "fork/ARO-HCP" }},
		{"wrong branch family", func(pr *githublib.PullRequest) { pr.HeadRef = updateBranchPrefix("go", "other") + "aaaa" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := eligible
			tc.mutate(&pr)
			got, err := staleUpdate(t.Context(), []githublib.PullRequest{pr}, pr.Number, "go", family, base, repo, raw)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.name == "eligible"
			if (got != nil) != want {
				t.Fatalf("staleUpdate() = %+v, want replacement=%v", got, want)
			}
			if got != nil && (*got != Replacement{Number: 42, Head: old, Branch: branch}) {
				t.Fatalf("replacement = %+v", got)
			}
		})
	}
	if _, err := staleUpdate(t.Context(), []githublib.PullRequest{eligible}, 0, "go", family, base, repo, raw); err != nil {
		t.Fatal(err)
	}
}

// TestCheckInputsRejectsInvalidReplacement guards the publisher against a
// replacement whose identity or branch family does not match the update.
func TestCheckInputsRejectsInvalidReplacement(t *testing.T) {
	const (
		base   = "0123456789abcdef0123456789abcdef01234567"
		old    = "1111111111111111111111111111111111111111"
		tree   = "2222222222222222222222222222222222222222"
		family = "example.com/library"
	)
	updates := []discovery.Update{{
		Package: family, Target: "v1.1.0", Status: model.VersionOutdated,
		Consumers: []discovery.Consumer{{Manifest: "go.mod", Current: "v1.0.0"}},
	}}
	for _, tc := range []struct {
		name    string
		replace *Replacement
		wantErr string
	}{
		{"valid", &Replacement{Number: 42, Head: old, Branch: updateBranchPrefix("go", family) + "aaaa"}, ""},
		{"zero number", &Replacement{Number: 0, Head: old, Branch: updateBranchPrefix("go", family) + "aaaa"}, "invalid stale proposal replacement"},
		{"bad head", &Replacement{Number: 42, Head: "not-a-sha", Branch: updateBranchPrefix("go", family) + "aaaa"}, "invalid stale proposal replacement"},
		{"wrong family branch", &Replacement{Number: 42, Head: old, Branch: updateBranchPrefix("go", "other") + "aaaa"}, "does not match this update"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := UpdateRequest{Ecosystem: "go", Base: base, Metadata: tree, Tree: tree, Updates: updates, Replace: tc.replace}
			err := request.CheckInputs()
			if tc.wantErr == "" && err != nil {
				t.Fatalf("CheckInputs() = %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("CheckInputs() = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// TestStaleReplacementRequiresExactCurrentPR verifies that publication only
// replaces a PR that still has the prepared head, base, branch and marker.
func TestStaleReplacementRequiresExactCurrentPR(t *testing.T) {
	const (
		repo   = "Azure/ARO-HCP"
		old    = "1111111111111111111111111111111111111111"
		marker = "<!-- depctl-go: example.com/library -->"
	)
	branch := updateBranchPrefix("go", "example.com/library") + "aaaa"
	replacement := &Replacement{Number: 42, Head: old, Branch: branch}
	pr := githublib.PullRequest{
		Number: 42, Author: nativePublicationRobot, State: "open", BaseRef: "main",
		HeadRef: branch, HeadSHA: old, HeadRepo: repo, BaseRepo: repo,
		Body: "Title\n\n" + marker + "\n",
	}
	if !staleReplacement(pr, replacement, repo, marker, old) {
		t.Fatal("exact current PR must be replaceable")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*githublib.PullRequest)
	}{
		{"held", func(p *githublib.PullRequest) { p.Labels = []string{policy.HoldLabel} }},
		{"lgtm", func(p *githublib.PullRequest) { p.Labels = []string{"lgtm"} }},
		{"branch changed", func(p *githublib.PullRequest) { p.HeadRef = "other" }},
		{"marker missing", func(p *githublib.PullRequest) { p.Body = "no marker" }},
		{"human author", func(p *githublib.PullRequest) { p.Author = "octocat" }},
		{"fork", func(p *githublib.PullRequest) { p.HeadRepo = "fork/ARO-HCP" }},
		{"head moved", func(p *githublib.PullRequest) { p.HeadSHA = "3333333333333333333333333333333333333333" }},
		{"closed", func(p *githublib.PullRequest) { p.State = "closed" }},
		{"merged", func(p *githublib.PullRequest) { p.Merged = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := pr
			tc.mutate(&candidate)
			if staleReplacement(candidate, replacement, repo, marker, old) {
				t.Fatal("protected or mismatched PR must not be replaced")
			}
		})
	}
	resumed := pr
	resumed.HeadSHA = "3333333333333333333333333333333333333333"
	if !staleReplacement(resumed, replacement, repo, marker, resumed.HeadSHA) {
		t.Fatal("resume of an interrupted replacement must be accepted")
	}
}

// prepareStaleFamilyRebuild seeds a robot-owned stale library PR, advances
// main, and prepares its rebuild. The returned secondScan closure re-runs
// preparation against the rebuilt head so tests can assert idempotence.
func prepareStaleFamilyRebuild(t *testing.T) (f *nativeIntegrationFixture, request *UpdateRequest, branch, oldHead, newBase string, secondScan func(*testing.T, *nativeIntegrationFixture, string, string, string) (*UpdateRequest, error)) {
	proxy := t.TempDir()
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOPROXY", "file://"+proxy)
	t.Setenv("GONOPROXY", "none")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", "-modcacherw")
	for _, version := range []string{"v1.0.0", "v1.1.0"} {
		addGoRelease(t, proxy, "example.com/library", version, "")
	}
	f = newNativeIntegrationFixture(t, func(f *nativeIntegrationFixture) {
		f.write("backend/go.mod", "module example.test/backend\n\ngo 1.26.0\nrequire example.com/library v1.0.0\n")
		f.write("backend/main.go", "package main\nimport _ \"example.com/library\"\nfunc main() {}\n")
		f.write("Makefile", "vendor:\n\tcd backend && GOWORK=off go mod tidy && GOWORK=off go mod vendor -o ../vendor\nverify-vendor:\n\tgrep -E 'example.com/library v1.1.0' vendor/modules.txt\n.PHONY: vendor verify-vendor\n")
	})
	oldBase := f.base
	update := discovery.Update{
		Package: "example.com/library", Target: "v1.1.0", Status: model.VersionOutdated,
		Consumers: []discovery.Consumer{{Manifest: "backend/go.mod", Current: "v1.0.0"}},
	}
	family := updateFamily("go", update.Package)
	branch = updateBranchPrefix("go", family) + oldBase[:12] + "-stale"
	f.git("checkout", "--quiet", "-B", branch, oldBase)
	f.writeGo("v1.1.0", "2")
	f.commit("stale dependency update")
	oldHead = f.git("rev-parse", "HEAD")
	f.git("push", f.remote, "HEAD:refs/heads/"+branch)
	f.git("checkout", "--quiet", "main")
	f.pulls[42] = f.pull(42, nativePublicationRobot, branch, oldHead, "chore(deps): bump example.com/library to v1.1.0", "<!-- depctl-go: "+family+" -->")
	f.files[42] = []any{map[string]any{"filename": "backend/go.mod", "status": "modified"}}

	// Main advances after the PR opened, so the PR base is no longer current.
	f.write("docs.txt", "main moved\n")
	f.commit("advance main")
	newBase = f.git("rev-parse", "HEAD")
	f.git("push", f.remote, "HEAD:refs/heads/main")
	plan := discovery.UpdatePlan{Ecosystem: "go", BaseSHA: newBase, Updates: []discovery.Update{update}}
	raw := func(_ context.Context, endpoint string) ([]byte, error) {
		if strings.Contains(endpoint, "/files") {
			return []byte(`[{"filename":"backend/go.mod","status":"modified","patch":"@@ -1 +1 @@\n-require example.com/library v1.0.0\n+require example.com/library v1.1.0"}]`), nil
		}
		if strings.Contains(endpoint, "/compare/") {
			rest := endpoint[strings.LastIndex(endpoint, "/compare/")+len("/compare/"):]
			ancestor, descendant, ok := strings.Cut(rest, "...")
			if ok && gitRefsContain(f, ancestor, descendant) {
				return []byte(`{"status":"ahead"}`), nil
			}
			return []byte(`{"status":"diverged","merge_base_commit":{"sha":"aaaa"}}`), nil
		}
		if sha := shaFromCommitsEndpoint(endpoint); sha != "" {
			record := map[string]any{
				"sha":     sha,
				"author":  map[string]any{"login": nativePublicationRobot, "type": "Bot"},
				"commit":  map[string]any{"tree": map[string]any{"sha": f.remoteGit("show", "-s", "--format=%T", sha)}},
				"parents": []any{},
			}
			parents := strings.Fields(f.remoteGit("show", "-s", "--format=%P", sha))
			parentList := make([]any, 0, len(parents))
			for _, parent := range parents {
				parentList = append(parentList, map[string]any{"sha": parent})
			}
			record["parents"] = parentList
			return json.Marshal(record)
		}
		return []byte(`{"content":""}`), nil
	}
	stale := githublib.PullRequest{
		Number: 42, Author: policy.Robot, State: "open", BaseRef: "main", BaseSHA: oldBase,
		HeadRef: branch, HeadSHA: oldHead, HeadRepo: "owner/repo", BaseRepo: "owner/repo",
	}
	var log bytes.Buffer
	request, err := PrepareUpdate(t.Context(), &repository.Repo{Path: f.root}, plan, t.TempDir(), []githublib.PullRequest{stale}, "owner/repo", raw, &log)
	if err != nil {
		t.Fatal(err)
	}
	if request == nil || request.Replace == nil || request.Replace.Number != 42 || request.Replace.Head != oldHead {
		t.Fatalf("stale replacement = %+v, diagnostics=%s", request, log.String())
	}
	if request.Base != newBase {
		t.Fatalf("request based on %s, want current main %s", request.Base, newBase)
	}
	paths, err := request.Validate(t.Context(), &repository.Repo{Path: f.root})
	if err != nil {
		t.Fatal(err)
	}
	files := make([]any, 0, len(paths))
	for _, name := range paths {
		files = append(files, map[string]any{"filename": name, "status": "modified"})
	}
	f.files[42] = files
	secondScan = func(t *testing.T, f *nativeIntegrationFixture, branch, head, base string) (*UpdateRequest, error) {
		open := []githublib.PullRequest{{
			Number: 42, Author: policy.Robot, State: "open", BaseRef: "main", BaseSHA: base,
			HeadRef: branch, HeadSHA: head, HeadRepo: "owner/repo", BaseRepo: "owner/repo",
			Title: "chore(deps): bump example.com/library to v1.1.0", Body: "<!-- depctl-go: " + family + " -->",
		}}
		var scanLog bytes.Buffer
		return PrepareUpdate(t.Context(), &repository.Repo{Path: f.root}, plan, t.TempDir(), open, "owner/repo", raw, &scanLog)
	}
	return f, request, branch, oldHead, newBase, secondScan
}

// TestDirectUpdateRebuildsStaleFamilyPR reproduces the stuck direct proposal:
// main advances after the robot opens a routine PR, so the next run must
// rebuild that same PR on current main rather than skipping it forever.
func TestDirectUpdateRebuildsStaleFamilyPR(t *testing.T) {
	f, request, branch, oldHead, newBase, secondScan := prepareStaleFamilyRebuild(t)
	receipt, err := f.publisher.PublishUpdate(t.Context(), &repository.Repo{Path: f.root}, *request)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Number != 42 {
		t.Fatalf("receipt = %+v, want the existing PR", receipt)
	}
	for number, pull := range f.pulls {
		if number != 1 && number != 42 {
			t.Fatalf("replacement opened unexpected PR #%d: %v", number, pull)
		}
	}
	if got := f.pulls[42]["head"].(map[string]any)["ref"]; got != branch {
		t.Fatalf("branch changed to %v", got)
	}
	head := f.remoteGit("rev-parse", "refs/heads/"+branch)
	if head == oldHead {
		t.Fatal("stale branch was not rebuilt")
	}
	parent := f.remoteGit("rev-parse", head+"^")
	if grandparent := f.remoteGit("rev-parse", head+"^^"); grandparent != newBase {
		t.Fatalf("rebuilt base = %s, want current main %s (head %s, parent %s)", grandparent, newBase, head, parent)
	}
	if !strings.Contains(f.remoteGit("show", head+":backend/go.mod"), "example.com/library v1.1.0") {
		t.Fatalf("rebuilt head lacks the dependency update: %s", f.remoteGit("show", head+":backend/go.mod"))
	}
	// A second scan must not rebuild: head now contains current main.
	if request2, err := secondScan(t, f, branch, head, newBase); err != nil {
		t.Fatal(err)
	} else if request2 != nil && request2.Replace != nil {
		t.Fatalf("second scan rebuilt again: %+v", request2.Replace)
	}
}

// TestDirectUpdateSurvivesLaggingPullInventory publishes the rebuilt proposal
// even when the open pull inventory still serves the pre-push head.
func TestDirectUpdateSurvivesLaggingPullInventory(t *testing.T) {
	f, request, branch, oldHead, _, _ := prepareStaleFamilyRebuild(t)
	f.boundary = nil
	f.writes = nil
	// The inventory endpoint keeps serving the stale head while the single
	// proposal read already observes the pushed replacement.
	f.overrides["pulls"] = []any{f.pull(42, nativePublicationRobot, branch, oldHead, "chore(deps): bump example.com/library to v1.1.0", "<!-- depctl-go: "+updateFamily("go", "example.com/library")+" -->")}
	if _, err := f.publisher.PublishUpdate(t.Context(), &repository.Repo{Path: f.root}, *request); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.writes, "PATCH pulls/42") {
		t.Fatalf("metadata update skipped after a lagging inventory: %v", f.writes)
	}
}

// TestDirectUpdateRejectsPersistentWrongHead leaves the proposal metadata
// untouched when the proposal read never serves the pushed head.
func TestDirectUpdateRejectsPersistentWrongHead(t *testing.T) {
	f, request, branch, oldHead, _, _ := prepareStaleFamilyRebuild(t)
	f.boundary = nil
	f.writes = nil
	frozen := f.pull(42, nativePublicationRobot, branch, oldHead, "chore(deps): bump example.com/library to v1.1.0", "<!-- depctl-go: "+updateFamily("go", "example.com/library")+" -->")
	f.overrides["pulls/42"] = frozen
	if _, err := f.publisher.PublishUpdate(t.Context(), &repository.Repo{Path: f.root}, *request); err == nil {
		t.Fatal("publication succeeded with a persistently wrong head")
	}
	for _, write := range f.writes {
		if strings.HasPrefix(write, "PATCH pulls/42") {
			t.Fatalf("metadata edited despite persistent head mismatch: %v", f.writes)
		}
	}
}

func gitRefsContain(f *nativeIntegrationFixture, ancestor, descendant string) bool {
	if ancestor == descendant {
		return true
	}
	return f.remoteGit("merge-base", ancestor, descendant) == ancestor
}

func shaFromCommitsEndpoint(endpoint string) string {
	if index := strings.LastIndex(endpoint, "/commits/"); index >= 0 {
		return strings.TrimPrefix(endpoint[index:], "/commits/")
	}
	return ""
}
