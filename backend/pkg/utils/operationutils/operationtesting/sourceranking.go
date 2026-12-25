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

package operationtesting

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
)

// AssertSourcesRanked fails for any registered status source that has not been
// placed in the diagnostic ordering used to build merged operation messages. An
// unranked source reports last in that message, which is wrong for anything
// that can explain why an operation is stalled. Each operations package asserts
// this over its own registries so a newly added check cannot silently end up at
// the bottom of the list a customer or an on-call engineer reads first.
func AssertSourcesRanked[Input any](t *testing.T, registry string, calculators operationbase.OperationStatusCalculators[Input], err error) {
	t.Helper()
	require.NoError(t, err)
	require.NotEmpty(t, calculators, "%s registered no status calculators", registry)
	for _, source := range slices.Sorted(maps.Keys(calculators)) {
		assert.True(t, operationbase.IsSourceRanked(source),
			"%s source %q is not placed in sourceDiagnosticOrder, so it would report last in merged "+
				"operation messages; add it to the appropriate tier in "+
				"backend/pkg/utils/operationutils/operation_state.go", registry, source)
	}
}
