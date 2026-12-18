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

package alertepisodes

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateResponse(t *testing.T) {
	for _, tc := range []struct {
		name      string
		response  string
		wantError bool
	}{
		{
			name:     "completed response",
			response: `[{"FrameType":"DataSetHeader"},{"FrameType":"TableCompletion","TableId":0,"RowCount":1},{"FrameType":"DataSetCompletion","HasErrors":false,"Cancelled":false}]`,
		},
		{
			name:      "response cut off after a table",
			response:  `[{"FrameType":"DataSetHeader"},{"FrameType":"TableCompletion","TableId":0,"RowCount":1}`,
			wantError: true,
		},
		{
			name:      "response without a completion frame",
			response:  `[{"FrameType":"DataSetHeader"},{"FrameType":"TableCompletion","TableId":0,"RowCount":1}]`,
			wantError: true,
		},
		{
			name:      "frame after the completion frame",
			response:  `[{"FrameType":"DataSetCompletion","HasErrors":false,"Cancelled":false},{"FrameType":"TableCompletion","TableId":0,"RowCount":1}]`,
			wantError: true,
		},
		{
			name:      "cancelled query",
			response:  `[{"FrameType":"DataSetHeader"},{"FrameType":"DataSetCompletion","HasErrors":false,"Cancelled":true}]`,
			wantError: true,
		},
		{
			name:      "completion reports errors",
			response:  `[{"FrameType":"DataSetHeader"},{"FrameType":"DataSetCompletion","HasErrors":true,"Cancelled":false}]`,
			wantError: true,
		},
		{
			name:      "error details without the error flag",
			response:  `[{"FrameType":"DataSetHeader"},{"FrameType":"DataSetCompletion","HasErrors":false,"Cancelled":false,"OneApiErrors":[{"error":{"code":"LimitsExceeded","message":"query limit"}}]}]`,
			wantError: true,
		},
		{
			name:      "table reports errors",
			response:  `[{"FrameType":"DataSetHeader"},{"FrameType":"TableCompletion","TableId":0,"RowCount":1,"OneApiErrors":[{"error":{"code":"LimitsExceeded","message":"query limit"}}]},{"FrameType":"DataSetCompletion","HasErrors":false,"Cancelled":false}]`,
			wantError: true,
		},
		{
			name:      "no frames",
			response:  `[]`,
			wantError: true,
		},
		{
			name:      "empty response",
			response:  ``,
			wantError: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateResponse([]byte(tc.response))

			assert.Equal(t, tc.wantError, err != nil, "error: %v", err)
		})
	}
}

func TestDecodeResponse(t *testing.T) {
	// The query properties and one primary table with one row, in the framing that
	// completeQuery asks Kusto for.
	response := []byte(`[{"FrameType":"DataSetHeader","IsProgressive":false,"Version":"v2.0","IsFragmented":true,"ErrorReportingPlacement":"EndOfTable"}
,{"FrameType":"DataTable","TableId":0,"TableKind":"QueryProperties","TableName":"@ExtendedProperties","Columns":[{"ColumnName":"TableId","ColumnType":"int"},{"ColumnName":"Key","ColumnType":"string"},{"ColumnName":"Value","ColumnType":"dynamic"}],"Rows":[]}
,{"FrameType":"TableHeader","TableId":1,"TableKind":"PrimaryResult","TableName":"PrimaryResult","Columns":[{"ColumnName":"Labels","ColumnType":"string"}]}
,{"FrameType":"TableFragment","TableFragmentType":"DataAppend","TableId":1,"Rows":[["{}"]]}
,{"FrameType":"TableCompletion","TableId":1,"RowCount":1}
,{"FrameType":"DataSetCompletion","HasErrors":false,"Cancelled":false}
]
`)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name      string
		ctx       context.Context
		wantRows  int
		wantError bool
	}{
		{name: "completed response", ctx: context.Background(), wantRows: 1},
		{name: "context ended", ctx: ended, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataset, err := decodeResponse(tc.ctx, response)

			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NoError(t, validateResponse(response))
			require.Len(t, dataset.Tables(), 1)
			assert.Len(t, dataset.Tables()[0].Rows(), tc.wantRows)
		})
	}
}
