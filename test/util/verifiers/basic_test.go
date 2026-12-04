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

package verifiers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

type fakeVerifier struct {
	name string
	err  error
	run  func(ctx context.Context) error
}

func (f fakeVerifier) Name() string { return f.name }

func (f fakeVerifier) Verify(ctx context.Context, _ *rest.Config) error {
	if f.run != nil {
		return f.run(ctx)
	}
	return f.err
}

func TestVerifyAll(t *testing.T) {
	errFirst := errors.New("first failure")
	errSecond := errors.New("second failure")

	tests := []struct {
		name           string
		verifiers      []HostedClusterVerifier
		wantErrIs      []error
		wantSubstrings []string
	}{
		{
			name: "no verifiers",
		},
		{
			name: "all verifiers pass",
			verifiers: []HostedClusterVerifier{
				fakeVerifier{name: "VerifyFirst"},
				fakeVerifier{name: "VerifySecond"},
			},
		},
		{
			name: "single failure names the verifier",
			verifiers: []HostedClusterVerifier{
				fakeVerifier{name: "VerifyNodesReady", err: errors.New("node is not ready")},
			},
			wantSubstrings: []string{"VerifyNodesReady failed: node is not ready"},
		},
		{
			name: "every failure is joined",
			verifiers: []HostedClusterVerifier{
				fakeVerifier{name: "VerifyNodeCount", err: errFirst},
				fakeVerifier{name: "VerifyNodesReady", err: errSecond},
			},
			wantErrIs: []error{errFirst, errSecond},
			wantSubstrings: []string{
				"VerifyNodeCount failed",
				"VerifyNodesReady failed",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := VerifyAll(context.Background(), &rest.Config{}, tt.verifiers...)
			if len(tt.wantErrIs) == 0 && len(tt.wantSubstrings) == 0 {
				if err != nil {
					t.Fatalf("VerifyAll() returned unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("VerifyAll() returned no error, want a failure")
			}
			for _, want := range tt.wantErrIs {
				if !errors.Is(err, want) {
					t.Errorf("VerifyAll() error does not wrap %v: %v", want, err)
				}
			}
			for _, want := range tt.wantSubstrings {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("VerifyAll() error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestVerifyAllPassesContextToVerifiers(t *testing.T) {
	type contextKey string
	const key contextKey = "test-key"

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key, "expected-value"))
	cancel()

	verifier := fakeVerifier{
		name: "VerifyContext",
		run: func(ctx context.Context) error {
			if got := ctx.Value(key); got != "expected-value" {
				return fmt.Errorf("verifier received context value %v, want %q", got, "expected-value")
			}
			return ctx.Err()
		},
	}

	err := VerifyAll(ctx, nil, verifier)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyAll() error = %v, want it to wrap context.Canceled", err)
	}
	if !strings.Contains(err.Error(), "VerifyContext failed") {
		t.Errorf("VerifyAll() error %q does not name the failing verifier", err)
	}
}

func TestVerifyAllRunsVerifiersConcurrently(t *testing.T) {
	const verifierCount = 2
	arrivals := make(chan string, verifierCount)

	verifier := func(name string) HostedClusterVerifier {
		return fakeVerifier{
			name: name,
			run: func(ctx context.Context) error {
				arrivals <- name
				select {
				case <-arrivals:
					return nil
				case <-time.After(5 * time.Second):
					return fmt.Errorf("%s did not observe another verifier running at the same time", name)
				}
			},
		}
	}

	if err := VerifyAll(context.Background(), nil, verifier("VerifyFirst"), verifier("VerifySecond")); err != nil {
		t.Fatalf("VerifyAll() error = %v, want the verifiers to run concurrently", err)
	}
}

func TestHCPClusterVerifiers(t *testing.T) {
	standardNames := make([]string, len(standardVerifiers))
	for i, verifier := range standardVerifiers {
		standardNames[i] = verifier.Name()
	}

	additional := fakeVerifier{name: "VerifyAdditional"}
	got := hcpClusterVerifiers(additional)

	if len(got) != len(standardVerifiers)+1 {
		t.Fatalf("hcpClusterVerifiers() returned %d verifiers, want %d", len(got), len(standardVerifiers)+1)
	}
	for i, wantName := range standardNames {
		if got[i].Name() != wantName {
			t.Errorf("hcpClusterVerifiers()[%d] = %q, want standard verifier %q", i, got[i].Name(), wantName)
		}
	}
	if got[len(got)-1].Name() != additional.Name() {
		t.Errorf("hcpClusterVerifiers() last verifier = %q, want %q", got[len(got)-1].Name(), additional.Name())
	}

	// Repeated calls with more verifiers must not extend the package defaults.
	_ = hcpClusterVerifiers(additional, additional)
	if len(standardVerifiers) != len(standardNames) {
		t.Fatalf("standardVerifiers has %d entries after calling hcpClusterVerifiers, want %d", len(standardVerifiers), len(standardNames))
	}
	for i, wantName := range standardNames {
		if standardVerifiers[i].Name() != wantName {
			t.Errorf("standardVerifiers[%d] = %q after calling hcpClusterVerifiers, want %q", i, standardVerifiers[i].Name(), wantName)
		}
	}
}
