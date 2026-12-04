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

package azsdk

import (
	"path"
	"runtime"
	"strings"
)

const (
	repositoryModulePrefix = "github.com/Azure/ARO-HCP/"

	// maxSourceFrames bounds stack inspection. Throttled attempts are rare,
	// but the work still happens on a request path.
	maxSourceFrames = 64
)

// callSite is the business-code location that issued a throttled request.
type callSite struct {
	File string
	Line int
}

// infrastructurePackages never explain which workload issued a request, so a
// frame inside one is skipped in favour of its caller.
var infrastructurePackages = []string{
	repositoryModulePrefix + "internal/azsdk",
	repositoryModulePrefix + "internal/controllerutils",
	repositoryModulePrefix + "backend/pkg/utils/controllerutils",
}

// callingSource walks the stack for the nearest repository frame that is not
// SDK, logging, or generic controller plumbing. Reconciliation code reaches
// ARM through shared clients, so the immediate caller is usually the SDK.
//
// Callers resumed outside their originating goroutine, such as long-running
// operation polling, can no longer see the code that started the work. The
// current call site is reported instead of inventing an origin.
func callingSource() (callSite, bool) {
	programCounters := make([]uintptr, maxSourceFrames)
	// Skip runtime.Callers and this function.
	count := runtime.Callers(2, programCounters)
	if count == 0 {
		return callSite{}, false
	}
	return selectCallSite(runtime.CallersFrames(programCounters[:count]).Next)
}

// frameSource yields stack frames, reporting whether more may follow. It
// matches runtime.Frames.Next so selection can be tested without a real stack.
type frameSource func() (runtime.Frame, bool)

// selectCallSite prefers a reconciliation frame and otherwise reports the
// outermost repository frame it saw.
func selectCallSite(nextFrame frameSource) (callSite, bool) {
	var fallback callSite

	for {
		frame, more := nextFrame()
		if !isInfrastructureFrame(frame.Function) {
			if pkg, ok := strings.CutPrefix(frame.Function, repositoryModulePrefix); ok {
				// Use the import path rather than the absolute worktree/build path.
				pkg, _, _ = strings.Cut(pkg, ".")
				file := path.Join(pkg, path.Base(frame.File))
				// External tests have a synthetic _test package path.
				if strings.HasSuffix(frame.File, "_test.go") {
					file = path.Join(strings.TrimSuffix(pkg, "_test"), path.Base(frame.File))
				}
				site := callSite{File: file, Line: frame.Line}
				if strings.Contains(file, "/controllers/") || strings.Contains(file, "/handlers/") || strings.Contains(file, "/controller/") {
					return site, true
				}
				if fallback.File == "" {
					fallback = site
				}
			}
		}
		if !more {
			break
		}
	}

	return fallback, fallback.File != ""
}

func isInfrastructureFrame(function string) bool {
	for _, pkg := range infrastructurePackages {
		if strings.HasPrefix(function, pkg+".") || strings.HasPrefix(function, pkg+"/") {
			return true
		}
	}
	return false
}
