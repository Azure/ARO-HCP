// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"testing"
)

// repairTestVendorPrefixes lists the two generated trees this repository vendors into.
var repairTestVendorPrefixes = []string{"vendor/", "image-sync/oc-mirror/acrauth/vendor/"}

// TestCheckRepairStaged covers the staged-index gates for head repairs and base rebuilds.
func TestCheckRepairStaged(t *testing.T) {
	tests := []struct {
		name    string
		summary string
		changed []string
		rebuild bool
		wantErr string
	}{
		{
			name:    "head_repair_modification_only",
			summary: "",
			changed: []string{"go.mod", "go.sum", "vendor/go.opentelemetry.io/otel/README.md"},
		},
		{
			name:    "head_repair_rejects_created_file",
			summary: " create mode 100644 vendor/new/README.md\n",
			changed: []string{"vendor/new/README.md"},
			wantErr: "repair cannot create, delete, rename, or change modes of files",
		},
		{
			name:    "rebuild_allows_vendor_create_and_delete",
			summary: " create mode 100644 vendor/otel/README.md\n delete mode 100644 vendor/old/README.md\n",
			changed: []string{"go.mod", "vendor/otel/README.md"},
			rebuild: true,
		},
		{
			name:    "rebuild_rejects_nonvendor_create",
			summary: " create mode 100644 docs/new.md\n",
			changed: []string{"go.mod", "docs/new.md"},
			rebuild: true,
			wantErr: "rebuild may only add or remove files inside the vendor trees",
		},
		{
			name:    "rebuild_requires_declaration",
			summary: " create mode 100644 vendor/otel/README.md\n",
			changed: []string{"vendor/otel/README.md"},
			rebuild: true,
			wantErr: "rebuilt PR must retain a dependency manifest update",
		},
		{
			name:    "rebuild_lockfile_only_is_not_a_declaration",
			summary: " create mode 100644 vendor/otel/README.md\n",
			changed: []string{"go.sum"},
			rebuild: true,
			wantErr: "rebuilt PR must retain a dependency manifest update",
		},
		{
			name:    "rebuild_go_mod_satisfies_declaration",
			summary: " create mode 100644 vendor/otel/README.md\n",
			changed: []string{"go.mod", "go.sum", "vendor/otel/README.md"},
			rebuild: true,
		},
		{
			name:    "rebuild_package_json_satisfies_declaration",
			summary: " create mode 100644 vendor/otel/README.md\n",
			changed: []string{"package.json", "package-lock.json", "vendor/otel/README.md"},
			rebuild: true,
		},
		{
			name:    "empty_change_set",
			summary: "",
			changed: nil,
			wantErr: "repair patch has no changes",
		},
		{
			name:    "protected_github_path",
			summary: "",
			changed: []string{"go.mod", ".github/workflows/evil.yml"},
			wantErr: "protected path: .github/workflows/evil.yml",
		},
		{
			name:    "protected_nested_github_path",
			summary: "",
			changed: []string{"go.mod", "cmd/x/.github/CODEOWNERS"},
			wantErr: "protected path: cmd/x/.github/CODEOWNERS",
		},
		{
			name:    "unexpected_path",
			summary: "",
			changed: []string{"go.mod", "docs/readme.md"},
			wantErr: "unexpected repair path: docs/readme.md",
		},
		{
			name:    "go_source_allowed",
			summary: "",
			changed: []string{"internal/pkg/foo.go"},
		},
		{
			name:    "npm_lockfiles_allowed",
			summary: "",
			changed: []string{"package.json", "package-lock.json"},
		},
		{
			name:    "acrauth_vendor_allowed",
			summary: "",
			changed: []string{"image-sync/oc-mirror/acrauth/vendor/x/mod.go"},
		},
		{
			name:    "typespec_metadata_requires_package_json",
			summary: "",
			changed: []string{"go.mod", "api/Makefile"},
			wantErr: "TypeSpec tooling/generated metadata requires an api/package.json update",
		},
		{
			name:    "typespec_metadata_with_package_json",
			summary: "",
			changed: []string{"go.mod", "api/Makefile", "api/package.json"},
		},
		{
			name:    "typespec_test_metadata_with_package_json",
			summary: "",
			changed: []string{"go.mod", "test/sdk/2025-01-01/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp/testdata/_metadata.json", "api/package.json"},
		},
		{
			name:    "go_work_allowed_only_at_root",
			summary: "",
			changed: []string{"go.work", "go.work.sum"},
		},
		{
			name:    "nested_go_work_rejected",
			summary: "",
			changed: []string{"go.mod", "docs/go.work"},
			wantErr: "unexpected repair path: docs/go.work",
		},
		{
			name:    "manifest_with_space_in_directory",
			summary: "",
			changed: []string{"go.mod", "dir with space/go.sum"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := CheckRepairStaged(test.summary, test.changed, test.rebuild, repairTestVendorPrefixes)
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", test.wantErr)
			}
			if !contains(err.Error(), test.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), test.wantErr)
			}
		})
	}
}

// TestRepairNeedsVendorVerify covers the vendor verification trigger.
func TestRepairNeedsVendorVerify(t *testing.T) {
	tests := []struct {
		name    string
		changed []string
		want    bool
	}{
		{"go_mod", []string{"go.mod"}, true},
		{"nested_go_sum", []string{"tooling/depctl/go.sum"}, true},
		{"vendor_tree", []string{"vendor/foo/README.md"}, true},
		{"acrauth_vendor", []string{"image-sync/oc-mirror/acrauth/vendor/x/mod.go"}, true},
		{"go_source_only", []string{"internal/pkg/foo.go"}, false},
		{"npm_only", []string{"package.json", "package-lock.json"}, false},
		{"order_reversed_still_true", []string{"internal/pkg/foo.go", "tooling/depctl/go.mod"}, true},
		{"order_reversed_false", []string{"package.json", "internal/pkg/foo.go"}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := RepairNeedsVendorVerify(test.changed, repairTestVendorPrefixes); got != test.want {
				t.Fatalf("RepairNeedsVendorVerify(%v) = %v, want %v", test.changed, got, test.want)
			}
		})
	}
}
