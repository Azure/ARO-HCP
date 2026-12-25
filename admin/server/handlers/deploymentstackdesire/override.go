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

package deploymentstackdesire

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/azureresourcescosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// Per-desire results reported in the response.
const (
	resultChanged       = "Changed"
	resultWouldChange   = "WouldChange"
	resultUnchanged     = "Unchanged"
	resultFailed        = "Failed"
	dryRunQueryParam    = "dryRun"
	conflictRetryAdvice = "ETag conflict, retry the request"
)

// overrideAction is what a request does to the override.
type overrideAction string

const (
	// overrideActionSet stores the request's value as the override.
	overrideActionSet overrideAction = "Set"
	// overrideActionClear removes the override, so the producer's value applies again.
	overrideActionClear overrideAction = "Clear"
)

// overrideRequest is the endpoint-independent form of a request body.
type overrideRequest[T comparable] struct {
	selector *deploymentStackDesireSelector
	action   overrideAction
	// value is the value to set; it must be set for Set and absent for Clear.
	value *T
}

// reconcileBehaviorOverrideRequest is the body of
// POST /admin/v1/deploymentstackdesires/reconcilebehavioroverride.
type reconcileBehaviorOverrideRequest struct {
	Selector          *deploymentStackDesireSelector                            `json:"selector"`
	Action            overrideAction                                            `json:"action"`
	ReconcileBehavior *azureresourcesapi.DeploymentStackDesireReconcileBehavior `json:"reconcileBehavior,omitempty"`
}

// bypassStackOutOfSyncErrorOverrideRequest is the body of
// POST /admin/v1/deploymentstackdesires/bypassstackoutofsyncerroroverride.
type bypassStackOutOfSyncErrorOverrideRequest struct {
	Selector                  *deploymentStackDesireSelector `json:"selector"`
	Action                    overrideAction                 `json:"action"`
	BypassStackOutOfSyncError *bool                          `json:"bypassStackOutOfSyncError,omitempty"`
}

// overrideField describes the one Spec.AdminOverrides field an endpoint manages.
type overrideField[T comparable] struct {
	// jsonName is the request body field carrying the value to set.
	jsonName string
	// decode parses the endpoint's request body.
	decode func(io.Reader) (overrideRequest[T], error)
	// get returns the stored override, or nil when it is not set.
	get func(*azureresourcesapi.DeploymentStackDesireAdminOverrides) *T
	// set stores value, or clears the override when value is nil.
	set func(*azureresourcesapi.DeploymentStackDesireAdminOverrides, *T)
	// validate checks a value to set. Nil means every value of T is valid.
	validate func(T) error
}

// AdminOverrideHandler sets or clears one Spec.AdminOverrides field on the DeploymentStackDesires
// a selector matches. It only ever writes that field: the producer's spec, the other overrides,
// and the status are left as stored, and desires are never created. The
// AzureDeploymentStackDesires controller applies the change on its next reconcile.
type AdminOverrideHandler[T comparable] struct {
	azureResourcesDBClient azureresourcescosmosstorage.AzureResourcesDBClient
	field                  overrideField[T]
}

// NewReconcileBehaviorOverrideHandler returns the handler for
// POST /admin/v1/deploymentstackdesires/reconcilebehavioroverride, which sets or clears
// Spec.AdminOverrides.ReconcileBehavior.
func NewReconcileBehaviorOverrideHandler(azureResourcesDBClient azureresourcescosmosstorage.AzureResourcesDBClient) *AdminOverrideHandler[azureresourcesapi.DeploymentStackDesireReconcileBehavior] {
	return &AdminOverrideHandler[azureresourcesapi.DeploymentStackDesireReconcileBehavior]{
		azureResourcesDBClient: azureResourcesDBClient,
		field: overrideField[azureresourcesapi.DeploymentStackDesireReconcileBehavior]{
			jsonName: "reconcileBehavior",
			decode: func(body io.Reader) (overrideRequest[azureresourcesapi.DeploymentStackDesireReconcileBehavior], error) {
				var request reconcileBehaviorOverrideRequest
				if err := decodeStrict(body, &request); err != nil {
					return overrideRequest[azureresourcesapi.DeploymentStackDesireReconcileBehavior]{}, err
				}
				return overrideRequest[azureresourcesapi.DeploymentStackDesireReconcileBehavior]{selector: request.Selector, action: request.Action, value: request.ReconcileBehavior}, nil
			},
			get: func(overrides *azureresourcesapi.DeploymentStackDesireAdminOverrides) *azureresourcesapi.DeploymentStackDesireReconcileBehavior {
				return overrides.ReconcileBehavior
			},
			set: func(overrides *azureresourcesapi.DeploymentStackDesireAdminOverrides, value *azureresourcesapi.DeploymentStackDesireReconcileBehavior) {
				overrides.ReconcileBehavior = value
			},
			validate: validateReconcileBehaviorOverride,
		},
	}
}

// NewBypassStackOutOfSyncErrorOverrideHandler returns the handler for
// POST /admin/v1/deploymentstackdesires/bypassstackoutofsyncerroroverride, which sets or clears
// Spec.AdminOverrides.ByPassOutOfSyncError.
func NewBypassStackOutOfSyncErrorOverrideHandler(azureResourcesDBClient azureresourcescosmosstorage.AzureResourcesDBClient) *AdminOverrideHandler[bool] {
	return &AdminOverrideHandler[bool]{
		azureResourcesDBClient: azureResourcesDBClient,
		field: overrideField[bool]{
			jsonName: "bypassStackOutOfSyncError",
			decode: func(body io.Reader) (overrideRequest[bool], error) {
				var request bypassStackOutOfSyncErrorOverrideRequest
				if err := decodeStrict(body, &request); err != nil {
					return overrideRequest[bool]{}, err
				}
				return overrideRequest[bool]{selector: request.Selector, action: request.Action, value: request.BypassStackOutOfSyncError}, nil
			},
			get: func(overrides *azureresourcesapi.DeploymentStackDesireAdminOverrides) *bool {
				return overrides.ByPassOutOfSyncError
			},
			set: func(overrides *azureresourcesapi.DeploymentStackDesireAdminOverrides, value *bool) {
				overrides.ByPassOutOfSyncError = value
			},
		},
	}
}

// validateReconcileBehaviorOverride accepts only behaviors that restrict processing. The
// controller applies the stricter of the producer's and the admin's behavior, so an admin
// Unrestricted could never change anything; removing the override is done with Clear.
func validateReconcileBehaviorOverride(behavior azureresourcesapi.DeploymentStackDesireReconcileBehavior) error {
	switch behavior {
	case azureresourcesapi.DeploymentStackDesireReconcileBehaviorApplyBlocked,
		azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly,
		azureresourcesapi.DeploymentStackDesireReconcileBehaviorSuspended:
		return nil
	case azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted:
		return fmt.Errorf("reconcileBehavior %q cannot be set as an override: the stricter of the producer's and the admin's behavior applies, so it would have no effect; use action %q to remove the override", behavior, overrideActionClear)
	default:
		return fmt.Errorf("unsupported reconcileBehavior %q, expected %q, %q or %q", behavior,
			azureresourcesapi.DeploymentStackDesireReconcileBehaviorApplyBlocked, azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly, azureresourcesapi.DeploymentStackDesireReconcileBehaviorSuspended)
	}
}

// validateAction checks that the request's value matches its action and returns the override to
// store: the value for Set, and nil for Clear.
func (h *AdminOverrideHandler[T]) validateAction(request overrideRequest[T]) (*T, error) {
	invalid := func(format string, args ...any) error {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "action", format, args...)
	}
	switch request.action {
	case overrideActionSet:
		if request.value == nil {
			return nil, invalid("%q is required for action %q", h.field.jsonName, overrideActionSet)
		}
		if h.field.validate != nil {
			if err := h.field.validate(*request.value); err != nil {
				return nil, coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, h.field.jsonName, "%v", err)
			}
		}
		return request.value, nil
	case overrideActionClear:
		if request.value != nil {
			return nil, invalid("%q must not be set for action %q", h.field.jsonName, overrideActionClear)
		}
		return nil, nil
	case "":
		return nil, invalid("action is required, expected %q or %q", overrideActionSet, overrideActionClear)
	default:
		return nil, invalid("unknown action %q, expected %q or %q", request.action, overrideActionSet, overrideActionClear)
	}
}

// overrideResponse reports what the request did to each matched desire.
type overrideResponse[T comparable] struct {
	// DryRun is true when nothing was written.
	DryRun bool `json:"dryRun"`
	// MatchedCount is the number of desires the selector matched.
	MatchedCount int `json:"matchedCount"`
	// ChangedCount is the number of desires changed, or that would change in a dry run.
	ChangedCount int `json:"changedCount"`
	// UnchangedCount is the number of desires that already had the requested override.
	UnchangedCount int `json:"unchangedCount"`
	// FailedCount is the number of desires that could not be changed.
	FailedCount int `json:"failedCount"`
	// Results has one entry per matched desire, sorted by resource ID.
	Results []overrideResult[T] `json:"results"`
}

// overrideResult reports what the request did to one desire.
type overrideResult[T comparable] struct {
	// ResourceID identifies the desire.
	ResourceID string `json:"resourceID"`
	// Result is Changed, WouldChange (dry run), Unchanged, or Failed.
	Result string `json:"result"`
	// PreviousOverride is the override stored before the request; null means it was not set.
	PreviousOverride *T `json:"previousOverride"`
	// Override is the override after the request; null means it is not set.
	Override *T `json:"override"`
	// Code and Message explain a failure.
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

func (h *AdminOverrideHandler[T]) ServeHTTP(writer http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()
	logger := utils.LoggerFromContext(ctx)

	dryRun, err := parseDryRun(request)
	if err != nil {
		return err
	}
	body, err := h.field.decode(request.Body)
	if err != nil {
		return err
	}
	override, err := h.validateAction(body)
	if err != nil {
		return err
	}
	matcher, err := body.selector.toMatcher()
	if err != nil {
		return err
	}
	desires, err := matcher.matchingDesires(ctx, h.azureResourcesDBClient)
	if err != nil {
		return err
	}
	slices.SortFunc(desires, func(a, b *azureresourcesapi.DeploymentStackDesire) int {
		return strings.Compare(strings.ToLower(a.ResourceID.String()), strings.ToLower(b.ResourceID.String()))
	})

	response := overrideResponse[T]{DryRun: dryRun, MatchedCount: len(desires), Results: []overrideResult[T]{}}
	status := http.StatusOK
	for _, desire := range desires {
		previous := copyValue(h.field.get(&desire.Spec.AdminOverrides))
		result := overrideResult[T]{ResourceID: desire.ResourceID.String(), PreviousOverride: previous, Override: copyValue(override)}
		switch {
		case equalValues(previous, override):
			result.Result = resultUnchanged
			response.UnchangedCount++
		case dryRun:
			result.Result = resultWouldChange
			response.ChangedCount++
		default:
			if err := h.replaceOverride(ctx, desire, override); err != nil {
				result.Result = resultFailed
				result.Code, result.Message = coreapi.CloudErrorCodeInternalServerError, "failed to update the override; inspect the desire before retrying"
				if cosmosstorageutils.IsPreconditionFailedError(err) {
					result.Code, result.Message = coreapi.CloudErrorCodeConflict, conflictRetryAdvice
					if status == http.StatusOK {
						status = http.StatusConflict
					}
				} else {
					status = http.StatusInternalServerError
				}
				logger.Error(err, "Failed to update the DeploymentStackDesire admin override", "resourceID", result.ResourceID, "override", h.field.jsonName)
				response.FailedCount++
				break
			}
			logger.Info("Updated the DeploymentStackDesire admin override", "resourceID", result.ResourceID, "override", h.field.jsonName,
				"action", body.action, "previousValue", formatValue(previous), "value", formatValue(override))
			result.Result = resultChanged
			response.ChangedCount++
		}
		response.Results = append(response.Results, result)
	}

	_, err = coreapihelpers.WriteJSONResponse(writer, status, response)
	return utils.TrackError(err)
}

// replaceOverride writes override into desire's Spec.AdminOverrides, guarded by the ETag the
// desire was read with, so a concurrent producer or admin write fails instead of being lost.
func (h *AdminOverrideHandler[T]) replaceOverride(ctx context.Context, desire *azureresourcesapi.DeploymentStackDesire, override *T) error {
	scope, err := azureresourcescosmosstorage.ParseDeploymentStackDesireScope(desire.ResourceID.Parent)
	if err != nil {
		return fmt.Errorf("unsupported DeploymentStackDesire parent %s: %w", desire.ResourceID.Parent, err)
	}
	crud, err := h.azureResourcesDBClient.DeploymentStackDesiresFor(scope)
	if err != nil {
		return fmt.Errorf("failed to get the DeploymentStackDesire CRUD for %s: %w", desire.ResourceID.Parent, err)
	}
	replacement := desire.DeepCopy()
	h.field.set(&replacement.Spec.AdminOverrides, copyValue(override))
	if _, err := crud.Replace(ctx, replacement, nil); err != nil {
		return err
	}
	return nil
}

// parseDryRun reads the optional dryRun query parameter.
func parseDryRun(request *http.Request) (bool, error) {
	raw := request.URL.Query().Get(dryRunQueryParam)
	if raw == "" {
		return false, nil
	}
	dryRun, err := strconv.ParseBool(raw)
	if err != nil {
		return false, coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, dryRunQueryParam, "invalid %s query parameter %q, expected true or false", dryRunQueryParam, raw)
	}
	return dryRun, nil
}

// decodeStrict decodes a single JSON object from body into target, rejecting unknown fields at
// any level and any trailing data.
func decodeStrict(body io.Reader, target any) error {
	invalid := func(format string, args ...any) error {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "", format, args...)
	}
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return invalid("invalid JSON body: %v", err)
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return invalid("invalid JSON body: expected a single object with no trailing data")
	}
	return nil
}

func copyValue[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func equalValues[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// formatValue formats an override value for logging; nil means not set.
func formatValue[T any](value *T) string {
	if value == nil {
		return "unset"
	}
	return fmt.Sprint(*value)
}
