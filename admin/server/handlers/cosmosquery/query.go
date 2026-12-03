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

package cosmosquery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/admin/server/middleware"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	defaultMaxItems = 100
	maxMaxItems     = 1000
	maxRequestBody  = 1 << 20
	queryTimeout    = 20 * time.Second
)

type QueryRequest struct {
	ContainerName string  `json:"containerName"`
	Query         string  `json:"query"`
	PartitionKey  *string `json:"partitionKey,omitempty"`
	MaxItems      int32   `json:"maxItems,omitempty"`
}

type QueryResponse struct {
	Results []json.RawMessage `json:"results"`
	Count   int               `json:"count"`
}

type QueryHandler struct {
	database *azcosmos.DatabaseClient
}

func NewQueryHandler(database *azcosmos.DatabaseClient) *QueryHandler {
	return &QueryHandler{database: database}
}

func invalidRequest(format string, args ...any) error {
	return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "", format, args...)
}

func (h *QueryHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) (retErr error) {
	record := middleware.AuditRecordFromContext(r.Context())
	var req QueryRequest
	var count *int
	defer func() {
		fields := []any{"success", retErr == nil}
		data := map[string]any{}
		if req.ContainerName != "" {
			fields = append(fields, "container", req.ContainerName)
			data["container"] = req.ContainerName
		}
		if req.Query != "" {
			fields = append(fields, "query", req.Query)
			data["query"] = req.Query
		}
		if count != nil {
			fields = append(fields, "resultCount", *count)
			data["resultCount"] = *count
		}
		utils.LoggerFromContext(r.Context()).Info("Cosmos query completed", fields...)
		if record != nil {
			record.CustomData = data
		}
	}()

	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err := decoder.Decode(&req); err != nil {
		return decodeError(err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err != nil {
			return decodeError(err)
		}
		return invalidRequest("query request must contain one JSON object within %d bytes", maxRequestBody)
	}
	if strings.TrimSpace(req.ContainerName) == "" || strings.TrimSpace(req.Query) == "" {
		return invalidRequest("containerName and query are required")
	}
	if req.MaxItems < 0 || req.MaxItems > maxMaxItems {
		return invalidRequest("maxItems must be between 0 and %d", maxMaxItems)
	}
	if req.MaxItems == 0 {
		req.MaxItems = defaultMaxItems
	}
	if h.database == nil {
		return fmt.Errorf("query database client is not configured")
	}
	container, err := h.database.NewContainer(req.ContainerName)
	if err != nil {
		return invalidRequest("invalid containerName: %s", err)
	}
	ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
	defer cancel()
	var partitionKey azcosmos.PartitionKey
	if req.PartitionKey != nil {
		partitionKey = azcosmos.NewPartitionKeyString(*req.PartitionKey)
	}
	pager := container.NewQueryItemsPager(req.Query, partitionKey, &azcosmos.QueryOptions{PageSizeHint: req.MaxItems})
	results := make([]json.RawMessage, 0)
	for pager.More() && len(results) < int(req.MaxItems) {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return queryError(err)
		}
		for _, item := range page.Items {
			if len(results) == int(req.MaxItems) {
				break
			}
			results = append(results, json.RawMessage(item))
		}
	}
	if err := ctx.Err(); err != nil {
		return queryError(err)
	}
	resultCount := len(results)
	_, err = coreapihelpers.WriteJSONResponse(w, http.StatusOK, QueryResponse{Results: results, Count: resultCount})
	if err != nil {
		return utils.TrackError(err)
	}
	count = &resultCount
	return nil
}

func decodeError(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return coreapi.NewCloudError(http.StatusRequestEntityTooLarge, "RequestBodyTooLarge", "",
			"query request must not exceed %d bytes", maxRequestBody)
	}
	return invalidRequest("invalid query request: %s", err)
}

func queryError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return coreapi.NewCloudError(http.StatusGatewayTimeout, "QueryTimeout", "", "Cosmos query exceeded its execution deadline")
	}
	if errors.Is(err, context.Canceled) {
		return coreapi.NewCloudError(http.StatusRequestTimeout, "QueryCanceled", "", "Cosmos query was canceled")
	}
	var responseError *azcore.ResponseError
	if errors.As(err, &responseError) {
		switch responseError.StatusCode {
		case http.StatusBadRequest:
			return invalidRequest("Cosmos rejected the query: %s", responseError.ErrorCode)
		case http.StatusNotFound:
			return coreapi.NewCloudError(http.StatusNotFound, coreapi.CloudErrorCodeNotFound, "", "Cosmos container was not found")
		}
	}
	return utils.TrackError(err)
}
