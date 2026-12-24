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

package publish

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBuildTokenSourceDryRunNeverAuthenticates covers the dry-run guard: no
// credential is read and no authentication is attempted.
func TestBuildTokenSourceDryRunNeverAuthenticates(t *testing.T) {
	source, err := BuildTokenSource(true, "", "", "", "Azure/ARO-HCP")
	if err != nil {
		t.Fatalf("BuildTokenSource() error = %v", err)
	}
	if source == nil {
		t.Fatal("BuildTokenSource() returned a nil source")
	}
	_, err = source(context.Background())
	if err == nil {
		t.Fatal("dry-run source authenticated, want an error")
	}
	if !strings.Contains(err.Error(), "a dry run never authenticates") {
		t.Errorf("dry-run source error = %v, want the never-authenticates guard", err)
	}
}

// TestBuildTokenSourceDryRunIgnoresCredentialFlags covers a dry run that was
// given credential flags: the files are never read, so missing paths cannot
// fail the preparation.
func TestBuildTokenSourceDryRunIgnoresCredentialFlags(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	source, err := BuildTokenSource(true, missing, missing, missing, "Azure/ARO-HCP")
	if err != nil {
		t.Fatalf("BuildTokenSource() error = %v, err; a dry run must not read the credential files", err)
	}
	_, err = source(context.Background())
	if err == nil || !strings.Contains(err.Error(), "a dry run never authenticates") {
		t.Errorf("source() error = %v, want the never-authenticates guard", err)
	}
}

// TestBuildTokenSourceTokenFile covers the static token file branch.
func TestBuildTokenSourceTokenFile(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("  static-token \n"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	source, err := BuildTokenSource(false, tokenPath, "", "", "Azure/ARO-HCP")
	if err != nil {
		t.Fatalf("BuildTokenSource() error = %v", err)
	}
	token, err := source(context.Background())
	if err != nil {
		t.Fatalf("source() error = %v", err)
	}
	if token != "static-token" {
		t.Errorf("source() = %q, want the trimmed file contents", token)
	}
}

// TestBuildTokenSourceRejectsEmptyTokenFile covers an empty credential file.
func TestBuildTokenSourceRejectsEmptyTokenFile(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("   \n"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	_, err := BuildTokenSource(false, tokenPath, "", "", "Azure/ARO-HCP")
	if err == nil {
		t.Fatal("BuildTokenSource() accepted an empty token file, want an error")
	}
	if !strings.Contains(err.Error(), "empty") {
		t.Errorf("BuildTokenSource() error = %v, want an empty-token rejection", err)
	}
}
