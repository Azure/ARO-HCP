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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestVerifyConsoleReachableUntil(t *testing.T) {
	const timeout = 5 * time.Second

	t.Run("operation finishes during a successful probe", func(t *testing.T) {
		done := make(chan struct{})
		console := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(done)
			w.WriteHeader(http.StatusFound)
		}))
		defer console.Close()

		err := VerifyConsoleReachableUntil(console.URL, done, timeout).Verify(t.Context(), nil)
		require.NoError(t, err)
	})

	t.Run("an outage after a successful probe fails immediately", func(t *testing.T) {
		var probes atomic.Int32
		console := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if probes.Add(1) == 2 {
				panic(http.ErrAbortHandler) // Drop only the second connection.
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer console.Close()

		monitor := verifyConsoleReachableUntil{url: console.URL, done: make(chan struct{}), timeout: timeout, interval: time.Millisecond}
		err := monitor.Verify(t.Context(), nil)
		require.ErrorContains(t, err, console.URL)
		require.ErrorContains(t, err, "unreachable")
		require.NotErrorIs(t, err, context.DeadlineExceeded)
		require.EqualValues(t, 2, probes.Load())
	})

	t.Run("completed operation needs no further probe", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		err := VerifyConsoleReachableUntil("", done, timeout).Verify(t.Context(), nil)
		require.NoError(t, err)
	})
}
