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

// Package makeexec locates GNU Make for the render targets.
package makeexec

import (
	"fmt"
	"os/exec"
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
