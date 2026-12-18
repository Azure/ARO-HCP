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

package status

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/statusutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
)

// newTestExternalAuthForAggregator builds a minimal
// ExternalAuth suitable for the aggregator tests.
func newTestExternalAuthForAggregator(opts ...func(*coreapi.ExternalAuth)) *coreapi.ExternalAuth {
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + statusutils.TestSubscriptionID +
			"/resourceGroups/" + statusutils.TestResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + statusutils.TestClusterName +
			"/externalAuths/" + statusutils.TestExternalAuthName,
	))
	ea := &coreapi.ExternalAuth{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
		ProxyResource: coreapi.ProxyResource{
			Resource: coreapi.Resource{
				ID:   resourceID,
				Name: statusutils.TestExternalAuthName,
				Type: resourceID.ResourceType.String(),
			},
		},
	}
	for _, opt := range opts {
		opt(ea)
	}
	return ea
}

func TestExternalAuthDegradedAggregator_SyncOnce(t *testing.T) {
	parentResourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + statusutils.TestSubscriptionID +
			"/resourceGroups/" + statusutils.TestResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + statusutils.TestClusterName +
			"/externalAuths/" + statusutils.TestExternalAuthName,
	))
	parentClusterID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + statusutils.TestSubscriptionID +
			"/resourceGroups/" + statusutils.TestResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + statusutils.TestClusterName,
	))

	thirtySecondInertia := statusutils.MustNewInertia(30 * time.Second).Inertia
	fiveMinuteOverrideInertia := statusutils.MustNewInertia(
		30*time.Second,
		statusutils.InertiaController{ControllerNameMatcher: regexp.MustCompile(`^SlowController$`), Duration: 5 * time.Minute},
	).Inertia

	// Collision-safe external-auth desire source names: source prefix + the
	// desire's full lowercased resource ID (see CollectDegradedConditions).
	eaApplyName := statusutils.ApplyDesireSourcePrefix + kubeapplierapihelpers.ToExternalAuthScopedApplyDesireResourceIDString(
		statusutils.TestSubscriptionID, statusutils.TestResourceGroupName, statusutils.TestClusterName, statusutils.TestExternalAuthName, "ea-apply")
	eaReadName := statusutils.ReadDesireSourcePrefix + kubeapplierapihelpers.ToExternalAuthScopedReadDesireResourceIDString(
		statusutils.TestSubscriptionID, statusutils.TestResourceGroupName, statusutils.TestClusterName, statusutils.TestExternalAuthName, "ea-read")
	eaNoneName := statusutils.ApplyDesireSourcePrefix + kubeapplierapihelpers.ToExternalAuthScopedApplyDesireResourceIDString(
		statusutils.TestSubscriptionID, statusutils.TestResourceGroupName, statusutils.TestClusterName, statusutils.TestExternalAuthName, "ea-none")

	// A degraded ApplyDesire nested below another resource under this external
	// auth: ListForExternalAuth still returns it, but its immediate parent is
	// not the ExternalAuth, so the aggregator must drop it.
	deeplyNestedApplyDesire := &kubeapplierapi.ApplyDesire{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: metadataapi.Must(azcorearm.ParseResourceID(
			parentResourceID.String() + "/nested/child/" + kubeapplierapi.ApplyDesireResourceTypeName + "/deep-apply"))},
		Status: kubeapplierapi.ApplyDesireStatus{Conditions: []metav1.Condition{
			statusutils.DegradedConditionAged(metav1.ConditionTrue, "Failed", "deep boom", 1*time.Minute),
		}},
	}

	tests := []struct {
		name string

		controllers []*coreapi.Controller
		// applyDesires / readDesires are exposed to the aggregator via
		// slice-backed listers; only their Degraded=True external-auth-scoped
		// entries directly under THIS external auth should be folded in.
		applyDesires []*kubeapplierapi.ApplyDesire
		readDesires  []*kubeapplierapi.ReadDesire
		inertia      statusutils.Inertia
		// initialConditions, if set, is layered onto the external auth before
		// SyncOnce runs.
		initialConditions []metav1.Condition

		expectStatus  metav1.ConditionStatus
		expectReason  string
		expectMessage string
	}{
		{
			name:          "no controllers under the external auth -> False/AsExpected (all healthy)",
			controllers:   nil,
			inertia:       thirtySecondInertia,
			expectStatus:  metav1.ConditionFalse,
			expectReason:  "AsExpected",
			expectMessage: "All is well",
		},
		{
			name: "all controllers healthy -> no degraded sources -> False/AsExpected",
			controllers: []*coreapi.Controller{
				statusutils.ControllerUnder(parentResourceID, "AController", metav1.ConditionFalse, "NoErrors", "fine", 1*time.Minute),
			},
			inertia: thirtySecondInertia,
			// Healthy controllers are not emitted as sources, so UnionCondition
			// sees zero sources and reports the good default (False/AsExpected).
			expectStatus:  metav1.ConditionFalse,
			expectReason:  "AsExpected",
			expectMessage: "All is well",
		},
		{
			name: "bad controller within 30s inertia stays hidden",
			controllers: []*coreapi.Controller{
				statusutils.ControllerUnder(parentResourceID, "AController", metav1.ConditionTrue, "Failed", "boom", 5*time.Second),
			},
			inertia:       thirtySecondInertia,
			expectStatus:  metav1.ConditionFalse,
			expectReason:  "AsExpected",
			expectMessage: "AController: boom",
		},
		{
			name: "bad controller past 30s inertia flips aggregate",
			controllers: []*coreapi.Controller{
				statusutils.ControllerUnder(parentResourceID, "AController", metav1.ConditionTrue, "Failed", "boom", 1*time.Minute),
			},
			inertia:       thirtySecondInertia,
			expectStatus:  metav1.ConditionTrue,
			expectReason:  "AController_Failed",
			expectMessage: "AController: boom",
		},
		{
			name: "per-controller override delays SlowController",
			controllers: []*coreapi.Controller{
				statusutils.ControllerUnder(parentResourceID, "SlowController", metav1.ConditionTrue, "Failed", "settling", 2*time.Minute),
			},
			inertia:       fiveMinuteOverrideInertia,
			expectStatus:  metav1.ConditionFalse,
			expectReason:  "AsExpected",
			expectMessage: "SlowController: settling",
		},
		{
			name: "per-controller override: SlowController past 5m flips",
			controllers: []*coreapi.Controller{
				statusutils.ControllerUnder(parentResourceID, "SlowController", metav1.ConditionTrue, "Failed", "stuck", 6*time.Minute),
			},
			inertia:       fiveMinuteOverrideInertia,
			expectStatus:  metav1.ConditionTrue,
			expectReason:  "SlowController_Failed",
			expectMessage: "SlowController: stuck",
		},
		{
			name: "nil inertia propagates immediately",
			controllers: []*coreapi.Controller{
				statusutils.ControllerUnder(parentResourceID, "AController", metav1.ConditionTrue, "Failed", "boom", 1*time.Second),
			},
			inertia:       nil,
			expectStatus:  metav1.ConditionTrue,
			expectReason:  "AController_Failed",
			expectMessage: "AController: boom",
		},
		{
			name: "no-op when conditions unchanged",
			controllers: []*coreapi.Controller{
				statusutils.ControllerUnder(parentResourceID, "AController", metav1.ConditionFalse, "NoErrors", "fine", 1*time.Minute),
			},
			inertia: thirtySecondInertia,
			// The single healthy controller yields zero sources -> False/AsExpected;
			// pre-seeding that exercises the no-op (skip Replace) path.
			initialConditions: []metav1.Condition{
				{
					Type:    statusutils.DegradedConditionType,
					Status:  metav1.ConditionFalse,
					Reason:  "AsExpected",
					Message: "All is well",
				},
			},
			expectStatus:  metav1.ConditionFalse,
			expectReason:  "AsExpected",
			expectMessage: "All is well",
		},
		{
			name: "degraded external-auth-scoped ApplyDesire past inertia flips the external auth",
			controllers: []*coreapi.Controller{
				statusutils.ControllerUnder(parentResourceID, "AController", metav1.ConditionFalse, "NoErrors", "fine", 1*time.Minute),
			},
			applyDesires: []*kubeapplierapi.ApplyDesire{
				statusutils.ExternalAuthScopedApplyDesireUnder(parentClusterID, statusutils.TestExternalAuthName, "ea-apply",
					statusutils.DegradedConditionAged(metav1.ConditionTrue, "Failed", "boom", 1*time.Minute)),
			},
			inertia:      thirtySecondInertia,
			expectStatus: metav1.ConditionTrue,
			// Named by full canonical resource ID; healthy controller omitted from the bad path.
			expectReason:  eaApplyName + "_Failed",
			expectMessage: eaApplyName + ": boom",
		},
		{
			name: "degraded external-auth-scoped ReadDesire past inertia flips the external auth",
			controllers: []*coreapi.Controller{
				statusutils.ControllerUnder(parentResourceID, "AController", metav1.ConditionFalse, "NoErrors", "fine", 1*time.Minute),
			},
			readDesires: []*kubeapplierapi.ReadDesire{
				statusutils.ExternalAuthScopedReadDesireUnder(parentClusterID, statusutils.TestExternalAuthName, "ea-read",
					statusutils.DegradedConditionAged(metav1.ConditionTrue, "Failed", "kaboom", 1*time.Minute)),
			},
			inertia:       thirtySecondInertia,
			expectStatus:  metav1.ConditionTrue,
			expectReason:  eaReadName + "_Failed",
			expectMessage: eaReadName + ": kaboom",
		},
		{
			name: "degraded external-auth-scoped ApplyDesire within inertia is hidden but surfaced in the message",
			applyDesires: []*kubeapplierapi.ApplyDesire{
				statusutils.ExternalAuthScopedApplyDesireUnder(parentClusterID, statusutils.TestExternalAuthName, "ea-apply",
					statusutils.DegradedConditionAged(metav1.ConditionTrue, "Failed", "boom", 5*time.Second)),
			},
			inertia:       thirtySecondInertia,
			expectStatus:  metav1.ConditionFalse,
			expectReason:  "AsExpected",
			expectMessage: eaApplyName + ": boom",
		},
		{
			name: "healthy external-auth-scoped desires leave the external auth not degraded",
			controllers: []*coreapi.Controller{
				statusutils.ControllerUnder(parentResourceID, "AController", metav1.ConditionFalse, "NoErrors", "fine", 1*time.Minute),
			},
			applyDesires: []*kubeapplierapi.ApplyDesire{
				statusutils.ExternalAuthScopedApplyDesireUnder(parentClusterID, statusutils.TestExternalAuthName, "ea-apply",
					statusutils.DegradedConditionAged(metav1.ConditionFalse, "NoErrors", "applied", 1*time.Minute)),
			},
			readDesires: []*kubeapplierapi.ReadDesire{
				statusutils.ExternalAuthScopedReadDesireUnder(parentClusterID, statusutils.TestExternalAuthName, "ea-read",
					statusutils.DegradedConditionAged(metav1.ConditionFalse, "NoErrors", "read", 1*time.Minute)),
			},
			inertia: thirtySecondInertia,
			// Healthy desires are not emitted as sources, so the aggregate keeps
			// the good default.
			expectStatus:  metav1.ConditionFalse,
			expectReason:  "AsExpected",
			expectMessage: "All is well",
		},
		{
			name: "degraded desires not directly under this external auth are ignored",
			controllers: []*coreapi.Controller{
				statusutils.ControllerUnder(parentResourceID, "AController", metav1.ConditionFalse, "NoErrors", "fine", 1*time.Minute),
			},
			applyDesires: []*kubeapplierapi.ApplyDesire{
				// Cluster-scoped desire -> not returned by ListForExternalAuth.
				statusutils.ApplyDesireUnder(parentClusterID, "cluster-apply",
					statusutils.DegradedConditionAged(metav1.ConditionTrue, "Failed", "cluster boom", 1*time.Minute)),
				// Node-pool-scoped desire -> not returned by ListForExternalAuth.
				statusutils.NodePoolScopedApplyDesireUnder(parentClusterID, statusutils.TestNodePoolName, "np-apply",
					statusutils.DegradedConditionAged(metav1.ConditionTrue, "Failed", "node pool boom", 1*time.Minute)),
				// A different external auth's desire -> not returned by ListForExternalAuth.
				statusutils.ExternalAuthScopedApplyDesireUnder(parentClusterID, "other-externalauth", "other-apply",
					statusutils.DegradedConditionAged(metav1.ConditionTrue, "Failed", "other boom", 1*time.Minute)),
				// Nested below this external auth -> returned by ListForExternalAuth,
				// but dropped because the ExternalAuth is not its immediate parent.
				deeplyNestedApplyDesire,
			},
			readDesires: []*kubeapplierapi.ReadDesire{
				statusutils.ReadDesireUnder(parentClusterID, "cluster-read",
					statusutils.DegradedConditionAged(metav1.ConditionTrue, "Failed", "cluster boom", 1*time.Minute)),
				statusutils.ExternalAuthScopedReadDesireUnder(parentClusterID, "other-externalauth", "other-read",
					statusutils.DegradedConditionAged(metav1.ConditionTrue, "Failed", "other boom", 1*time.Minute)),
			},
			inertia: thirtySecondInertia,
			// None of the seeded desires sit directly under this external auth,
			// and the controller is healthy, so there are no sources.
			expectStatus:  metav1.ConditionFalse,
			expectReason:  "AsExpected",
			expectMessage: "All is well",
		},
		{
			name: "healthy external-auth desire omitted; condition-less external-auth desire synthesized alongside a degraded controller",
			controllers: []*coreapi.Controller{
				statusutils.ControllerUnder(parentResourceID, "AController", metav1.ConditionTrue, "Failed", "boom", 1*time.Minute),
			},
			applyDesires: []*kubeapplierapi.ApplyDesire{
				// Degraded=False -> healthy -> omitted.
				statusutils.ExternalAuthScopedApplyDesireUnder(parentClusterID, statusutils.TestExternalAuthName, "ea-ok",
					statusutils.DegradedConditionAged(metav1.ConditionFalse, "NoErrors", "all good", 1*time.Minute)),
				// No Degraded condition -> synthesized as degraded, like controllers.
				statusutils.ExternalAuthScopedApplyDesireUnder(parentClusterID, statusutils.TestExternalAuthName, "ea-none"),
			},
			inertia:      thirtySecondInertia,
			expectStatus: metav1.ConditionTrue,
			// The degraded controller (past inertia) drives the flip; the bad path
			// enumerates all bad sources, so the synthesized condition-less desire is
			// reported too. The healthy ea-ok desire is omitted. Sorted by source
			// name: "AController" < "applydesire/...".
			expectReason:  "AController_Failed::" + eaNoneName + "_MissingDegradedCondition",
			expectMessage: "AController: boom\n" + eaNoneName + ": has not reported a Degraded condition",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			existing := newTestExternalAuthForAggregator(func(ea *coreapi.ExternalAuth) {
				if len(tc.initialConditions) > 0 {
					ea.Status.Conditions = append([]metav1.Condition{}, tc.initialConditions...)
				}
			})
			parentCluster := &coreapi.Cluster{
				CosmosMetadata: coreapi.CosmosMetadata{
					ResourceID:   parentClusterID,
					PartitionKey: strings.ToLower(parentClusterID.SubscriptionID),
				},
				TrackedResource: coreapi.TrackedResource{
					Resource: coreapi.Resource{ID: parentClusterID, Name: statusutils.TestClusterName, Type: parentClusterID.ResourceType.String()},
				},
			}

			seed := []any{parentCluster, existing}
			for _, ctrl := range tc.controllers {
				seed = append(seed, ctrl)
			}
			mockDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, seed)
			require.NoError(t, err)

			clock := clocktesting.NewFakePassiveClock(statusutils.FixedNow)
			syncer := &externalAuthDegradedAggregator{
				externalAuthLister: &corelistertesting.DBExternalAuthLister{ResourcesDBClient: mockDB},
				controllerLister:   &corelistertesting.DBControllerLister{ResourcesDBClient: mockDB},
				resourcesDBClient:  mockDB,
				inertia:            tc.inertia,
				clock:              clock,
				firstObservedBad:   statusutils.NewFirstObservedBadCache(clock),
				applyDesireLister:  &kubeapplierlistertesting.SliceApplyDesireLister{Desires: tc.applyDesires},
				readDesireLister:   &kubeapplierlistertesting.SliceReadDesireLister{Desires: tc.readDesires},
			}

			err = syncer.SyncOnce(ctx, controllerutils.HCPExternalAuthKey{
				SubscriptionID:      statusutils.TestSubscriptionID,
				ResourceGroupName:   statusutils.TestResourceGroupName,
				HCPClusterName:      statusutils.TestClusterName,
				HCPExternalAuthName: statusutils.TestExternalAuthName,
			})
			require.NoError(t, err)

			updated, err := mockDB.HCPClusters(statusutils.TestSubscriptionID, statusutils.TestResourceGroupName).ExternalAuth(statusutils.TestClusterName).Get(ctx, statusutils.TestExternalAuthName)
			require.NoError(t, err)

			cond := apimeta.FindStatusCondition(updated.Status.Conditions, statusutils.DegradedConditionType)
			require.NotNil(t, cond, "aggregator must set the Degraded condition on the external auth")
			assert.Equal(t, tc.expectStatus, cond.Status, "status")
			assert.Equal(t, tc.expectReason, cond.Reason, "reason")
			assert.Equal(t, tc.expectMessage, cond.Message, "message")
		})
	}
}
