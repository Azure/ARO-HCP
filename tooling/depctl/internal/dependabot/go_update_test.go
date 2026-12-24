// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"archive/zip"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/model"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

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
		addGoRelease(t, proxy, "example.com/library", version, "require example.com/companion "+version+"\n")
	}
	f := newNativeIntegrationFixture(t, func(f *nativeIntegrationFixture) {
		f.write("backend/go.mod", "module example.test/backend\n\ngo 1.26.0\nrequire (\nexample.com/library v1.0.0\nexample.com/companion v1.0.0\n)\n")
		f.write("backend/main.go", "package main\nimport (\n_ \"example.com/companion\"\n_ \"example.com/library\"\n)\nfunc main() {}\n")
		// The new companion release renames this file to library.go.
		f.write("vendor/example.com/companion/old.go", "package library\n")
		f.write("Makefile", "vendor:\n\tcd backend && GOWORK=off go mod tidy && GOWORK=off go mod vendor -o ../vendor\nverify-vendor:\n\tgrep 'example.com/companion v1.1.0' vendor/modules.txt\n.PHONY: vendor verify-vendor\n")
	})
	delete(f.pulls, 1)
	repo := &repository.Repo{Path: f.root}
	update := discovery.GoModuleUpdate{Module: "example.com/library", Target: "v1.1.0", Status: model.VersionOutdated, Consumers: []discovery.GoConsumer{{Manifest: "backend/go.mod", Current: "v1.0.0"}}}
	broken := update
	broken.Module = "example.com/broken"
	plan := discovery.GoUpdatePlan{BaseSHA: f.base, Modules: []discovery.GoModuleUpdate{broken, update}}
	var log bytes.Buffer
	request, err := PrepareGoUpdate(t.Context(), repo, plan, t.TempDir(), nil, &log)
	if err != nil {
		t.Fatal(err)
	}
	if request == nil || len(request.Updates) != 1 || request.Updates[0].Module != update.Module || !strings.Contains(log.String(), broken.Module) {
		t.Fatalf("request=%+v, diagnostics=%s", request, log.String())
	}
	if f.git("rev-parse", "HEAD") != f.base || f.git("status", "--porcelain") != "" {
		t.Fatal("preparation changed source checkout")
	}
	bad := *request
	bad.Metadata = bad.Tree
	if _, err := f.publisher.PublishGoUpdate(t.Context(), repo, bad); err == nil || len(f.writes) != 0 {
		t.Fatalf("mixed metadata and vendor accepted: %v", err)
	}
	first, err := f.publisher.PublishGoUpdate(t.Context(), repo, *request)
	if err != nil {
		t.Fatal(err)
	}
	if first.Number != 100 || f.pulls[100]["draft"] != false {
		t.Fatalf("expected ready robot PR: %+v", first)
	}
	head := first.HeadSHA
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
	second, err := f.publisher.PublishGoUpdate(t.Context(), repo, *request)
	if err != nil || second.Number != first.Number || second.Outcome != "existing" || len(f.pulls) != 1 {
		t.Fatalf("repeat publication = %+v, %v", second, err)
	}
	open, err := f.publisher.shared.OpenPullRequests(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	plan.Modules = plan.Modules[1:]
	if next, err := PrepareGoUpdate(t.Context(), repo, plan, t.TempDir(), open, &log); err != nil || next != nil {
		t.Fatalf("existing update did not skip generation: %+v, %v", next, err)
	}
	delete(f.pulls, first.Number)
	f.git("push", f.remote, head+":refs/heads/main")
	if _, err := f.publisher.PublishGoUpdate(t.Context(), repo, *request); !errors.Is(err, repository.ErrPublicationBaseMoved) {
		t.Fatalf("stale request = %v", err)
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
		if (goFamily(tc.a) == goFamily(tc.b)) != tc.together {
			t.Errorf("incorrect grouping for %s and %s", tc.a, tc.b)
		}
	}
}
