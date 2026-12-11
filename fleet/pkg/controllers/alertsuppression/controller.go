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

package alertsuppression

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	fleetcontrollers "github.com/Azure/ARO-HCP/fleet/pkg/controllers/base"
	"github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	AlertSuppressionControllerName = "AlertSuppressionController"
	defaultPollInterval            = 30 * time.Second
	defaultRetireAfter             = 2 * time.Hour

	reconcileKey = "reconcile"
)

type Config struct {
	PollInterval time.Duration

	// RetireAfter is how long an alert rule must be missing upstream
	// before its catalog entry is retired. This prevents a deployment
	// that briefly removes a rule from destroying suppressions.
	RetireAfter time.Duration

	// Scopes maps a scope name (e.g. "hcps", "services") to the Azure
	// Monitor Workspace resource ID whose alerts the scope covers. Alert
	// rules are cataloged per scope, and a rendered alert processing rule is
	// scoped to the workspace of its suppression's scope.
	Scopes map[string]string

	// PromRuleGroupRG is the regional resource group hosting the
	// Prometheus rule groups.
	PromRuleGroupRG string

	// AprRG is the dedicated resource group where the controller
	// renders alert processing rules.
	AprRG string
}

// Controller periodically reconciles operator-declared alert suppression
// desired state into actual state. It is leader-elected and runs a single
// worker.
type Controller struct {
	name         string
	pollInterval time.Duration
	retireAfter  time.Duration

	fleetDBClient fleetcosmosstorage.FleetDBClient

	scopes []scopeConfig

	promRuleGroupRG string
	aprRG           string
	subscription    string

	aprClient      *armAPRClient
	promRuleGroups promRuleGroupLister
	azureCred      azcore.TokenCredential
	azureOpts      *policy.ClientOptions

	clock clock.PassiveClock
	queue workqueue.TypedRateLimitingInterface[string]
}

// scopeConfig pairs one configured scope with its Azure Monitor Workspace.
type scopeConfig struct {
	name          string
	amwResourceID string
}

func (s scopeConfig) amwSubscription() string {
	parsed, err := azcorearm.ParseResourceID(s.amwResourceID)
	if err != nil {
		return ""
	}
	return parsed.SubscriptionID
}

func NewController(
	config Config,
	fleetDBClient fleetcosmosstorage.FleetDBClient,
	credential azcore.TokenCredential,
	clientOptions *policy.ClientOptions,
) (*Controller, error) {
	if len(config.Scopes) == 0 && config.PromRuleGroupRG == "" && config.AprRG == "" {
		return &Controller{
			name:          AlertSuppressionControllerName,
			fleetDBClient: fleetDBClient,
			clock:         clock.RealClock{},
		}, nil
	}

	if len(config.Scopes) == 0 {
		return nil, fmt.Errorf("alert suppression requires at least one scope=<azure monitor workspace resource ID>")
	}
	if config.PromRuleGroupRG == "" {
		return nil, fmt.Errorf("alert suppression requires a Prometheus rule groups resource group")
	}
	if config.AprRG == "" {
		return nil, fmt.Errorf("alert suppression requires a dedicated alert processing rules resource group")
	}
	if clientOptions == nil {
		clientOptions = &policy.ClientOptions{}
	}

	scopes, subscription, err := normalizeScopes(config.Scopes)
	if err != nil {
		return nil, err
	}

	apr, err := newArmAPRClient(subscription, credential, clientOptions)
	if err != nil {
		return nil, err
	}
	ruleGroups, err := newArmPromRuleGroupLister(subscription, credential, clientOptions)
	if err != nil {
		return nil, err
	}

	pollInterval := config.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	retireAfter := config.RetireAfter
	if retireAfter <= 0 {
		retireAfter = defaultRetireAfter
	}

	return &Controller{
		name:            AlertSuppressionControllerName,
		pollInterval:    pollInterval,
		retireAfter:     retireAfter,
		fleetDBClient:   fleetDBClient,
		scopes:          scopes,
		promRuleGroupRG: config.PromRuleGroupRG,
		aprRG:           config.AprRG,
		subscription:    subscription,
		aprClient:       apr,
		promRuleGroups:  ruleGroups,
		azureCred:       credential,
		azureOpts:       clientOptions,
		clock:           clock.RealClock{},
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{
				Name: AlertSuppressionControllerName,
			},
		),
	}, nil
}

func normalizeScopes(scopeMap map[string]string) ([]scopeConfig, string, error) {
	if len(scopeMap) == 0 {
		return nil, "", fmt.Errorf("at least one alert suppression scope is required")
	}
	scopes := make([]scopeConfig, 0, len(scopeMap))
	for name, amwResourceID := range scopeMap {
		parsed, err := azcorearm.ParseResourceID(amwResourceID)
		if err != nil {
			return nil, "", fmt.Errorf("alert suppression scope %q: %q is not a valid ARM resource ID: %w", name, amwResourceID, err)
		}
		if !strings.EqualFold(parsed.ResourceType.String(), "microsoft.monitor/accounts") {
			return nil, "", fmt.Errorf("alert suppression scope %q: %q is not an Azure Monitor Workspace resource ID", name, amwResourceID)
		}
		scopes = append(scopes, scopeConfig{name: name, amwResourceID: parsed.String()})
	}
	// Sort by scope name; the map iteration order is random.
	for i := range scopes {
		for j := i + 1; j < len(scopes); j++ {
			if scopes[i].name > scopes[j].name {
				scopes[i], scopes[j] = scopes[j], scopes[i]
			}
		}
	}
	subscription := scopes[0].amwSubscription()
	for _, s := range scopes[1:] {
		if s.amwSubscription() != subscription {
			return nil, "", fmt.Errorf("alert suppression scopes must share one subscription")
		}
	}
	return scopes, subscription, nil
}

func (c *Controller) Run(ctx context.Context) {
	defer utilruntime.HandleCrash()

	ctx = utils.ContextWithControllerName(ctx, c.name)
	logger := utils.LoggerFromContext(ctx)
	logger = logger.WithValues(utils.LogValues{}.AddControllerName(c.name)...)
	ctx = utils.ContextWithLogger(ctx, logger)

	if !c.enabled() {
		logger.Info("Alert suppression is not configured, controller will not run")
		return
	}

	logger.Info("Starting",
		"pollInterval", c.pollInterval,
		"retireAfter", c.retireAfter,
		"promRuleGroupRG", c.promRuleGroupRG,
		"aprRG", c.aprRG,
		"scopes", len(c.scopes),
	)

	defer c.queue.ShutDown()

	go wait.UntilWithContext(ctx, c.runWorker, time.Second)
	go wait.JitterUntilWithContext(ctx, func(ctx context.Context) { c.queue.Add(reconcileKey) }, c.pollInterval, 0.1, true)

	logger.Info("Started workers")

	<-ctx.Done()
	logger.Info("Shutting down")
}

func (c *Controller) enabled() bool {
	return c.queue != nil
}

func (c *Controller) runWorker(ctx context.Context) {
	for c.processNextWorkItem(ctx) {
	}
}

func (c *Controller) processNextWorkItem(ctx context.Context) bool {
	key, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(key)

	fleetcontrollers.ReconcileTotal.WithLabelValues(c.name).Inc()
	err := c.syncOnce(ctx, key)
	if err == nil {
		c.queue.Forget(key)
		return true
	}

	utilruntime.HandleErrorWithContext(ctx, err, "Error syncing; requeuing for later retry", "objectReference", key)
	c.queue.AddRateLimited(key)

	return true
}

func (c *Controller) syncOnce(ctx context.Context, _ string) error {
	logger := utils.LoggerFromContext(ctx)
	return c.runTask(taskReconcile, func() error {
		// We recover from panics during reconciliation so that alert suppression does
		// not compromise other fleet controllers.
		return recoverPanic(ctx, func() error {
			return c.reconcile(ctx, logger)
		})
	})
}

var errRecoveredPanic = errors.New("recovered from panic")

func recoverPanic(ctx context.Context, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			for _, handler := range utilruntime.PanicHandlers {
				handler(ctx, r)
			}
			err = fmt.Errorf("%w: %v\n%s", errRecoveredPanic, r, debug.Stack())
		}
	}()
	return fn()
}

func (c *Controller) runTask(task string, fn func() error) error {
	start := c.clock.Now()
	err := fn()

	outcome := taskResultSuccess
	if err != nil {
		outcome = taskResultError
		reconcileErrors.WithLabelValues(task, errorClass(err)).Inc()
	}
	reconcileTotal.WithLabelValues(task, outcome).Inc()
	reconcileDuration.WithLabelValues(task).Observe(c.clock.Since(start).Seconds())

	return err
}

// renderedAPRCounters accumulates a reconcile pass's gauge contributions.
type renderedAPRCounters struct {
	// present tracks the names of the controller's alert processing rules
	// that exist in the resource group.
	present map[string]struct{}
	// stuck counts rendered rules that could not be deleted.
	stuck int
}

func (p *renderedAPRCounters) created(name string) { p.present[name] = struct{}{} }
func (p *renderedAPRCounters) deleted(name string) { delete(p.present, name) }

func (p *renderedAPRCounters) publish(c *Controller) {
	actualRules.WithLabelValues(Mechanism, c.subscription).Set(float64(len(p.present)))
	stuckRules.WithLabelValues(Mechanism, c.subscription).Set(float64(p.stuck))
}

// upstreamPromGroupRules is the alert rule set listed from the region's prom
// rule groups for one scope.
type upstreamPromGroupRules map[string]string

// aprRenderState is one reconcile pass's view of the controller's rendered alert
// processing rules.
type aprRenderState struct {
	// actual is the list returned from the aprRG.
	actual map[string]armalertprocessingrules.AlertProcessingRule
	// ownedByEntry indexes actual by the owning catalog entry's identity.
	ownedByEntry map[ownershipKey][]string
	// claimed are the accumulated desired apr calculated during a reconcile pass.
	claimed map[string]struct{}
}

// ownershipKey identifies the catalog entry that owns a rendered rule (scope, alertRule).
type ownershipKey [2]string

func ownershipOf(scope, alertRuleName string) ownershipKey {
	return ownershipKey{strings.ToLower(scope), strings.ToLower(alertRuleName)}
}

// owned returns the names of the rendered apr the catalog entry owns.
func (s *aprRenderState) owned(scope, alertRuleName string) []string {
	return s.ownedByEntry[ownershipOf(scope, alertRuleName)]
}

func (s *aprRenderState) claim(names ...string) {
	for _, name := range names {
		s.claimed[name] = struct{}{}
	}
}

// reconcile is the controller's single reconcile pass.
//
// First, state is retrieved from three sources:
// 1. Prometheus rule group alert rules in the promRuleGroupRG.
// 2. AlertRuleCatalogEntry documents from cosmosdb.
// 3. Alert processing rules from the aprRG.
//
// If state retrieval fails at any point the reconcile pass is abandonded.
//
// Once state is retrieved the following operations are performed:
// 1. Create AlertRuleCatalogEntry documents for new prometheus alert rules.
// 2. Calculate and persist desired state for each AlertRuleCatalogEntry.
// 3. Cleanup orphanced alert processing rules and publish metrics.
func (c *Controller) reconcile(ctx context.Context, logger logr.Logger) error {
	now := c.clock.Now()

	// Retrieve prometheus rule group alert rules from the resource group.
	groups, err := c.promRuleGroups.listByResourceGroup(ctx, c.promRuleGroupRG)
	if err != nil {
		return fmt.Errorf("listing prometheus rule groups: %w", err)
	}
	ruleGroupsHealthy := c.listingIsHealthy(logger, groups)

	promGroupRules := c.upstreamAlertRules(logger, groups)
	for _, scope := range c.scopes {
		catalogRules.WithLabelValues(scope.name).Set(float64(len(promGroupRules[scope.name])))
	}

	// Retrieve AlertRuleCatalogEntry documents from cosmosdb.
	var errs []error
	catalogs := make(map[string][]*fleetapi.AlertRuleCatalogEntry, len(c.scopes))
	for _, scope := range c.scopes {
		entries, err := c.getCatalogEntries(ctx, scope.name)
		if err != nil {
			return fmt.Errorf("listing catalog entries for scope %q: %w", scope.name, err)
		}
		catalogs[scope.name] = entries
	}

	// Retrieve alert processing rule actual state.
	aprs, err := c.aprClient.listByResourceGroup(ctx, c.aprRG)
	if err != nil {
		return fmt.Errorf("listing alert processing rules: %w", err)
	}

	// All inputs are gathered. Create catalog entries for new alert rules.
	for _, scope := range c.scopes {
		errs = append(errs, c.catalogNewRules(ctx, logger, scope.name, catalogs[scope.name], promGroupRules[scope.name])...)
	}

	aprRenderState := &aprRenderState{
		actual:       make(map[string]armalertprocessingrules.AlertProcessingRule),
		claimed:      make(map[string]struct{}),
		ownedByEntry: make(map[ownershipKey][]string),
	}
	aprCounters := &renderedAPRCounters{present: make(map[string]struct{})}
	for _, rule := range aprs {
		if rule.Name != nil && IsOwnedAPR(rule) {
			aprRenderState.actual[*rule.Name] = rule
			key := ownershipOf(deref(rule.Tags[scopeTagKey]), deref(rule.Tags[alertRuleTagKey]))
			aprRenderState.ownedByEntry[key] = append(aprRenderState.ownedByEntry[key], *rule.Name)
			aprCounters.created(*rule.Name)
		}
	}

	for _, scope := range c.scopes {
		entries := catalogs[scope.name]
		promGroupRulesForScope := promGroupRules[scope.name]
		// Listing-health guard: a listing without a single alert rule for a
		// scope or an unhealthy prom group listing is likely a bad listing
		// (RBAC change, misconfigured resource group), so retirement is
		// skipped for the scope this pass.
		canRetire := ruleGroupsHealthy && len(promGroupRulesForScope) > 0
		if !canRetire && len(entries) > 0 {
			logger.Info("No alert rules listed for the scope; skipping retirement this pass",
				"scope", scope.name, "catalogEntries", len(entries))
		}

		for _, entry := range entries {
			if err := validateCatalogEntry(scope.name, entry); err != nil {
				logger.Error(err, "Skipping malformed catalog entry", "scope", scope.name, "resourceID", entry.ResourceID.String())
				// Make sure we don't treat any associated APR resources as orphans.
				aprRenderState.claim(aprRenderState.owned(entry.Status.Scope, entry.Status.AlertRuleName)...)
				// The entry is never converged, so its suppression window
				// series would never be cleaned up; drop it here instead.
				publishSuppressionMetrics(entry.Status.Scope, entry.Status.AlertRuleName, nil, now)
				continue
			}
			actualRuleName, present := promGroupRulesForScope[strings.ToLower(entry.Status.AlertRuleName)]

			missingSince := entry.Status.MissingSince
			switch {
			case present:
				missingSince = nil
			case !canRetire:
				// Leave the absence record untouched until the listing is
				// trustworthy again.
			case missingSince == nil:
				missingSince = &metav1.Time{Time: now}
				logger.Info("Alert rule missing upstream, retiring after the grace period unless it returns",
					"scope", scope.name, "alertRuleName", entry.Status.AlertRuleName, "retireAfter", c.retireAfter)
			case now.Sub(missingSince.Time) >= c.retireAfter:
				if err := c.retireEntry(ctx, logger, entry, aprRenderState, aprCounters); err != nil {
					errs = append(errs, fmt.Errorf("retiring catalog entry %q: %w", entry.ResourceID.String(), err))
				}
				continue
			}

			aprRenderState.claim(aprRenderState.owned(entry.Status.Scope, entry.Status.AlertRuleName)...)
			if err := c.convergeEntry(ctx, logger, entry, missingSince, actualRuleName, aprRenderState, aprCounters); err != nil {
				errs = append(errs, fmt.Errorf("reconciling catalog entry %q: %w", entry.ResourceID.String(), err))
			}
		}
	}

	errs = append(errs, c.removeOrphanAPRs(ctx, logger, aprRenderState, aprCounters)...)
	aprCounters.publish(c)
	return errors.Join(errs...)
}

// upstreamAlertRules attributes the listed rule groups' alert rules to the
// configured scopes. Groups not scoped to a configured workspace are skipped.
//
// Disabled groups and rules are explicitly included, so that suppressions
// are not removed for temporarily disabled rules.
func (c *Controller) upstreamAlertRules(logger logr.Logger, groups []armprometheusrulegroups.PrometheusRuleGroupResource) map[string]upstreamPromGroupRules {
	upstream := make(map[string]upstreamPromGroupRules, len(c.scopes))
	for i := range groups {
		group := &groups[i]
		if group.Name == nil || group.Properties == nil {
			continue
		}
		scope := c.scopeForRuleGroup(*group)
		if scope == "" {
			logger.V(1).Info("The group is not scoped to one of the configured workspaces, skipping", "ruleGroup", *group.Name)
			continue
		}
		if upstream[scope] == nil {
			upstream[scope] = upstreamPromGroupRules{}
		}
		for _, rule := range group.Properties.Rules {
			if rule == nil || rule.Alert == nil || *rule.Alert == "" {
				continue // recording rule
			}
			alertRuleName := *group.Name + "/" + *rule.Alert
			upstream[scope][strings.ToLower(alertRuleName)] = alertRuleName
		}
	}
	return upstream
}

// listingIsHealthy reports whether the listing is trustworthy for
// retirement: every group is well-formed (has a name and properties, and
// is scoped to one of the configured workspaces) and every configured
// scope has at least one group. Otherwise the listing may be incomplete
// or partial, so it cannot prove a rule is gone upstream.
func (c *Controller) listingIsHealthy(logger logr.Logger, groups []armprometheusrulegroups.PrometheusRuleGroupResource) bool {
	var unnamed []int
	var unscoped []string
	scopedGroups := make(map[string]struct{}, len(c.scopes))
	for i := range groups {
		group := &groups[i]
		if group.Name == nil || group.Properties == nil {
			unnamed = append(unnamed, i)
			continue
		}
		scope := c.scopeForRuleGroup(*group)
		if scope == "" {
			unscoped = append(unscoped, *group.Name)
			continue
		}
		scopedGroups[scope] = struct{}{}
	}
	var emptyScopes []string
	for _, scope := range c.scopes {
		if _, ok := scopedGroups[scope.name]; !ok {
			emptyScopes = append(emptyScopes, scope.name)
		}
	}
	if len(unnamed) > 0 || len(unscoped) > 0 || len(emptyScopes) > 0 {
		logger.Error(errors.New("unhealthy prometheus rule group listing"),
			"Skipping retirement this pass: the listing may be incomplete",
			"groups", len(groups),
			"missingNameOrProperties", unnamed,
			"groupsWithoutConfiguredScope", unscoped,
			"scopesWithoutGroups", emptyScopes)
		return false
	}
	return true
}

// validateCatalogEntry checks that a listed catalog entry's stored identity is
// consistent with the scope it was listed under and with its own resource ID.
func validateCatalogEntry(scope string, entry *fleetapi.AlertRuleCatalogEntry) error {
	if entry.Status.Scope != scope {
		return fmt.Errorf("catalog entry scope %q does not match the listed scope %q", entry.Status.Scope, scope)
	}
	want, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceIDString(scope, entry.Status.AlertRuleName)
	if err != nil {
		return fmt.Errorf("catalog entry has an invalid identity: %w", err)
	}
	if !strings.EqualFold(want, entry.ResourceID.String()) {
		return fmt.Errorf("catalog entry identity %q does not match its resource ID", want)
	}
	return nil
}

// catalogNewRules creates the catalog entries of listed alert rules the
// scope's catalog does not hold yet.
func (c *Controller) catalogNewRules(ctx context.Context, logger logr.Logger, scope string, entries []*fleetapi.AlertRuleCatalogEntry, rules upstreamPromGroupRules) []error {
	cataloged := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		cataloged[strings.ToLower(entry.Status.AlertRuleName)] = struct{}{}
	}
	var errs []error
	for key, alertRuleName := range rules {
		if _, ok := cataloged[key]; ok {
			continue
		}
		entry, err := fleetapihelpers.ToAlertRuleCatalogEntry(scope, alertRuleName)
		if err != nil {
			// The name comes from upstream and cannot be encoded as a
			// catalog entry; it stays unsuppressible. This is not a
			// transient failure, so it does not fail the pass.
			logger.Error(err, "Skipping alert rule that cannot be cataloged", "scope", scope, "alertRuleName", alertRuleName)
			continue
		}
		_, err = c.fleetDBClient.AlertRuleCatalogEntries(scope).Create(ctx, entry, nil)
		switch {
		case err == nil:
			logger.Info("Cataloged alert rule", "scope", scope, "alertRuleName", alertRuleName)
		case cosmosstorageutils.IsConflictError(err):
			logger.V(1).Info("Catalog entry already exists, retrying next pass", "scope", scope, "alertRuleName", alertRuleName)
		default:
			errs = append(errs, fmt.Errorf("cataloging alert rule %q in scope %q: %w", alertRuleName, scope, utils.TrackError(err)))
		}
	}
	return errs
}

func (c *Controller) getCatalogEntries(ctx context.Context, scope string) ([]*fleetapi.AlertRuleCatalogEntry, error) {
	iterator, err := c.fleetDBClient.AlertRuleCatalogEntries(scope).List(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("listing catalog entries for scope %q: %w", scope, utils.TrackError(err))
	}
	var entries []*fleetapi.AlertRuleCatalogEntry
	for _, entry := range iterator.Items(ctx) {
		if entry != nil && entry.ResourceID != nil {
			entries = append(entries, entry)
		}
	}
	if err := iterator.GetError(); err != nil {
		return nil, fmt.Errorf("listing catalog entries for scope %q: %w", scope, utils.TrackError(err))
	}
	return entries, nil
}

// retireEntry cleans up state for an AlertRuleCatalogEntry that no longer
// has a matching prom group rule (e.g. the upstream rule was deleted as
// part of a deployment).
func (c *Controller) retireEntry(ctx context.Context, logger logr.Logger, entry *fleetapi.AlertRuleCatalogEntry, state *aprRenderState, counters *renderedAPRCounters) error {
	logger.Info("Alert rule missing upstream past the grace period, retiring catalog entry",
		"scope", entry.Status.Scope, "alertRuleName", entry.Status.AlertRuleName)

	names := state.owned(entry.Status.Scope, entry.Status.AlertRuleName)
	state.claim(names...)
	if err := c.deleteAPRs(ctx, names, counters); err != nil {
		return fmt.Errorf("deleting rendered rules: %w", err)
	}
	if err := c.fleetDBClient.AlertRuleCatalogEntries(entry.Status.Scope).Delete(ctx, entry.ResourceID.Name); err != nil {
		return fmt.Errorf("deleting catalog entry: %w", utils.TrackError(err))
	}
	publishSuppressionMetrics(entry.Status.Scope, entry.Status.AlertRuleName, nil, c.clock.Now())
	return nil
}

// convergeEntry renders one entry's current suppression declaration into
// actual alert processing rule resources.
//
// Rules are created when an operator has set a suppression on a rule and
// the end of the suppression's window is in the future.  This means rules
// are created as soon as the suppression is applied.
//
// Rules are deleted when:
// 1. The operator cleared the suppresson on an alert rule.
// 2. The end of a suppression's window is in the past.
//
// Note that alert processing rules have a limit of 5 filter values. Greater
// than 5 filter values requires sharding the suppression amongst multiple
// alert processing rules. This means that suppressions can also be created
// when filters are added, or deleted when filters are removed.
//
// Desired state for existing rules is hashed and checked against actual
// on every pass, updating the alert processing rule resource if there's
// a change.
//
// Finally the ObservedGeneration is updated and the catalog entry is
// persisted to cosmosdb.
func (c *Controller) convergeEntry(ctx context.Context, logger logr.Logger, entry *fleetapi.AlertRuleCatalogEntry, missingSince *metav1.Time, actualRuleName string, state *aprRenderState, counters *renderedAPRCounters) error {
	updated := entry.DeepCopy()
	updated.Status.MissingSince = missingSince
	scope, alertRuleName := entry.Status.Scope, entry.Status.AlertRuleName

	// We must account for a case-only change to the alert rule name.
	if actualRuleName != "" && actualRuleName != alertRuleName {
		logger.Info("Alert rule spelling changed upstream, refreshing entry",
			"scope", scope, "stored", alertRuleName, "upstream", actualRuleName)
		// Drop the series published under the old spelling.
		publishSuppressionMetrics(scope, alertRuleName, nil, c.clock.Now())
		alertRuleName = actualRuleName
		updated.Status.AlertRuleName = actualRuleName
	}

	suppression := entry.Suppression

	publishSuppressionMetrics(scope, alertRuleName, suppression, c.clock.Now())

	switch {
	case suppression == nil:
		// Cleared: remove the entry's rendered rules, per the Azure listing.
		if err := c.deleteAPRs(ctx, state.owned(scope, alertRuleName), counters); err != nil {
			return fmt.Errorf("deleting rendered rules: %w", err)
		}
		updated.Status.RenderedAPRs = nil
		setRenderedCondition(updated, c.clock.Now(), metav1.ConditionFalse, "NotDeclared",
			"No suppression is declared for the alert rule.")

	case WindowEnded(c.clock.Now(), suppression.End.Time):
		if err := c.deleteAPRs(ctx, state.owned(scope, alertRuleName), counters); err != nil {
			return fmt.Errorf("deleting rendered rules: %w", err)
		}
		updated.Status.RenderedAPRs = nil
		setRenderedCondition(updated, c.clock.Now(), metav1.ConditionFalse, "WindowEnded",
			"Suppression window has ended; no alert processing rules are rendered.")

	default:
		amwResourceID := c.amwForScope(scope)
		if amwResourceID == "" {
			// The scope was deconfigured after the suppression was
			// written. Only configured scopes are listed, so this is
			// defensive; leave the entry dirty.
			logger.Info("Suppressing scope is no longer configured, skipping entry",
				"scope", scope, "alertRuleName", alertRuleName)
			return nil
		}
		desired := DesiredAPRRules(scope, alertRuleName, suppression, amwResourceID)
		for name := range desired {
			state.claim(name)
		}
		rendered, converged, err := c.renderAPRs(ctx, desired, state, counters)
		if err != nil || !converged {
			failed := entry.DeepCopy()
			failed.Status.MissingSince = missingSince
			failed.Status.AlertRuleName = alertRuleName
			setRenderedCondition(failed, c.clock.Now(), metav1.ConditionFalse, "RenderFailed",
				"Rendering the suppression into alert processing rules failed.")
			if persistErr := c.persistCatalogEntry(ctx, logger, entry, failed); persistErr != nil {
				logger.Error(persistErr, "Failed to report render failure on the catalog entry",
					"scope", scope, "alertRuleName", alertRuleName)
			}
			if err != nil {
				return fmt.Errorf("rendering alert processing rules: %w", err)
			}
			return errors.New("rendered alert processing rules do not match the desired state")
		}
		// Removing filters from a suppression can result in fewer desired
		// alert processing rules, which are deleted here.
		var stale []string
		for _, name := range state.owned(scope, alertRuleName) {
			if _, ok := desired[name]; !ok {
				stale = append(stale, name)
			}
		}
		if err := c.deleteAPRs(ctx, stale, counters); err != nil {
			return fmt.Errorf("deleting stale rendered rules: %w", err)
		}
		updated.Status.RenderedAPRs = rendered
		setRenderedCondition(updated, c.clock.Now(), metav1.ConditionTrue, "Rendered",
			"Suppression is rendered into alert processing rules, which enforce its window.")
	}

	updated.Status.ObservedGeneration = entry.Generation
	return c.persistCatalogEntry(ctx, logger, entry, updated)
}

func (c *Controller) renderAPRs(ctx context.Context, desired map[string]armalertprocessingrules.AlertProcessingRule, state *aprRenderState, counters *renderedAPRCounters) (names []string, converged bool, err error) {
	names = make([]string, 0, len(desired))
	converged = true
	var errs []error
	for name, want := range desired {
		names = append(names, name)
		if actual, ok := state.actual[name]; ok && APRConfigHash(actual) == APRConfigHash(want) {
			continue
		}
		created, createErr := c.aprClient.createOrUpdate(ctx, c.aprRG, want)
		if createErr != nil {
			errs = append(errs, fmt.Errorf("rendering alert processing rule %q: %w", name, createErr))
			converged = false
			continue
		}
		counters.created(name)
		if APRConfigHash(created) != APRConfigHash(want) {
			converged = false
		}
	}
	sort.Strings(names)
	return names, converged, errors.Join(errs...)
}

func (c *Controller) deleteAPRs(ctx context.Context, names []string, counters *renderedAPRCounters) error {
	var errs []error
	for _, name := range names {
		err := c.aprClient.delete(ctx, c.aprRG, name)
		if err != nil {
			counters.stuck++
			errs = append(errs, fmt.Errorf("deleting alert processing rule %q: %w", name, err))
			continue
		}
		counters.deleted(name)
	}
	return errors.Join(errs...)
}

// removeOrphanAPRs deletes the controller's rendered alert processing
// rules that no surviving catalog entry claims. This should not happen
// except for AlertRuleCatalogEntry documents deleted out-of-band.
func (c *Controller) removeOrphanAPRs(ctx context.Context, logger logr.Logger, state *aprRenderState, counters *renderedAPRCounters) []error {
	var errs []error
	for name := range state.actual {
		if _, ok := state.claimed[name]; ok {
			continue
		}
		if err := c.aprClient.delete(ctx, c.aprRG, name); err != nil {
			counters.stuck++
			errs = append(errs, fmt.Errorf("deleting orphaned alert processing rule %q: %w", name, err))
			continue
		}
		counters.deleted(name)
		logger.Info("Deleted orphaned alert processing rule", "rule", name)
	}
	return errs
}

// scopeForRuleGroup returns the rule group's AMW scope. A Prometheus rule
// group targets exactly one workspace, so at most one configured scope
// can match.
func (c *Controller) scopeForRuleGroup(group armprometheusrulegroups.PrometheusRuleGroupResource) string {
	for _, scopeID := range group.Properties.Scopes {
		if scopeID == nil {
			continue
		}
		for _, scope := range c.scopes {
			if strings.EqualFold(scope.amwResourceID, *scopeID) {
				return scope.name
			}
		}
	}
	return ""
}

func (c *Controller) amwForScope(scope string) string {
	for _, s := range c.scopes {
		if s.name == scope {
			return s.amwResourceID
		}
	}
	return ""
}

func setRenderedCondition(entry *fleetapi.AlertRuleCatalogEntry, now time.Time, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&entry.Status.Conditions, metav1.Condition{
		Type:               fleetapi.ConditionTypeAlertSuppressionRendered,
		ObservedGeneration: entry.Generation,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.NewTime(now),
	})
}

func (c *Controller) persistCatalogEntry(ctx context.Context, logger logr.Logger, entry, updated *fleetapi.AlertRuleCatalogEntry) error {
	if !controllerutils.NeedsUpdate(entry, updated) {
		return nil
	}
	if _, err := c.fleetDBClient.AlertRuleCatalogEntries(updated.Status.Scope).Replace(ctx, updated, nil); err != nil {
		if isConcurrencyConflict(err) {
			logger.Info("Suppression changed while reconciling, skipping entry for this cycle",
				"scope", updated.Status.Scope, "alertRuleName", updated.Status.AlertRuleName)
			return nil
		}
		return utils.TrackError(fmt.Errorf("updating catalog entry: %w", err))
	}
	return nil
}

func isConcurrencyConflict(err error) bool {
	return cosmosstorageutils.IsConflictError(err) || cosmosstorageutils.IsPreconditionFailedError(err)
}
