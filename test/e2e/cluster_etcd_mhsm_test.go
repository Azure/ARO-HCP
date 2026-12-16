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

package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
)

func TestMHSMCLIUsesCustomerSubscription(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	cliName := "az"
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> \"$MHSM_TEST_ARGS\"\n" +
		"if [ \"$2\" = show ]; then printf 'Active\\n'; fi\n" +
		"if [ \"$4\" = list ]; then printf '[]\\n'; fi\n"
	if runtime.GOOS == "windows" {
		cliName = "az.cmd"
		script = "@echo off\r\n" +
			"echo %*>>\"%MHSM_TEST_ARGS%\"\r\n" +
			"if \"%~2\"==\"show\" echo Active\r\n" +
			"if \"%~4\"==\"list\" echo []\r\n" +
			"exit /b 0\r\n"
	}

	if err := os.WriteFile(filepath.Join(dir, cliName), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MHSM_TEST_ARGS", argsFile)

	ctx := context.Background()
	const subscriptionID = "customer-subscription"
	status, err := mhsmActivationStatus(ctx, subscriptionID, "customer-rg", "test-hsm")
	if err != nil {
		t.Fatal(err)
	}
	if status != mhsmActivationStatusActive {
		t.Fatalf("activation status = %q, want %q", status, mhsmActivationStatusActive)
	}
	if err := downloadMHSMSecurityDomain(ctx, subscriptionID, "test-hsm", filepath.Join(dir, "security-domain.json"),
		[]string{"cert-0.cer", "cert-1.cer", "cert-2.cer"}, 2); err != nil {
		t.Fatal(err)
	}
	if err := ensureMHSMCryptoUser(ctx, subscriptionID, "test-hsm", "principal-id", "ServicePrincipal", "/keys"); err != nil {
		t.Fatal(err)
	}

	recorded, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	commands := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(recorded), "\r\n", "\n")), "\n")
	wantPrefixes := []string{
		"keyvault show ",
		"keyvault security-domain download ",
		"keyvault role assignment list ",
		"keyvault role assignment create ",
	}
	if len(commands) != len(wantPrefixes) {
		t.Fatalf("got %d commands, want %d: %s", len(commands), len(wantPrefixes), recorded)
	}
	for i, command := range commands {
		if !strings.HasPrefix(command, wantPrefixes[i]) {
			t.Errorf("command %d = %q, want prefix %q", i, command, wantPrefixes[i])
		}
		if !strings.Contains(command, "--subscription "+subscriptionID+" ") {
			t.Errorf("command %d does not select the customer subscription: %s", i, command)
		}
		if !strings.Contains(command, "--hsm-name test-hsm ") {
			t.Errorf("command %d does not select the HSM: %s", i, command)
		}
	}
}

func TestMHSMActivationCLIDeadline(t *testing.T) {
	dir := t.TempDir()
	cliName := "az"
	script := "#!/bin/sh\nwhile :; do :; done\n"
	if runtime.GOOS == "windows" {
		cliName = "az.cmd"
		script = "@echo off\r\n:wait\r\ngoto wait\r\n"
	}
	if err := os.WriteFile(filepath.Join(dir, cliName), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, tc := range []struct {
		name string
		run  func(context.Context) error
	}{
		{
			name: "status",
			run: func(ctx context.Context) error {
				_, err := mhsmActivationStatus(ctx, "customer-subscription", "customer-rg", "test-hsm")
				return err
			},
		},
		{
			name: "download",
			run: func(ctx context.Context) error {
				return downloadMHSMSecurityDomain(ctx, "customer-subscription", "test-hsm",
					filepath.Join(dir, "security-domain.json"), []string{"cert.cer"}, 2)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			start := time.Now()
			if err := tc.run(ctx); err == nil {
				t.Fatal("stalled CLI unexpectedly succeeded")
			}
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("context error = %v, want deadline exceeded", ctx.Err())
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Fatalf("CLI took %s to stop after a 200ms deadline", elapsed)
			}
		})
	}
}

func TestIsRetryableMHSMDeploymentError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "context canceled",
			err:  context.Canceled,
			want: false,
		},
		{
			name: "context deadline exceeded",
			err:  context.DeadlineExceeded,
			want: false,
		},
		{
			name: "authorization failure",
			err:  errors.New("DeploymentFailed: AuthorizationFailed on scope"),
			want: false,
		},
		{
			name: "quota exceeded",
			err:  errors.New("DeploymentFailed: QuotaExceeded for managed HSMs"),
			want: false,
		},
		{
			name: "invalid template",
			err:  errors.New("InvalidTemplate: template schema error"),
			want: false,
		},
		{
			name: "disallowed by policy",
			err:  errors.New("DisallowedByPolicy: policy violation"),
			want: false,
		},
		{
			name: "resource deployment failure (transient AROSLSRE-2988)",
			err:  errors.New("DeploymentFailed: At least one resource deployment operation failed. Detail: Conflict: ResourceDeploymentFailure: The resource write operation failed to complete successfully"),
			want: true,
		},
		{
			name: "conflict error",
			err:  errors.New("status: Conflict, message: failed to provision resource"),
			want: true,
		},
		{
			name: "managedHsmUri output missing",
			err:  errors.New("managedHsmUri was empty in deployment outputs"),
			want: true,
		},
		{
			name: "wrapped managedHsmUri output error (GetOutputValueString nil map)",
			err:  fmt.Errorf("managedHsmUri output error: %w", errors.New("failed to cast deployment outputs to map[string]interface{}, was <nil>")),
			want: true,
		},
		{
			name: "azcore DeploymentFailed error",
			err:  &azcore.ResponseError{ErrorCode: "DeploymentFailed", StatusCode: 400},
			want: true,
		},
		{
			name: "azcore 409 Conflict error",
			err:  &azcore.ResponseError{StatusCode: 409},
			want: true,
		},
		{
			name: "wrapped retryable error",
			err:  fmt.Errorf("failed waiting for deployment: %w", errors.New("ResourceDeploymentFailure")),
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := isRetryableMHSMDeploymentError(tc.err)
			if got != tc.want {
				t.Errorf("isRetryableMHSMDeploymentError() = %v, want %v", got, tc.want)
			}
		})
	}
}
