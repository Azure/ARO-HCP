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

//go:build unix

package makeexec

import (
	"context"
	"testing"
	"time"
)

// TestCommandCancelStopsTheProcessTree pins that cancelling stops children too:
// a background child holding the output pipe must not keep the call waiting.
func TestCommandCancelStopsTheProcessTree(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _ = Command(ctx, "sh", "-c", "sleep 60 & wait").CombinedOutput()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("cancelled command returned after %v, want the process tree killed promptly", elapsed)
	}
}
