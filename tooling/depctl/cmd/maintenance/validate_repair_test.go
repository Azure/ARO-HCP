// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateRepairOutput(t *testing.T) {
	head := "1111111111111111111111111111111111111111"
	base := "2222222222222222222222222222222222222222"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("patch")))

	tests := []struct {
		name    string
		items   string
		wantErr string
	}{
		{
			name:  "valid head repair",
			items: fmt.Sprintf(`[{"type":"repair_owned_pr","pull_request_number":"42","expected_head_sha":%q,"patch_sha256":%q}]`, head, digest),
		},
		{
			name:  "valid base rebuild",
			items: fmt.Sprintf(`[{"type":"repair_owned_pr","pull_request_number":"42","expected_head_sha":%q,"expected_base_sha":%q,"patch_sha256":%q}]`, head, base, digest),
		},
		{
			name:  "unrelated items are ignored",
			items: fmt.Sprintf(`[{"type":"noop"},{"type":"repair_owned_pr","pull_request_number":"42","expected_head_sha":%q,"patch_sha256":%q}]`, head, digest),
		},
		{
			name:    "no repair requested",
			items:   `[{"type":"noop"}]`,
			wantErr: "no repair requested",
		},
		{
			name:    "two repairs are rejected",
			items:   fmt.Sprintf(`[{"type":"repair_owned_pr","pull_request_number":"41","expected_head_sha":%q,"patch_sha256":%q},{"type":"repair_owned_pr","pull_request_number":"42","expected_head_sha":%q,"patch_sha256":%q}]`, head, digest, head, digest),
			wantErr: "one valid PR",
		},
		{
			name:    "bad PR number",
			items:   fmt.Sprintf(`[{"type":"repair_owned_pr","pull_request_number":"zero","expected_head_sha":%q,"patch_sha256":%q}]`, head, digest),
			wantErr: "pull_request_number",
		},
		{
			name:    "bad head SHA",
			items:   fmt.Sprintf(`[{"type":"repair_owned_pr","pull_request_number":"42","expected_head_sha":"deadbeef","patch_sha256":%q}]`, digest),
			wantErr: "expected_head_sha",
		},
		{
			name:    "bad digest",
			items:   fmt.Sprintf(`[{"type":"repair_owned_pr","pull_request_number":"42","expected_head_sha":%q,"patch_sha256":"zz"}]`, head),
			wantErr: "patch_sha256",
		},
		{
			name:    "conflicting reconciliation",
			items:   fmt.Sprintf(`[{"type":"repair_owned_pr","pull_request_number":"42","expected_head_sha":%q,"patch_sha256":%q},{"type":"reconcile_owned_pr","pull_request_number":"42"}]`, head, digest),
			wantErr: "one valid PR",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "output.json")
			if err := os.WriteFile(path, []byte(`{"items":`+test.items+`}`), 0600); err != nil {
				t.Fatal(err)
			}
			item, gotDigest, err := validateRepairOutput(path)
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("validateRepairOutput: %v", err)
				}
				if item.Number != 42 || item.ExpectedHeadSHA != head || gotDigest != digest {
					t.Errorf("decoded item = %+v digest %s", item, gotDigest)
				}
				return
			}
			if err == nil || !contains(err.Error(), test.wantErr) {
				t.Fatalf("want error containing %q, got %v", test.wantErr, err)
			}
		})
	}
}

func TestValidateRepairPatch(t *testing.T) {
	content := "diff --git a/one b/one\n"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))

	tests := []struct {
		name    string
		content string
		digest  string
		wantErr string
	}{
		{name: "valid patch", content: content, digest: digest},
		{name: "wrong digest", content: content, digest: fmt.Sprintf("%x", sha256.Sum256([]byte("other"))), wantErr: "digest"},
		{name: "NUL bytes", content: "a\x00b", digest: fmt.Sprintf("%x", sha256.Sum256([]byte("a\x00b"))), wantErr: "NUL"},
		{name: "binary patch header", content: "GIT binary patch\nliteral 0\n", digest: fmt.Sprintf("%x", sha256.Sum256([]byte("GIT binary patch\nliteral 0\n"))), wantErr: "binary"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "aw-owned-pr-repair.patch")
			if err := os.WriteFile(path, []byte(test.content), 0600); err != nil {
				t.Fatal(err)
			}
			err := validateRepairPatch(path, test.digest)
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("validateRepairPatch: %v", err)
				}
				return
			}
			if err == nil || !contains(err.Error(), test.wantErr) {
				t.Fatalf("want error containing %q, got %v", test.wantErr, err)
			}
		})
	}

	t.Run("empty file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "aw-owned-pr-repair.patch")
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := validateRepairPatch(path, digest); err == nil || !contains(err.Error(), "nonempty") {
			t.Fatalf("want nonempty error, got %v", err)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "real")
		if err := os.WriteFile(target, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "aw-owned-pr-repair.patch")); err != nil {
			t.Fatal(err)
		}
		if err := validateRepairPatch(filepath.Join(dir, "aw-owned-pr-repair.patch"), digest); err == nil || !contains(err.Error(), "regular") {
			t.Fatalf("want regular error, got %v", err)
		}
	})
}

// contains reports whether the error text includes the substring.
func contains(text, sub string) bool {
	return strings.Contains(text, sub)
}
