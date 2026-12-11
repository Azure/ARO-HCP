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

package fleetapihelpers

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
)

const alertDocumentNameSeparator = "~"

var (
	validAmwScopes = []string{"hcps", "services"}
)

// alertRuleDocumentName encodes the document (resource) name of an alert
// rule catalog entry: the alert rule name with every "/" replaced by "~" so
// it can occupy a single resource ID path segment. The encoding is
// reversible because validateAlertRuleName rejects "~" inside alert rule
// names.
func alertRuleDocumentName(alertRuleName string) (string, error) {
	if err := validateAlertRuleName(alertRuleName); err != nil {
		return "", err
	}
	return strings.ReplaceAll(alertRuleName, "/", alertDocumentNameSeparator), nil
}

func validateAlertScope(scope string) error {
	if scope == "" {
		return errors.New("scope must not be empty")
	}

	if !slices.Contains(validAmwScopes, scope) {
		return fmt.Errorf("scope %q must one of: %q", scope, strings.Join(validAmwScopes, ","))
	}
	return nil
}

// validateAlertRuleName checks that alertRuleName is a usable Azure Monitor
// alert rule name: non-empty and free of the document name separator (so the
// alertRuleDocumentName encoding is reversible). Alert rule names may contain
// any number of "/" separators.
func validateAlertRuleName(alertRuleName string) error {
	if alertRuleName == "" {
		return errors.New("alert rule name must not be empty")
	}
	if strings.Contains(alertRuleName, alertDocumentNameSeparator) {
		return fmt.Errorf("alert rule name %q must not contain %q", alertRuleName, alertDocumentNameSeparator)
	}
	return nil
}

// ToAlertScopeResourceID constructs the resource ID of an alert scope:
// /providers/Microsoft.RedHatOpenShift/alertScopes/{scope}
func ToAlertScopeResourceID(scope string) (*azcorearm.ResourceID, error) {
	resourceID, err := ToAlertScopeResourceIDString(scope)
	if err != nil {
		return nil, err
	}
	return azcorearm.ParseResourceID(resourceID)
}

// ToAlertScopeResourceIDString returns the lowercased resource ID string for
// an alert scope, or an error if the scope is not a valid AMW scope name.
func ToAlertScopeResourceIDString(scope string) (string, error) {
	if err := validateAlertScope(scope); err != nil {
		return "", err
	}
	return strings.ToLower(path.Join(
		"/providers", coreapi.ProviderNamespace, fleetapi.AlertScopeResourceTypeName, scope,
	)), nil
}

// ToAlertRuleCatalogEntryResourceID constructs the resource ID for an alert
// rule catalog entry, a child of the alert scope:
// /providers/Microsoft.RedHatOpenShift/alertScopes/{scope}/alertRuleCatalogEntries/{alert rule name}
func ToAlertRuleCatalogEntryResourceID(scope, alertRuleName string) (*azcorearm.ResourceID, error) {
	resourceID, err := ToAlertRuleCatalogEntryResourceIDString(scope, alertRuleName)
	if err != nil {
		return nil, err
	}
	return azcorearm.ParseResourceID(resourceID)
}

// ToAlertRuleCatalogEntryResourceIDString returns the lowercased resource ID
// string for an alert rule catalog entry, or an error if the (scope,
// alertRuleName) pair is not a valid alert document identity.
func ToAlertRuleCatalogEntryResourceIDString(scope, alertRuleName string) (string, error) {
	name, err := alertRuleDocumentName(alertRuleName)
	if err != nil {
		return "", err
	}
	scopeID, err := ToAlertScopeResourceIDString(scope)
	if err != nil {
		return "", err
	}
	return strings.ToLower(path.Join(
		scopeID, fleetapi.AlertRuleCatalogEntryResourceTypeName, name,
	)), nil
}

// ToAlertRuleCatalogEntry builds a fresh, metadata-complete catalog entry
// document for the given scope and alert rule name. It returns an error when
// the (scope, alertRuleName) pair is not a valid alert document identity;
// the alert rule name comes from upstream rule groups, so callers must
// handle it rather than assume it is encodable.
func ToAlertRuleCatalogEntry(scope, alertRuleName string) (*fleetapi.AlertRuleCatalogEntry, error) {
	resourceID, err := ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)
	if err != nil {
		return nil, err
	}
	return &fleetapi.AlertRuleCatalogEntry{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(scope),
		},
		Status: fleetapi.AlertRuleCatalogEntryStatus{
			Scope:         scope,
			AlertRuleName: alertRuleName,
		},
	}, nil
}
