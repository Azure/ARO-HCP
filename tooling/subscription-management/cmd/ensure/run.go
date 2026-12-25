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

package ensure

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"

	"github.com/Azure/ARO-HCP/tooling/subscription-management/pkg/access"
	"github.com/Azure/ARO-HCP/tooling/subscription-management/pkg/pim"
)

type clientFactory func(subscriptionID string) (access.Client, pim.Client, error)

// tally counts the subscriptions by result.
type tally struct {
	ok, failed, incomplete, pending int
}

// Run ensures the access of every subscription and logs one entry per
// subscription. It fails when any subscription failed or is incomplete, and, in
// a dry run, when changes are pending.
func (o *Options) Run(ctx context.Context) error {
	logger := logr.FromContextOrDiscard(ctx)
	start := time.Now().UTC()
	labels := make([]string, len(o.grants))
	for i, grant := range o.grants {
		labels[i] = grant.Label
	}
	logger.Info("ensuring subscription access", "subscriptions", len(o.subscriptions), "dryRun", o.dryRun,
		"direct", labels,
		"pimEligible", map[string]any{"group": o.groupID, "role": "Owner", "duration": o.duration, "renew": o.renew})

	var t tally
	for _, subscription := range o.subscriptions {
		o.processSubscription(ctx, logger.WithValues("subscription", subscription.ID, "name", subscription.Name), subscription, start, &t)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}

	logger.Info("subscription access run completed", "ok", t.ok, "failed", t.failed, "incomplete", t.incomplete, "pending", t.pending, "dryRun", o.dryRun)
	if t.failed > 0 || t.incomplete > 0 || t.pending > 0 {
		return fmt.Errorf("%d failed, %d incomplete, %d with pending changes", t.failed, t.incomplete, t.pending)
	}
	return nil
}

func (o *Options) processSubscription(ctx context.Context, logger logr.Logger, subscription Subscription, start time.Time, t *tally) {
	accessClient, pimClient, err := o.newClients(subscription.ID)
	if err != nil {
		logger.Error(err, "subscription failed", "stage", "clients")
		t.failed++
		return
	}

	// Direct access first: if it cannot be ensured the subscription is skipped,
	// so a failed run never leaves PIM as the only way to Owner.
	outcomes, err := access.Ensure(ctx, accessClient, subscription.ID, o.grants, o.dryRun)
	if err != nil {
		logger.Error(err, "subscription failed", "stage", "direct access")
		t.failed++
		return
	}
	changes, blocked, changed := summarize(outcomes, o.dryRun)
	if len(blocked) > 0 {
		// Azure allows one assignment per principal, role and scope, so a PIM
		// activation or time-bound assignment of the same role blocks the direct
		// one. Leave the eligibility alone: a renewal makes PIM remove the
		// group's permanent Owner, which must not happen while a fallback Owner
		// is only temporary. Resolve the blocking assignment and rerun.
		values := []any{"access", "incomplete", "blocked", blocked, "eligibility", "skipped: direct access incomplete"}
		if len(changes) > 0 {
			values = append(values, "changes", changes)
		}
		logger.Info("subscription ensured", values...)
		t.incomplete++
		return
	}

	groupOwner, err := access.Observe(ctx, accessClient, subscription.ID, access.Grant{PrincipalID: o.groupID, RoleID: access.OwnerRoleID})
	if err != nil {
		logger.Error(err, "subscription failed", "stage", "group Owner lookup")
		t.failed++
		return
	}

	result, err := pim.Ensure(ctx, pimClient, subscription.ID, pim.Options{
		GroupID:  o.groupID,
		RoleID:   access.OwnerRoleID,
		Reason:   o.reason,
		Duration: o.duration,
		Start:    start,
		Renew:    o.renew,
		DryRun:   o.dryRun,
	})
	if err != nil {
		logger.Error(err, "subscription failed", "stage", "eligibility")
		t.failed++
		return
	}

	eligibility := "already eligible"
	switch {
	case result.Action == pim.ActionNone:
	case o.dryRun:
		eligibility = "would " + result.Action.String()
		changed = true
	default:
		eligibility = "granted (" + result.Action.String() + ")"
	}
	// A subscription is either converged (or was converged by this run) or, in
	// a dry run, has changes pending; never both.
	if o.dryRun && changed {
		t.pending++
	} else {
		t.ok++
	}

	eligibleUntil := result.Current
	if result.Applied {
		eligibleUntil = result.Granted
	}
	values := []any{"access", "ok", "eligibility", eligibility, "eligibleUntil", formatEnd(eligibleUntil)}
	if len(changes) > 0 {
		values = append(values, "changes", changes)
	}
	if groupOwner == access.StateDirect {
		if result.Action == pim.ActionExtend {
			values = append(values, "note", "group has a permanent Owner, which this renewal removes")
		} else {
			values = append(values, "note", "group still has a permanent Owner")
		}
	}
	logger.Info("subscription ensured", values...)
}

// summarize describes the changes made (or, in a dry run, pending), lists the
// blocked grants, and reports whether a dry run would change anything.
func summarize(outcomes []access.Outcome, dryRun bool) (changes, blocked []string, changed bool) {
	for _, outcome := range outcomes {
		label := outcome.Grant.Label
		was := ""
		if outcome.State == access.StateActivated || outcome.State == access.StateConditioned {
			was = "was " + outcome.State.String()
		}
		switch outcome.Action {
		case access.ActionAdd:
			changed = true
			changes = append(changes, "+"+label+annotate(dryRun, "would add", was))
		case access.ActionUncondition:
			changed = true
			text := "unconditioned"
			if dryRun {
				text = "would uncondition"
			}
			changes = append(changes, "~"+label+"("+text+")")
		case access.ActionBlocked:
			blocked = append(blocked, label+"("+outcome.State.String()+")")
		}
	}
	return changes, blocked, changed
}

func annotate(dryRun bool, dryRunText, was string) string {
	switch {
	case dryRun && was != "":
		return "(" + dryRunText + "; " + was + ")"
	case dryRun:
		return "(" + dryRunText + ")"
	case was != "":
		return "(" + was + ")"
	}
	return ""
}

func formatEnd(e *pim.Eligibility) string {
	if e == nil {
		return ""
	}
	if e.End == nil {
		return "never"
	}
	return e.End.Format(time.DateOnly)
}
