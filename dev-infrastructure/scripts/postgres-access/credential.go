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
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
)

// retryingCredential retries token requests that the token endpoint answers with a transient status.
//
// The endpoint can fail transiently, including with a malformed response that has status code 0, which
// azidentity does not retry. Without this wrapper a single such response fails the run.
type retryingCredential struct {
	credential azcore.TokenCredential
	// interval is the wait between attempts, and timeout bounds how long to keep retrying.
	interval, timeout time.Duration
}

// newRetryingCredential retries every 30 seconds for up to 10 minutes. The run's deadline still applies.
func newRetryingCredential(credential azcore.TokenCredential) *retryingCredential {
	return &retryingCredential{credential: credential, interval: 30 * time.Second, timeout: 10 * time.Minute}
}

func (c *retryingCredential) GetToken(ctx context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
	var token azcore.AccessToken
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, c.interval, c.timeout, true, func(ctx context.Context) (bool, error) {
		var err error
		token, err = c.credential.GetToken(ctx, options)
		switch {
		case err == nil:
			return true, nil
		case !isTransientTokenError(err):
			return false, err
		}
		lastErr = err
		slog.Info("token request failed with a transient error, retrying",
			"scopes", strings.Join(options.Scopes, " "), "interval", c.interval.String(), "error", err.Error())
		return false, nil
	})
	if err != nil && lastErr != nil && wait.Interrupted(err) {
		return token, fmt.Errorf("%w (stopped retrying: %w)", lastErr, err)
	}
	return token, err
}

// isTransientTokenError reports whether the token endpoint answered with a status worth retrying: 0, 404,
// 408, 410, 429 or 5xx. Failures without a response, such as a dropped connection, are left to azidentity,
// which already retries them.
func isTransientTokenError(err error) bool {
	var authErr *azidentity.AuthenticationFailedError
	if !errors.As(err, &authErr) || authErr.RawResponse == nil {
		return false
	}
	switch code := authErr.RawResponse.StatusCode; code {
	case 0, http.StatusNotFound, http.StatusRequestTimeout, http.StatusGone, http.StatusTooManyRequests:
		return true
	default:
		return code >= http.StatusInternalServerError
	}
}
