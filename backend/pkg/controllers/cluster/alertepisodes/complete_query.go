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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/Azure/azure-kusto-go/azkustodata"
	"github.com/Azure/azure-kusto-go/azkustodata/query"
	v2 "github.com/Azure/azure-kusto-go/azkustodata/query/v2"

	"github.com/Azure/ARO-HCP/internal/utils"
)

// maxResponseBytes bounds the response that Backend reads into memory for one query. A larger
// response is an error. Kusto itself fails a query whose result exceeds 64 MB.
const maxResponseBytes = 64 << 20

// completeQuery runs a query and returns its result only if Kusto finished the response.
// The SDK's own Query can return rows from a response that was cut off or cancelled.
func completeQuery(ctx context.Context, client *azkustodata.Client, database string, statement azkustodata.Statement, options ...azkustodata.QueryOption) (query.Dataset, error) {
	// The SDK's decoder needs these options to read the response frame by frame.
	options = append(options,
		azkustodata.V2NewlinesBetweenFrames(),
		azkustodata.V2FragmentPrimaryTables(),
		azkustodata.ResultsErrorReportingPlacement(azkustodata.ResultsErrorReportingPlacementEndOfTable),
	)
	body, err := client.RawV2(ctx, database, statement, options)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to query Kusto: %w", err))
	}
	defer body.Close()
	response, err := io.ReadAll(io.LimitReader(body, maxResponseBytes+1))
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to read the Kusto response: %w", err))
	}
	if len(response) > maxResponseBytes {
		return nil, utils.TrackError(fmt.Errorf("the Kusto response exceeds %d bytes", maxResponseBytes))
	}
	if err := validateResponse(response); err != nil {
		return nil, err
	}
	return decodeResponse(ctx, response)
}

// decodeResponse turns a validated response into a dataset.
func decodeResponse(ctx context.Context, response []byte) (query.Dataset, error) {
	iterative, err := v2.NewIterativeDataset(ctx, io.NopCloser(bytes.NewReader(response)), v2.DefaultIoCapacity, v2.DefaultRowCapacity, v2.DefaultTableCapacity)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to decode the Kusto response: %w", err))
	}
	dataset, err := iterative.ToDataset()
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to decode the Kusto response: %w", err))
	}
	// The SDK can drop rows without an error when the context ends while it decodes.
	if err := ctx.Err(); err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to decode the Kusto response: %w", err))
	}
	return dataset, nil
}

// validateResponse accepts a response whose last frame says the dataset completed, and in
// which no frame reports an error or a cancellation.
func validateResponse(response []byte) error {
	var frames []struct {
		FrameType    string
		HasErrors    bool
		Cancelled    bool
		OneApiErrors []struct {
			Error struct {
				Code    string
				Message string
			}
		}
	}
	if err := json.Unmarshal(response, &frames); err != nil {
		return utils.TrackError(fmt.Errorf("the Kusto response is incomplete: %w", err))
	}
	if len(frames) == 0 || frames[len(frames)-1].FrameType != "DataSetCompletion" {
		return utils.TrackError(fmt.Errorf("the Kusto response does not end with a completion frame"))
	}
	for _, frame := range frames {
		if len(frame.OneApiErrors) > 0 {
			details := make([]string, 0, len(frame.OneApiErrors))
			for _, detail := range frame.OneApiErrors {
				details = append(details, detail.Error.Code+": "+detail.Error.Message)
			}
			return utils.TrackError(fmt.Errorf("the Kusto response reports errors in %s: %s", frame.FrameType, strings.Join(details, "; ")))
		}
		if frame.HasErrors {
			return utils.TrackError(fmt.Errorf("the Kusto response reports errors in %s", frame.FrameType))
		}
		if frame.Cancelled {
			return utils.TrackError(fmt.Errorf("the Kusto query was cancelled"))
		}
	}
	return nil
}
