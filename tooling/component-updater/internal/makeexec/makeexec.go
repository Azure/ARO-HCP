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

// Package makeexec locates and runs GNU Make for the render targets.
package makeexec

import (
	"context"
	"fmt"
	"os/exec"
	"time"
)

// LookPath prefers gmake, so macOS hosts with Homebrew make but without gnubin
// on PATH still get GNU Make rather than the system BSD make.
func LookPath() (string, error) {
	if path, err := exec.LookPath("gmake"); err == nil {
		return path, nil
	}
	path, err := exec.LookPath("make")
	if err != nil {
		return "", fmt.Errorf("make or gmake is required: %w", err)
	}
	return path, nil
}

// waitDelay bounds how long a cancelled make may keep its output pipes open.
const waitDelay = 10 * time.Second

// Command builds a make invocation that a cancelled context stops entirely:
// make runs in its own process group, cancellation kills the whole group so
// recursive makes and render processes stop writing, and output draining is
// bounded.
func Command(ctx context.Context, executable string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, executable, args...)
	command.WaitDelay = waitDelay
	killProcessGroup(command)
	return command
}
