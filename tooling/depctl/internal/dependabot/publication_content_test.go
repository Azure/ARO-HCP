// Copyright 2027 Microsoft Corporation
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
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

// NativePublicationFixtureBlob constructs a valid Git object identity for fixture file bytes.
func nativePublicationFixtureBlob(text string) map[string]any {
	sha := sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(text), text)))
	return map[string]any{"type": "file", "sha": fmt.Sprintf("%x", sha), "size": len(text), "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(text))}
}

// TestNativePublicationContent checks complete small/large blob identity, size and encoding evidence.
func TestNativePublicationContent(t *testing.T) {
	sha := strings.Repeat("a", 40)
	text := "module example.test/root\n"
	tests := []struct {
		name      string
		configure func(map[string]any, *nativeIntegrationFixture)
		wantError bool
	}{
		{name: "regular file"},
		{name: "large file fallback", configure: func(file map[string]any, f *nativeIntegrationFixture) {
			blob := nativePublicationFixtureBlob(text)
			file["encoding"] = "none"
			delete(file, "content")
			f.overrides["git/blobs/"+blob["sha"].(string)] = blob
		}},
		{name: "missing size", configure: func(file map[string]any, _ *nativeIntegrationFixture) { delete(file, "size") }, wantError: true},
		{name: "truncated bytes", configure: func(file map[string]any, _ *nativeIntegrationFixture) { file["size"] = len(text) + 1 }, wantError: true},
		{name: "wrong blob identity", configure: func(file map[string]any, _ *nativeIntegrationFixture) { file["sha"] = strings.Repeat("b", 40) }, wantError: true},
		{name: "invalid base64", configure: func(file map[string]any, _ *nativeIntegrationFixture) { file["content"] = "!!!" }, wantError: true},
		{name: "symlink rejected", configure: func(file map[string]any, _ *nativeIntegrationFixture) { file["type"] = "symlink" }, wantError: true},
		{name: "missing content", configure: func(file map[string]any, _ *nativeIntegrationFixture) { delete(file, "content") }, wantError: true},
		{name: "large blob identity changed", configure: func(file map[string]any, f *nativeIntegrationFixture) {
			blob := nativePublicationFixtureBlob(text)
			original := blob["sha"].(string)
			file["encoding"] = "none"
			blob["sha"] = strings.Repeat("b", 40)
			f.overrides["git/blobs/"+original] = blob
		}, wantError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newNativeIntegrationFixture(t)
			file := nativePublicationFixtureBlob(text)
			fixture.overrides["contents/go.mod?ref="+sha] = file
			if test.configure != nil {
				test.configure(file, fixture)
			}
			got, err := fixture.publisher.nativePublicationContent(t.Context(), sha, "go.mod")
			if (err != nil) != test.wantError {
				t.Fatalf("content error %v, want error %v", err, test.wantError)
			}
			if !test.wantError && got != text {
				t.Fatalf("content = %q, want %q", got, text)
			}
		})
	}
}

// NativePublicationTestGit executes real plumbing in repositories created exclusively by the test.
func nativePublicationTestGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	repo := &repository.Repo{Path: root}
	output, err := repo.NativeGit(context.Background(), nil, "", args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(output))
}

// CandidateFixtureWrite creates fixture files for candidate tests.
func candidateFixtureWrite(t *testing.T, root, name, text string) {
	t.Helper()
	target := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
