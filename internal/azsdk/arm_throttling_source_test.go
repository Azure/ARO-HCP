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
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// Stacks run innermost first: the SDK and this package appear before the
// workload that issued the request.
func syntheticFrames(functions ...string) frameSource {
	index := 0
	return func() (runtime.Frame, bool) {
		if index >= len(functions) {
			return runtime.Frame{}, false
		}
		function := functions[index]
		index++
		file := "/build/src/" + function[:len(function)-len(".Call")] + "/source.go"
		return runtime.Frame{Function: function, File: file, Line: 10 + index}, index < len(functions)
	}
}

const (
	sdkFrame             = "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime.Call"
	policyFrame          = repositoryModulePrefix + "internal/azsdk.Call"
	genericWorkerFrame   = repositoryModulePrefix + "internal/controllerutils.Call"
	backendWorkerFrame   = repositoryModulePrefix + "backend/pkg/utils/controllerutils.Call"
	sharedHelperFrame    = repositoryModulePrefix + "backend/pkg/azure/client.Call"
	reconciliationFrame  = repositoryModulePrefix + "backend/pkg/controllers/cluster/identity.Call"
	adminHandlerFrame    = repositoryModulePrefix + "admin/server/handlers/hcp.Call"
	mgmtAgentFrameSuffix = repositoryModulePrefix + "mgmt-agent/pkg/controller.Call"
)

func TestSelectCallSite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		functions []string
		wantFile  string
		wantFound bool
	}{
		{
			name:      "reconciliation frame wins over shared helper",
			functions: []string{sdkFrame, policyFrame, sharedHelperFrame, reconciliationFrame, genericWorkerFrame},
			wantFile:  "backend/pkg/controllers/cluster/identity/source.go",
			wantFound: true,
		},
		{
			name:      "admin handler counts as business code",
			functions: []string{sdkFrame, policyFrame, adminHandlerFrame},
			wantFile:  "admin/server/handlers/hcp/source.go",
			wantFound: true,
		},
		{
			name:      "singular controller package counts",
			functions: []string{sdkFrame, mgmtAgentFrameSuffix},
			wantFile:  "mgmt-agent/pkg/controller/source.go",
			wantFound: true,
		},
		{
			name:      "shared helper reported when no reconciliation frame exists",
			functions: []string{sdkFrame, policyFrame, sharedHelperFrame, genericWorkerFrame},
			wantFile:  "backend/pkg/azure/client/source.go",
			wantFound: true,
		},
		{
			// Detached polling can lose the originating workload entirely.
			name:      "only infrastructure frames reports nothing",
			functions: []string{sdkFrame, policyFrame, genericWorkerFrame, backendWorkerFrame},
		},
		{
			name: "empty stack reports nothing",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			site, found := selectCallSite(syntheticFrames(tc.functions...))
			require.Equal(t, tc.wantFound, found)
			require.Equal(t, tc.wantFile, site.File)
			if tc.wantFound {
				require.Positive(t, site.Line)
			}
		})
	}
}

// Build paths vary by machine and by -trimpath; the import path does not.
func TestSelectCallSiteNormalizesPaths(t *testing.T) {
	t.Parallel()
	for _, file := range []string{
		"/Users/someone/dev/worktrees/ARO-HCP/branch/backend/pkg/controllers/cluster/identity/fetch.go",
		"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/identity/fetch.go",
	} {
		frames := func() (runtime.Frame, bool) {
			return runtime.Frame{Function: reconciliationFrame, File: file, Line: 646}, false
		}
		site, found := selectCallSite(frames)
		require.True(t, found)
		require.Equal(t, callSite{File: "backend/pkg/controllers/cluster/identity/fetch.go", Line: 646}, site)
	}
}

// callingSource must not attribute a 429 to this package. The happy path
// (a real caller) is TestThrottledAttemptReportsCallingSource.
func TestCallingSourceSkipsInstrumentation(t *testing.T) {
	t.Parallel()
	site, found := callingSource()
	require.False(t, found)
	require.Zero(t, site)
}
