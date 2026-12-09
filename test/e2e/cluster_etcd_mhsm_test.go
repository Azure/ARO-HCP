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
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
)

const failedMHSMDeploymentBody = `{
	"status": "Failed",
	"error": {
		"code": "DeploymentFailed",
		"details": [{
			"code": "Conflict",
			"message": "{\"status\":\"Failed\",\"error\":{\"code\":\"ResourceDeploymentFailure\",\"message\":\"The resource write operation failed to complete successfully, because it reached terminal provisioning state 'Failed'.\"}}"
		}]
	}
}`

func mhsmDeploymentErrorForTest(body string) error {
	return fmt.Errorf("failed waiting for deployment: %w", azruntime.NewResponseError(&http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}))
}

func TestIsRetryableMHSMDeploymentError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "success"},
		{name: "wrapped terminal provisioning failure from HTTP 200", err: mhsmDeploymentErrorForTest(failedMHSMDeploymentBody), want: true},
		{name: "untyped error", err: errors.New(failedMHSMDeploymentBody)},
		{name: "invalid template", err: mhsmDeploymentErrorForTest(strings.ReplaceAll(failedMHSMDeploymentBody, "DeploymentFailed", "InvalidTemplate"))},
		{name: "authorization failure", err: mhsmDeploymentErrorForTest(strings.ReplaceAll(failedMHSMDeploymentBody, "Conflict", "AuthorizationFailed"))},
		{name: "specific provider error", err: mhsmDeploymentErrorForTest(strings.ReplaceAll(failedMHSMDeploymentBody, "ResourceDeploymentFailure", "QuotaExceeded"))},
		{name: "different terminal state", err: mhsmDeploymentErrorForTest(strings.ReplaceAll(failedMHSMDeploymentBody, "Failed", "Canceled"))},
		{name: "missing details", err: mhsmDeploymentErrorForTest(`{"error":{"code":"DeploymentFailed"}}`)},
		{name: "null detail", err: mhsmDeploymentErrorForTest(`{"error":{"code":"DeploymentFailed","details":[null]}}`)},
		{name: "malformed nested error", err: mhsmDeploymentErrorForTest(`{"error":{"code":"DeploymentFailed","details":[{"code":"Conflict","message":"not JSON"}]}}`)},
		{name: "canceled with retryable error", err: errors.Join(context.Canceled, mhsmDeploymentErrorForTest(failedMHSMDeploymentBody))},
		{name: "deadline with retryable error", err: errors.Join(context.DeadlineExceeded, mhsmDeploymentErrorForTest(failedMHSMDeploymentBody))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryableMHSMDeploymentError(tc.err); got != tc.want {
				t.Fatalf("isRetryableMHSMDeploymentError() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeployMHSMWithRetry(t *testing.T) {
	retryableErr := mhsmDeploymentErrorForTest(failedMHSMDeploymentBody)
	permanentErr := mhsmDeploymentErrorForTest(`{"error":{"code":"AuthorizationFailed"}}`)
	result := &armresources.DeploymentExtended{}
	for _, tc := range []struct {
		name     string
		errors   []error
		wantErr  error
		wantRuns int
	}{
		{name: "first attempt succeeds", errors: []error{nil}, wantRuns: 1},
		{name: "terminal failure then success", errors: []error{retryableErr, nil}, wantRuns: 2},
		{name: "retry exhausted", errors: []error{retryableErr, retryableErr, retryableErr}, wantErr: retryableErr, wantRuns: 3},
		{name: "permanent failure", errors: []error{permanentErr}, wantErr: permanentErr, wantRuns: 1},
		{name: "permanent failure after retry", errors: []error{retryableErr, permanentErr}, wantErr: permanentErr, wantRuns: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var names []string
			got, err := deployMHSMWithRetry(context.Background(), "mhsm-deploy-etcd-mhsm", 0,
				func(ctx context.Context, name string) (*armresources.DeploymentExtended, error) {
					if _, ok := ctx.Deadline(); !ok {
						t.Error("deployment context has no overall deadline")
					}
					names = append(names, name)
					if len(names) > len(tc.errors) {
						t.Fatal("unexpected deployment retry")
					}
					return result, tc.errors[len(names)-1]
				})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("deployment error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && got != result {
				t.Error("deployment did not return the successful attempt's result")
			}
			if tc.wantErr != nil && got != nil {
				t.Error("failed deployment returned a result")
			}
			if len(names) != tc.wantRuns {
				t.Fatalf("deployment attempts = %d, want %d", len(names), tc.wantRuns)
			}
			for i, name := range names {
				want := "mhsm-deploy-etcd-mhsm"
				if i > 0 {
					want = fmt.Sprintf("%s-retry-%d", want, i+1)
				}
				if name != want {
					t.Errorf("deployment name = %q, want %q to preserve previous attempt diagnostics", name, want)
				}
			}
		})
	}
}

func TestDeployMHSMWithRetryCancellation(t *testing.T) {
	for _, cancelDuringDeploy := range []bool{false, true} {
		t.Run(fmt.Sprintf("during-deploy=%t", cancelDuringDeploy), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if !cancelDuringDeploy {
				cancel()
			}
			retryableErr := mhsmDeploymentErrorForTest(failedMHSMDeploymentBody)
			calls := 0
			_, err := deployMHSMWithRetry(ctx, "mhsm-deploy-etcd-mhsm", time.Hour,
				func(context.Context, string) (*armresources.DeploymentExtended, error) {
					calls++
					cancel()
					return nil, retryableErr
				})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("deployment error = %v, want cancellation", err)
			}
			if cancelDuringDeploy {
				if calls != 1 || !errors.Is(err, retryableErr) {
					t.Fatalf("canceled retry lost deployment failure or retried: calls=%d, error=%v", calls, err)
				}
			} else if calls != 0 {
				t.Fatalf("canceled deployment was submitted %d times", calls)
			}
		})
	}
}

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
