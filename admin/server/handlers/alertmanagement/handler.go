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

// Package alertmanagement implements the Admin API routes for alert rules:
// reading the alert rule catalog (which the alert suppression controller in
// the fleet controller-manager maintains from the region's Prometheus rule
// groups) and declaring operator-supplied suppressions on cataloged rules
// (via Geneva Actions). Reads and writes go through the AlertRuleCatalogEntry
// documents in the regional CosmosDB; the controller renders the declared
// desired state into the suppression mechanism (Azure alert processing
// rules). The Admin API itself holds no Azure or ICM suppression permission.
package alertmanagement

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	maxPutBodyBytes int64 = 1 << 20 // 1 MiB

	maxSuppressionWindow = 30 * 24 * time.Hour
	// maxSuppressionLeadTime bounds how far ahead a suppression may be
	// scheduled. Suppressions are rendered at declaration, so a scheduled
	// suppression holds alert processing rule capacity (capped per
	// subscription) from the moment it is declared.
	maxSuppressionLeadTime = 30 * 24 * time.Hour

	maxJiraLength   = 64
	maxReasonLength = 1024

	maxFilters      = 50
	maxFilterLength = 512

	// minFilterLength is the minimum length of a suppression filter.
	// Filters are a Contains match on the alert context, which every
	// instance of a rule shares (cluster IDs, resource names): a blank or
	// one/two-character substring matches effectively every instance,
	// making the filter an accidental whole-alert suppression.
	minFilterLength = 3
)

type AlertRuleListHandler struct {
	fleetDBClient fleetcosmosstorage.FleetDBClient
}

func NewAlertRuleListHandler(fleetDBClient fleetcosmosstorage.FleetDBClient) *AlertRuleListHandler {
	return &AlertRuleListHandler{fleetDBClient: fleetDBClient}
}

type AlertRuleGetHandler struct {
	fleetDBClient fleetcosmosstorage.FleetDBClient
}

func NewAlertRuleGetHandler(fleetDBClient fleetcosmosstorage.FleetDBClient) *AlertRuleGetHandler {
	return &AlertRuleGetHandler{fleetDBClient: fleetDBClient}
}

type AlertRulePutHandler struct {
	fleetDBClient fleetcosmosstorage.FleetDBClient
	now           func() time.Time
}

func NewAlertRulePutHandler(fleetDBClient fleetcosmosstorage.FleetDBClient) *AlertRulePutHandler {
	return &AlertRulePutHandler{fleetDBClient: fleetDBClient, now: time.Now}
}

// AlertRule is the API representation of one alert rule catalog entry: the
// rule's identity, its optional suppression declaration, and the
// reconciliation status of that suppression.
type AlertRule struct {
	Scope         string `json:"scope"`
	AlertRuleName string `json:"alertRuleName"`
	// Generation identifies the current declaration, including a clear.
	Generation int64 `json:"generation"`
	// Suppression is the operator-declared desired state, or null when the
	// rule is not suppressed.
	Suppression *AlertRuleSuppression `json:"suppression"`
	// RenderedAPRs names the alert processing rules the controller has
	// rendered for the suppression (one per filter shard).
	RenderedAPRs []string `json:"renderedAPRs,omitempty"`
	// MissingSince is when the controller first observed the alert rule
	// absent upstream, or null while it is present. The entry is retired
	// once the rule has been missing for the controller's retirement
	// grace period.
	MissingSince *metav1.Time `json:"missingSince,omitempty"`
	// Conditions tracks the reconciliation of the suppression into actual
	// state (the "Rendered" condition). The condition applies to the
	// declaration identified by its ObservedGeneration.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// AlertRuleSuppression is the API representation of a suppression
// declaration on an alert rule.
type AlertRuleSuppression struct {
	// Filters narrows the suppression to alerts whose alert context contains
	// one of these substrings (e.g. cluster IDs). An empty list suppresses
	// every instance of the alert rule.
	Filters []string `json:"filters,omitempty"`
	// Jira is the mandatory tracking reference for the follow-up work that
	// retires the suppression.
	Jira string `json:"jira"`
	// Reason is the operator-supplied justification.
	Reason string `json:"reason"`
	// Start/End bound the suppression window (RFC 3339, UTC).
	Start metav1.Time `json:"start"`
	End   metav1.Time `json:"end"`
}

type AlertRuleListResponse struct {
	Value []AlertRule `json:"value"`
}

// AlertRulePutRequest is the body of the Suppress operation: the full
// suppression declaration for one alert rule. A null (or absent)
// "suppression" member clears the suppression.
type AlertRulePutRequest struct {
	// Suppression is the declaration to write onto the alert rule, or null
	// to clear an existing suppression.
	Suppression *AlertRulePutRequestSuppression `json:"suppression"`
}

// AlertRulePutRequestSuppression is the suppression declaration carried by
// the Suppress operation.
type AlertRulePutRequestSuppression struct {
	// Filters narrows the suppression to alerts whose alert context contains
	// one of these substrings (e.g. cluster IDs). An empty or omitted list
	// suppresses every instance of the named alert rule.
	Filters []string `json:"filters,omitempty"`
	// Jira is the mandatory tracking reference for the follow-up work that
	// retires the suppression.
	Jira string `json:"jira"`
	// Reason is the operator-supplied justification.
	Reason string `json:"reason"`
	// Start/End bound the suppression window (RFC 3339, UTC). Start must be
	// at most maxSuppressionLeadTime in the future; end must be in the
	// future and at most maxSuppressionWindow after start.
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

func (h *AlertRuleListHandler) ServeHTTP(w http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()

	scope := request.PathValue("scope")
	if _, err := fleetapihelpers.ToAlertScopeResourceIDString(scope); err != nil {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"invalid alert rule scope %q: %v", scope, err)
	}

	// The route is scoped, so the list is a single-partition query over the
	// scope's entire catalog.
	iterator, err := h.fleetDBClient.AlertRuleCatalogEntries(scope).List(ctx, nil)
	if err != nil {
		return utils.TrackError(err)
	}
	entries := make([]*fleetapi.AlertRuleCatalogEntry, 0)
	for _, entry := range iterator.Items(ctx) {
		if entry != nil && entry.ResourceID != nil {
			entries = append(entries, entry)
		}
	}
	if err := iterator.GetError(); err != nil {
		return utils.TrackError(err)
	}
	slices.SortFunc(entries, func(a, b *fleetapi.AlertRuleCatalogEntry) int {
		return strings.Compare(a.Status.AlertRuleName, b.Status.AlertRuleName)
	})

	response := AlertRuleListResponse{Value: make([]AlertRule, 0, len(entries))}
	for _, entry := range entries {
		response.Value = append(response.Value, summarizeAlertRule(entry))
	}

	_, writeErr := coreapihelpers.WriteJSONResponse(w, http.StatusOK, response)
	return utils.TrackError(writeErr)
}

func (h *AlertRuleGetHandler) ServeHTTP(w http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()

	scope, alertRuleName, err := alertRuleIdentity(request)
	if err != nil {
		return err
	}

	entry, err := getAlertRuleEntry(ctx, h.fleetDBClient, scope, alertRuleName)
	if err != nil {
		return err
	}

	_, writeErr := coreapihelpers.WriteJSONResponse(w, http.StatusOK, summarizeAlertRule(entry))
	return utils.TrackError(writeErr)
}

func (h *AlertRulePutHandler) ServeHTTP(w http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()

	scope, alertRuleName, err := alertRuleIdentity(request)
	if err != nil {
		return err
	}

	var body AlertRulePutRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, request.Body, maxPutBodyBytes)).Decode(&body); err != nil {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"invalid JSON body: %v", err)
	}
	if body.Suppression != nil {
		if err := validatePutRequest(*body.Suppression, h.now()); err != nil {
			return err
		}
	}

	existing, err := getAlertRuleEntry(ctx, h.fleetDBClient, scope, alertRuleName)
	if err != nil {
		return err
	}

	updated := existing.DeepCopy()
	setSuppression(updated, body.Suppression)
	entry, err := h.fleetDBClient.AlertRuleCatalogEntries(scope).Replace(ctx, updated, nil)
	if err != nil {
		if cosmosstorageutils.IsPreconditionFailedError(err) || cosmosstorageutils.IsConflictError(err) {
			return coreapi.NewCloudError(http.StatusConflict, coreapi.CloudErrorCodeConflict, "",
				"concurrent modification of alert rule %v/%v, retry the operation", existing.Status.Scope, existing.Status.AlertRuleName)
		}
		return utils.TrackError(fmt.Errorf("failed to update suppression: %w", err))
	}

	_, writeErr := coreapihelpers.WriteJSONResponse(w, http.StatusOK, summarizeAlertRule(entry))
	return utils.TrackError(writeErr)
}

func getAlertRuleEntry(ctx context.Context, fleetDBClient fleetcosmosstorage.FleetDBClient, scope, alertRuleName string) (*fleetapi.AlertRuleCatalogEntry, error) {
	entryResourceID, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)
	if err != nil {
		return nil, coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"invalid alert rule identity %v/%v: %v", scope, alertRuleName, err)
	}
	entry, err := fleetDBClient.AlertRuleCatalogEntries(scope).Get(ctx, entryResourceID.Name)
	if err != nil {
		if cosmosstorageutils.IsNotFoundError(err) {
			return nil, coreapi.NewCloudError(http.StatusNotFound, coreapi.CloudErrorCodeInvalidRequestContent, "",
				"alert rule %v/%v is not in the alert rule catalog", scope, alertRuleName)
		}
		return nil, utils.TrackError(err)
	}
	return entry, nil
}

func validatePutRequest(body AlertRulePutRequestSuppression, now time.Time) error {
	if body.Jira == "" {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"jira\" is required")
	}
	if len(body.Jira) > maxJiraLength {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"jira\" must be at most %d characters", maxJiraLength)
	}
	if body.Reason == "" {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"reason\" is required")
	}
	if len(body.Reason) > maxReasonLength {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"reason\" must be at most %d characters", maxReasonLength)
	}
	if !body.End.After(body.Start) {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"end\" must be after \"start\"")
	}
	if !body.End.After(now) {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"end\" must be in the future: expired windows are not declarable")
	}
	if body.End.Sub(body.Start) > maxSuppressionWindow {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"suppression window must be at most %s; re-declare the suppression to extend it", maxSuppressionWindow)
	}
	if body.Start.Sub(now) > maxSuppressionLeadTime {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"start\" must be at most %s in the future", maxSuppressionLeadTime)
	}
	if len(body.Filters) > maxFilters {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"filters\" must contain at most %d values", maxFilters)
	}
	for _, filter := range body.Filters {
		trimmed := strings.TrimSpace(filter)
		if trimmed == "" {
			return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
				"\"filters\" must not contain empty or blank values")
		}
		if len(trimmed) < minFilterLength {
			return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
				"each filter must be at least %d characters: filters are a contains match on the alert context, so a shorter value would suppress every instance", minFilterLength)
		}
		if len(trimmed) > maxFilterLength {
			return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
				"each filter must be at most %d characters", maxFilterLength)
		}
	}
	return nil
}

func setSuppression(entry *fleetapi.AlertRuleCatalogEntry, body *AlertRulePutRequestSuppression) {
	if body == nil {
		entry.Suppression = nil
	} else {
		entry.Suppression = &fleetapi.AlertSuppressionSpec{
			Filters: normalizeFilters(body.Filters),
			Jira:    body.Jira,
			Reason:  body.Reason,
			Start:   metav1.Time{Time: body.Start.UTC()},
			End:     metav1.Time{Time: body.End.UTC()},
		}
	}
	entry.Generation++
}

func normalizeFilters(filters []string) []string {
	if len(filters) == 0 {
		return nil
	}
	unique := make([]string, 0, len(filters))
	for _, filter := range filters {
		trimmed := strings.TrimSpace(filter)
		if !slices.Contains(unique, trimmed) {
			unique = append(unique, trimmed)
		}
	}
	slices.Sort(unique)
	return unique
}

func summarizeAlertRule(entry *fleetapi.AlertRuleCatalogEntry) AlertRule {
	rule := AlertRule{
		Scope:         entry.Status.Scope,
		AlertRuleName: entry.Status.AlertRuleName,
		Generation:    entry.Generation,
		RenderedAPRs:  entry.Status.RenderedAPRs,
		MissingSince:  entry.Status.MissingSince,
		Conditions:    entry.Status.Conditions,
	}
	if entry.Suppression != nil {
		rule.Suppression = &AlertRuleSuppression{
			Filters: entry.Suppression.Filters,
			Jira:    entry.Suppression.Jira,
			Reason:  entry.Suppression.Reason,
			Start:   entry.Suppression.Start,
			End:     entry.Suppression.End,
		}
	}
	return rule
}

// alertRuleIdentity resolves and validates the request's (scope,
// alertRuleName) path values via the fleetapihelpers resource ID helpers,
// which reject unknown scopes and alert rule names that cannot be encoded.
func alertRuleIdentity(request *http.Request) (scope, alertRuleName string, err error) {
	scope = request.PathValue("scope")
	alertRuleName = request.PathValue("alertRuleName")
	if _, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceIDString(scope, alertRuleName); err != nil {
		return "", "", coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"invalid alert rule identity %v/%v: %v", scope, alertRuleName, err)
	}
	return scope, alertRuleName, nil
}
