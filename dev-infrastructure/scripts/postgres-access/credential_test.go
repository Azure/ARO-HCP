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

package main

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
)

// flakyCredential returns errs in order, then a token.
type flakyCredential struct {
	errs  []error
	calls int
}

func (c *flakyCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	c.calls++
	if c.calls <= len(c.errs) {
		return azcore.AccessToken{}, c.errs[c.calls-1]
	}
	return azcore.AccessToken{Token: "token"}, nil
}

func authFailed(statusCode int) error {
	return &azidentity.AuthenticationFailedError{RawResponse: &http.Response{StatusCode: statusCode, Body: http.NoBody}}
}

func TestRetryingCredential(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, test := range []struct {
		name      string
		ctx       context.Context
		delay     time.Duration
		errs      []error
		wantCalls int
		wantToken bool
		wantErrIs error
	}{
		{
			// azidentity does not retry a malformed response with status code 0.
			name:      "status 0 response is retried",
			ctx:       t.Context(),
			delay:     time.Millisecond,
			errs:      []error{authFailed(0), authFailed(0)},
			wantCalls: 3,
			wantToken: true,
		},
		{
			name:      "rejected request is not retried",
			ctx:       t.Context(),
			delay:     time.Millisecond,
			errs:      []error{authFailed(http.StatusBadRequest)},
			wantCalls: 1,
		},
		{
			name:      "the run's deadline stops retrying",
			ctx:       cancelled,
			delay:     time.Hour,
			errs:      []error{authFailed(0)},
			wantCalls: 1,
			wantErrIs: context.Canceled,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			inner := &flakyCredential{errs: test.errs}
			cred := &retryingCredential{credential: inner, interval: test.delay, timeout: time.Minute}
			token, err := cred.GetToken(test.ctx, policy.TokenRequestOptions{Scopes: []string{ossrdbmsScope}})
			if test.wantToken {
				if err != nil || token.Token != "token" {
					t.Fatalf("GetToken() = %q, %v, want a token", token.Token, err)
				}
			} else if err == nil {
				t.Fatalf("GetToken() succeeded, want an error")
			}
			if test.wantErrIs != nil && !errors.Is(err, test.wantErrIs) {
				t.Errorf("GetToken() error = %v, want %v", err, test.wantErrIs)
			}
			if inner.calls != test.wantCalls {
				t.Errorf("GetToken() made %d attempts, want %d", inner.calls, test.wantCalls)
			}
		})
	}
}
