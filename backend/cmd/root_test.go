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

package cmd

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	internalazure "github.com/Azure/ARO-HCP/internal/azure"
)

// validBaseFlags returns a BackendRootCmdFlags satisfying every requirement of validate()
// that is unrelated to the mock identity / ARM Permissions Manager identity flags under test.
func validBaseFlags() BackendRootCmdFlags {
	return BackendRootCmdFlags{
		AzureLocation:                           "westus3",
		ClustersServiceURL:                      "http://localhost:8000",
		CosmosAccountResourceID:                 "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.DocumentDB/databaseAccounts/db",
		K8sNamespace:                            "ns",
		MaestroSourceEnvironmentIdentifier:      "dev",
		AzureClusterScopedIdentitiesRoleSetName: string(internalazure.RoleDefinitionConfigSetNameDev),
		BackupScheduleCadence:                   "testing",
		BackupScheduleState:                     "Disabled",
		OrphanedMRGCleanupRunningMode:           "dry-run",
	}
}

func withManagedMockFlags(f BackendRootCmdFlags) BackendRootCmdFlags {
	f.InsecureIgnoreUserAzureManagedIdentitiesThatNeedManagedIdentitiesDataplaneAvailableAndUseMock = true
	f.InsecureAzureManagedIdentityMockCertificateBundlePath = "/secrets/mi-mock-cert-bundle"
	f.InsecureAzureManagedIdentityMockTenantID = "tenant-id"
	f.InsecureAzureARMPermissionsManagerIdentityCertificateBundlePath = "/secrets/arm-helper-cert-bundle"
	f.InsecureAzureARMPermissionsManagerIdentityClientID = "arm-helper-client-id"
	f.InsecureAzureARMPermissionsManagerIdentityTenantID = "tenant-id"
	f.InsecureAzureMockFirstPartyApplicationPrincipalID = "mock-fpa-principal-id"
	return f
}

func TestValidateMockIdentityClientAndPrincipalID(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(f *BackendRootCmdFlags)
		wantErr string
	}{
		{
			name: "raw values only is valid",
			mutate: func(f *BackendRootCmdFlags) {
				f.InsecureAzureManagedIdentityMockClientID = "client-id"
				f.InsecureAzureManagedIdentityMockServicePrincipalID = "principal-id"
			},
		},
		{
			name: "path values only is valid",
			mutate: func(f *BackendRootCmdFlags) {
				f.InsecureAzureManagedIdentityMockClientIDPath = "/secrets/miMockClientId"
				f.InsecureAzureManagedIdentityMockServicePrincipalIDPath = "/secrets/miMockPrincipalId"
			},
		},
		{
			name:    "neither client id nor client id path is set",
			mutate:  func(f *BackendRootCmdFlags) { f.InsecureAzureManagedIdentityMockServicePrincipalID = "principal-id" },
			wantErr: "one of --insecure-azure-managed-identity-mock-client-id or --insecure-azure-managed-identity-mock-client-id-path must be set",
		},
		{
			name: "both client id and client id path are set",
			mutate: func(f *BackendRootCmdFlags) {
				f.InsecureAzureManagedIdentityMockClientID = "client-id"
				f.InsecureAzureManagedIdentityMockClientIDPath = "/secrets/miMockClientId"
				f.InsecureAzureManagedIdentityMockServicePrincipalID = "principal-id"
			},
			wantErr: "--insecure-azure-managed-identity-mock-client-id and --insecure-azure-managed-identity-mock-client-id-path are mutually exclusive",
		},
		{
			name:    "neither principal id nor principal id path is set",
			mutate:  func(f *BackendRootCmdFlags) { f.InsecureAzureManagedIdentityMockClientID = "client-id" },
			wantErr: "one of --insecure-azure-managed-identity-mock-principal-id or --insecure-azure-managed-identity-mock-principal-id-path must be set",
		},
		{
			name: "both principal id and principal id path are set",
			mutate: func(f *BackendRootCmdFlags) {
				f.InsecureAzureManagedIdentityMockClientID = "client-id"
				f.InsecureAzureManagedIdentityMockServicePrincipalID = "principal-id"
				f.InsecureAzureManagedIdentityMockServicePrincipalIDPath = "/secrets/miMockPrincipalId"
			},
			wantErr: "--insecure-azure-managed-identity-mock-principal-id and --insecure-azure-managed-identity-mock-principal-id-path are mutually exclusive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := withManagedMockFlags(validBaseFlags())
			tt.mutate(&f)

			err := f.validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tt.wantErr, err)
			}
		})
	}
}

func TestValidateMockIdentityNotManagedRejectsPathFlags(t *testing.T) {
	f := validBaseFlags()
	f.InsecureAzureManagedIdentityMockClientIDPath = "/secrets/miMockClientId"

	err := f.validate()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !contains(err.Error(), "--insecure-azure-managed-identity-mock-client-id-path must not be set") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResolveInsecureManagedIdentityMockIDsFromFiles(t *testing.T) {
	dir := t.TempDir()
	clientIDPath := filepath.Join(dir, "clientId")
	principalIDPath := filepath.Join(dir, "principalId")
	writeFile(t, clientIDPath, "  client-id-value\n")
	writeFile(t, principalIDPath, "principal-id-value\n")

	f := &BackendRootCmdFlags{
		InsecureAzureManagedIdentityMockClientIDPath:           clientIDPath,
		InsecureAzureManagedIdentityMockServicePrincipalIDPath: principalIDPath,
	}

	if err := f.resolveInsecureManagedIdentityMockIDsFromFiles(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if f.InsecureAzureManagedIdentityMockClientID != "client-id-value" {
		t.Fatalf("expected trimmed client id, got %q", f.InsecureAzureManagedIdentityMockClientID)
	}
	if f.InsecureAzureManagedIdentityMockServicePrincipalID != "principal-id-value" {
		t.Fatalf("expected trimmed principal id, got %q", f.InsecureAzureManagedIdentityMockServicePrincipalID)
	}
}

func TestResolveInsecureManagedIdentityMockIDsFromFilesNoop(t *testing.T) {
	f := &BackendRootCmdFlags{
		InsecureAzureManagedIdentityMockClientID:           "already-set",
		InsecureAzureManagedIdentityMockServicePrincipalID: "already-set",
	}
	if err := f.resolveInsecureManagedIdentityMockIDsFromFiles(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if f.InsecureAzureManagedIdentityMockClientID != "already-set" {
		t.Fatalf("expected raw value to be left untouched, got %q", f.InsecureAzureManagedIdentityMockClientID)
	}
}

func TestResolveInsecureManagedIdentityMockIDsFromFilesMissingFile(t *testing.T) {
	f := &BackendRootCmdFlags{
		InsecureAzureManagedIdentityMockClientIDPath: filepath.Join(t.TempDir(), "does-not-exist"),
	}
	if err := f.resolveInsecureManagedIdentityMockIDsFromFiles(); err == nil {
		t.Fatal("expected error for missing file, got nil")
	}
}

func TestResolveInsecureManagedIdentityMockIDsFromFilesEmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "empty")
	writeFile(t, path, "   \n")

	f := &BackendRootCmdFlags{
		InsecureAzureManagedIdentityMockClientIDPath: path,
	}
	if err := f.resolveInsecureManagedIdentityMockIDsFromFiles(); err == nil {
		t.Fatal("expected error for empty file, got nil")
	}
}

func TestValidateCosmosAccountResourceID(t *testing.T) {
	for _, value := range []string{"", "not-an-arm-id", "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.DocumentDB/databaseAccounts/db/sqlDatabases/db"} {
		flags := validBaseFlags()
		flags.CosmosAccountResourceID = value
		err := flags.validate()
		if err == nil || !strings.Contains(err.Error(), "--cosmos-account-resource-id") {
			t.Fatalf("expected Cosmos resource ID validation failure for %q, got %v", value, err)
		}
	}
}

func writeFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}
}

func contains(s, substr string) bool {
	return strings.Contains(s, substr)
}

func TestValidateOrphanedMRGMutualExclusion(t *testing.T) {
	f := validBaseFlags()
	f.OrphanedMRGCleanupRunningMode = "dry-run"
	f.OrphanedMRGCleanupTargetSubscriptionAFECFlags = "Microsoft.RedHatOpenShift/INT-APPROVED"
	f.OrphanedMRGCleanupExcludedSubscriptionAFECFlags = []string{"Microsoft.RedHatOpenShift/STAGING-APPROVED"}

	err := f.validate()
	if err == nil {
		t.Fatal("expected error when both target and excluded subscription AFEC flags are set, got nil")
	}
	if !contains(err.Error(), "mutually exclusive") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestExcludedSubscriptionAFECFlagsParseAtCLI(t *testing.T) {
	f := validBaseFlags()
	cmd := &cobra.Command{}
	f.AddFlags(cmd)

	err := cmd.Flags().Set("orphaned-mrg-cleanup-excluded-subscription-afec-flags", "Microsoft.RedHatOpenShift/STAGING-APPROVED,Microsoft.RedHatOpenShift/INT-APPROVED")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}

	want := []string{"Microsoft.RedHatOpenShift/STAGING-APPROVED", "Microsoft.RedHatOpenShift/INT-APPROVED"}
	if !slices.Equal(f.OrphanedMRGCleanupExcludedSubscriptionAFECFlags, want) {
		t.Fatalf("excluded AFEC flags = %v, want %v", f.OrphanedMRGCleanupExcludedSubscriptionAFECFlags, want)
	}
}

func TestValidateOrphanedMRGCleanupRunningMode(t *testing.T) {
	// Valid modes
	for _, mode := range []string{"delete", "dry-run"} {
		f := validBaseFlags()
		f.OrphanedMRGCleanupRunningMode = mode
		err := f.validate()
		if err != nil {
			t.Fatalf("expected no error for mode %q, got %v", mode, err)
		}
	}

	// Invalid mode
	f := validBaseFlags()
	f.OrphanedMRGCleanupRunningMode = "invalid"
	err := f.validate()
	if err == nil {
		t.Fatal("expected error for invalid running mode, got nil")
	}
	if !contains(err.Error(), "must be 'delete' or 'dry-run'") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestManagedResourceGroupOwnershipMarkerFlag(t *testing.T) {
	for _, marker := range []string{"", "pers-usw3alice", " marker ", strings.Repeat("x", 257)} {
		t.Run(marker, func(t *testing.T) {
			flags := validBaseFlags()
			cmd := &cobra.Command{}
			flags.AddFlags(cmd)
			if err := cmd.ParseFlags([]string{"--managed-resource-group-ownership-marker=" + marker}); err != nil {
				t.Fatal(err)
			}
			if flags.ManagedResourceGroupOwnershipMarker != marker {
				t.Fatal("ownership marker was not parsed")
			}
			invalid := strings.TrimSpace(marker) != marker || len(marker) > 256
			if err := flags.validate(); (err != nil) != invalid {
				t.Fatalf("unexpected validation result for marker %q: %v", marker, err)
			}
		})
	}
}
