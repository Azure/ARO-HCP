// Copyright 2027 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// candidateSDKFixture identifies the generated SDK consumer tree used by allowlist tests.
const candidateSDKFixture = "test/sdk/v20990101preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"

func TestNativeRequestLocalPathAllowlist(t *testing.T) {
	group := nativeInventoryGroup{Ecosystem: "npm", Family: "typespec"}
	for _, path := range []string{"api/redhatopenshift/resource.tsp", "internal/azureapi/v1/generated/types.go", "test/sdk/v20261101preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp/go.mod", "test/sdk/v20261101/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp/testdata/_metadata.json", "vendor/github.com/Azure/ARO-HCP/test/sdk/v20261101/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp/models.go"} {
		if err := nativeValidateReplacementPaths([]string{path}, group); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"vendor/github.com/Azure/ARO-HCP/test/sdk/v20261101/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp/models.go", nativeAcrauthModule + "/vendor/modules.txt"} {
		if err := nativeValidateReplacementPaths([]string{path}, group); err != nil {
			t.Fatal(err)
		}
	}
	if err := nativeValidateReplacementPaths([]string{"go.work"}, group); err == nil {
		t.Error("accepted go.work")
	}
	if err := nativeValidateReplacementPaths([]string{candidateSDKFixture + "/models.go", "unrelated/file.go"}, group); err == nil {
		t.Error("accepted unrelated path")
	}
	for _, name := range []string{"internal/go.mod", "vendor/example/package.json", nativeAcrauthModule + "/vendor/example/models.go"} {
		if err := nativeValidateReplacementPaths([]string{name}, nativeInventoryGroup{Ecosystem: "npm", Family: "prettier"}); err == nil {
			t.Errorf("accepted Go output for an ungenerated family: %s", name)
		}
	}
	for _, patch := range []string{"", "diff --git a/go.mod b/go.mod\nold mode 100644\nnew mode 100755\n@@ -1 +1 @@\n-a\n+b\n", "diff --git a/go.mod b/go.mod\nnew file mode 120000\n@@ -0,0 +1 @@\n+target\n", "diff --git a/go.mod b/go.mod\nGIT binary patch\n"} {
		if _, err := nativePatchPaths(patch); err == nil {
			t.Fatal("accepted invalid patch")
		}
	}
}

// nativeRequestGit runs isolated git plumbing for tests.
func nativeRequestGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
