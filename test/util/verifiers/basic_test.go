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
	"slices"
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
		{
			name: "a panic fails its verifier and not the process",
			verifiers: []HostedClusterVerifier{
				fakeVerifier{name: "VerifyPanic", run: func(context.Context) error { panic("boom") }},
				fakeVerifier{name: "VerifyHealthy"},
			},
			wantSubstrings: []string{
				"VerifyPanic failed: panic: boom",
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
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})

	first := fakeVerifier{
		name: "VerifyFirst",
		run: func(context.Context) error {
			close(firstStarted)
			select {
			case <-secondStarted:
				return nil
			case <-time.After(5 * time.Second):
				return errors.New("VerifySecond did not start while VerifyFirst was running")
			}
		},
	}
	second := fakeVerifier{
		name: "VerifySecond",
		run: func(context.Context) error {
			close(secondStarted)
			select {
			case <-firstStarted:
				return nil
			case <-time.After(5 * time.Second):
				return errors.New("VerifyFirst did not start while VerifySecond was running")
			}
		},
	}

	if err := VerifyAll(context.Background(), nil, first, second); err != nil {
		t.Fatalf("VerifyAll() error = %v, want both verifiers to run at the same time", err)
	}
}

func TestHCPClusterVerifiers(t *testing.T) {
	wantNames := []string{
		"VerifyBasicAccess",
		"VerifyAllAPIServicesAvailable",
		"VerifyAdditional",
	}

	got := hcpClusterVerifiers(fakeVerifier{name: "VerifyAdditional"})
	gotNames := make([]string, len(got))
	for i, verifier := range got {
		gotNames[i] = verifier.Name()
	}

	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("hcpClusterVerifiers() = %v, want %v", gotNames, wantNames)
	}
}

func TestHCPClusterVerifiersDoesNotExtendDefaultsInPlace(t *testing.T) {
	originalDefaults := standardVerifiers
	t.Cleanup(func() { standardVerifiers = originalDefaults })

	// Spare capacity makes an in-place append reuse the defaults' backing array.
	standardVerifiers = make([]HostedClusterVerifier, 2, 4)
	standardVerifiers[0] = fakeVerifier{name: "VerifyDefaultFirst"}
	standardVerifiers[1] = fakeVerifier{name: "VerifyDefaultSecond"}

	first := hcpClusterVerifiers(fakeVerifier{name: "VerifyFirst"})
	_ = hcpClusterVerifiers(fakeVerifier{name: "VerifySecond"}, fakeVerifier{name: "VerifyThird"})

	if first[2].Name() != "VerifyFirst" {
		t.Fatalf("a later call overwrote the first result with %q", first[2].Name())
	}
	if len(standardVerifiers) != 2 {
		t.Fatalf("standardVerifiers has %d entries after calling hcpClusterVerifiers, want 2", len(standardVerifiers))
	}
}
