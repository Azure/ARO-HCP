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

package dependabot

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/pkg/depctl"
)

func TestNativePublishRejectsUnsafeInputsBeforeCredentials(t *testing.T) {
	for _, tc := range []struct {
		name       string
		repository string
		output     string
		missing    bool
	}{
		{name: "invalid repository", repository: "Azure/ARO-HCP/extra", output: `{"items":[]}`},
		{name: "malformed output", repository: "Azure/ARO-HCP", output: `{`},
		{name: "missing output", repository: "Azure/ARO-HCP", missing: true},
		{name: "missing artifact", repository: "Azure/ARO-HCP", output: `{"items":[{"type":"native_replacement","request_sha256":"` + strings.Repeat("0", 64) + `"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GH_TOKEN", "")
			t.Setenv("GITHUB_TOKEN", "")
			t.Setenv("CI_TOKEN", "")
			t.Setenv("PATH", t.TempDir())
			root := t.TempDir()
			outputFile := filepath.Join(root, "agent_output.json")
			if !tc.missing {
				if err := os.WriteFile(outputFile, []byte(tc.output), 0600); err != nil {
					t.Fatal(err)
				}
			}
			output, err := executeNativeCommand(t, []string{"native", "publish", "--repository", tc.repository, "--repo", root, "--output-file", outputFile})
			var exit *depctl.ExitError
			if !errors.As(err, &exit) || exit.Code != depctl.ExitInvalid {
				t.Fatalf("unsafe request must fail before authentication: output=%q error=%v", output, err)
			}
		})
	}
}

func TestNativePublishRequiresVerificationOfExactRequest(t *testing.T) {
	root := t.TempDir()
	artifact := filepath.Join(root, "agent")
	if err := os.Mkdir(artifact, 0o700); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{
		"source_prs":        []map[string]any{{"number": 42, "head_sha": strings.Repeat("a", 40)}},
		"expected_base_sha": strings.Repeat("b", 40),
		"title":             "chore(deps): update TypeSpec",
		"body":              "Update the TypeSpec SDK.",
		"patch":             "diff --git a/api/package.json b/api/package.json\n--- a/api/package.json\n+++ b/api/package.json\n@@ -1 +1 @@\n-old\n+new\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifact, "native-replacement-request.json"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(payload))
	output := filepath.Join(root, "agent_output.json")
	envelope := fmt.Sprintf(`{"items":[{"type":"native_replacement","request_sha256":%q}]}`, digest)
	if err := os.WriteFile(output, []byte(envelope), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mismatch := range []string{"", strings.Repeat("0", 64)} {
		options := rawNativePublishOptions{repository: "Azure/ARO-HCP", root: root, outputFile: output, verifiedDigest: mismatch}
		if _, err := options.Validate(); err == nil || !strings.Contains(err.Error(), "verification for this request") {
			t.Fatalf("unverified request reached publication: %v", err)
		}
	}
	options := rawNativePublishOptions{repository: "Azure/ARO-HCP", root: root, outputFile: output, verifiedDigest: digest}
	if _, err := options.Validate(); err != nil {
		t.Fatalf("verified request rejected: %v", err)
	}
}

func TestNativePublishNoRequestNeedsNoCredentialsOrGit(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("CI_TOKEN", "")
	t.Setenv("PATH", t.TempDir())
	root := t.TempDir()
	outputFile := filepath.Join(root, "agent_output.json")
	if err := os.WriteFile(outputFile, []byte(`{"items":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	output, err := executeNativeCommand(t, []string{"native", "publish", "--repository", "Azure/ARO-HCP", "--repo", root, "--output-file", outputFile})
	if err != nil {
		t.Fatalf("empty publication must succeed offline: %v; output=%s", err, output)
	}
	var receipt struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &receipt); err != nil || receipt.Status != "no-request" {
		t.Fatalf("unexpected no-request receipt: %s, error=%v", output, err)
	}
}
