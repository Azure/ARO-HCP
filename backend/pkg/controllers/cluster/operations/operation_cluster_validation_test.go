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

package operations

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v2"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v6"
	azurecheckaccessv2client "github.com/Azure/checkaccess-v2-go-sdk/client"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/azure/cachedreader"
	azureclient "github.com/Azure/ARO-HCP/backend/pkg/azure/client"
	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	operationtesting "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils/operationtesting"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/validationutils"
	"github.com/Azure/ARO-HCP/internal/azure"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestClusterCreatePermissionClassification(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		inconclusive, otherFailure    bool
		deny, managed, retry, expired bool
		newLeader                     bool
		staleDeny                     bool
		missingNSGChecks              int
		lateJoinFailure               bool
		additionalOperators           []azure.ClusterOperatorIdentifier
		firstCheckDelay               time.Duration
		beforeCommit                  func(*coreapi.Cluster, *coreapi.Operation)
		shortageOperationID           string
		shortageBeforeWrite           bool
		shortageDuringWrite           bool
		want                          coreapi.OperationFailureClass
	}{
		{name: "confirmed missing customer grant", want: coreapi.OperationFailureClassCustomer},
		{name: "controller and file storage both missing join on the same table", additionalOperators: []azure.ClusterOperatorIdentifier{azure.ClusterOperatorIdentifierFileCSIDriver}, want: coreapi.OperationFailureClassUnknown},
		{name: "NSG fixed after eight minutes with join missing throughout", missingNSGChecks: 6, want: coreapi.OperationFailureClassCustomer},
		{name: "NSG still missing at failure", missingNSGChecks: 8, want: coreapi.OperationFailureClassUnknown},
		{name: "join first fails when NSG is fixed", missingNSGChecks: 6, lateJoinFailure: true, want: coreapi.OperationFailureClassUnknown},
		{name: "grace expires at the persisted condition's precision", firstCheckDelay: 5700 * time.Millisecond, want: coreapi.OperationFailureClassCustomer},
		{name: "retained False after an inconclusive recheck", inconclusive: true, want: coreapi.OperationFailureClassUnknown},
		{name: "another validation also failed", otherFailure: true, want: coreapi.OperationFailureClassUnknown},
		{name: "confirmed capacity shortage on the same attempt", shortageOperationID: operationtesting.TestOperationName, want: coreapi.OperationFailureClassUnknown},
		{name: "capacity shortage left over from an earlier attempt", shortageOperationID: "earlier-attempt", want: coreapi.OperationFailureClassCustomer},
		{name: "capacity shortage recorded before the cache caught up", shortageBeforeWrite: true, want: coreapi.OperationFailureClassUnknown},
		{name: "capacity shortage recorded during the terminal write", shortageDuringWrite: true, want: coreapi.OperationFailureClassUnknown},
		{name: "explicit deny is not a missing grant", deny: true, want: coreapi.OperationFailureClassUnknown},
		{name: "published deny conflicts with a later missing grant", staleDeny: true, want: coreapi.OperationFailureClassUnknown},
		{name: "resources in the managed group", managed: true, want: coreapi.OperationFailureClassUnknown},
		{name: "fresh grant check after a retry cannot inherit the earlier grace period", retry: true, want: coreapi.OperationFailureClassUnknown},
		{name: "validation stopped running", expired: true, want: coreapi.OperationFailureClassUnknown},
		{name: "leader changed during validation", newLeader: true, want: coreapi.OperationFailureClassUnknown},
		{
			name: "the stored cluster now uses a different operator identity",
			beforeCommit: func(cluster *coreapi.Cluster, _ *coreapi.Operation) {
				ids := &cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities
				ids.ControlPlaneOperators[string(azure.ClusterOperatorIdentifierCloudControllerManager)] = metadataapi.Must(azcorearm.ParseResourceID(ids.ServiceManagedIdentity.String() + "-replacement"))
			},
			want: coreapi.OperationFailureClassUnknown,
		},
		{
			name: "subscription and request tenants differ",
			beforeCommit: func(_ *coreapi.Cluster, op *coreapi.Operation) {
				op.TenantID = "22222222-2222-2222-2222-222222222222"
			},
			want: coreapi.OperationFailureClassUnknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
			f := operationtesting.NewClusterTestFixture()
			cluster := f.NewCluster(nil)
			cluster.ServiceProviderProperties.ClusterServiceID = nil
			op := f.NewOperation(coreapi.OperationRequestCreate)
			op.StartTime = operationtesting.MustParseTime("2026-09-23T12:00:00Z")
			clock := clocktesting.NewFakePassiveClock(op.StartTime)
			evidence := validationutils.NewControlPlanePermissionEvidence(clock)
			validator, access := routeTableValidator(t, cluster, evidence, tc.missingNSGChecks > 0, tc.additionalOperators...)
			sub := &coreapi.Subscription{Properties: &coreapi.SubscriptionProperties{TenantId: ptr.To(op.TenantID)}}
			decision := azurecheckaccessv2client.NotAllowed
			if tc.deny {
				decision = azurecheckaccessv2client.Denied
			}
			if tc.managed {
				cluster.CustomerProperties.Platform.ManagedResourceGroup = "network"
			}
			if tc.retry {
				cluster.ServiceProviderProperties.ActiveOperationID = "previous-attempt"
			}
			var olderCondition metav1.Condition
			if tc.staleDeny {
				access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(&azurecheckaccessv2client.AuthorizationDecisionResponse{
					Value: []azurecheckaccessv2client.AuthorizationDecision{{
						ActionId: "Microsoft.Network/routeTables/join/action", AccessDecision: azurecheckaccessv2client.Denied,
					}},
				}, nil)
				olderCondition = validator.Validate(ctx, sub, cluster).ToCondition(validator.Name())
			}
			var condition metav1.Condition
			first := op.StartTime.Add(tc.firstCheckDelay)
			for i := range 8 {
				clock.SetTime(first.Add(time.Duration(i) * 80 * time.Second))
				if tc.retry && i == 7 {
					cluster.ServiceProviderProperties.ActiveOperationID = op.OperationID.Name
				}
				if tc.missingNSGChecks > 0 {
					nsgDecision := azurecheckaccessv2client.Allowed
					if i < tc.missingNSGChecks {
						nsgDecision = azurecheckaccessv2client.NotAllowed
					}
					access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(&azurecheckaccessv2client.AuthorizationDecisionResponse{
						Value: []azurecheckaccessv2client.AuthorizationDecision{{ActionId: nsgReadAction, AccessDecision: nsgDecision}},
					}, nil)
				}
				joinDecision := decision
				if tc.lateJoinFailure && i < tc.missingNSGChecks {
					joinDecision = azurecheckaccessv2client.Allowed
				}
				access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(&azurecheckaccessv2client.AuthorizationDecisionResponse{
					Value: []azurecheckaccessv2client.AuthorizationDecision{{
						ActionId: "Microsoft.Network/routeTables/join/action", AccessDecision: joinDecision,
					}},
				}, nil).Times(1 + len(tc.additionalOperators))
				condition = validator.Validate(ctx, sub, cluster).ToCondition(validator.Name())
				require.Equal(t, metav1.ConditionFalse, condition.Status)
			}
			if tc.staleDeny {
				// The newer check can be a no-op in Cosmos, leaving the older
				// check's ETag valid even though its cached evidence was discarded.
				require.Equal(t, condition.Reason, olderCondition.Reason)
				require.NotEqual(t, condition.Message, olderCondition.Message)
				condition = olderCondition
			}
			// The condition read from Cosmos has whole-second precision.
			condition.LastTransitionTime = metav1.NewTime(first).Rfc3339Copy()
			clock.SetTime(condition.LastTransitionTime.Add(10 * time.Minute))
			if tc.newLeader {
				evidence = validationutils.NewControlPlanePermissionEvidence(clock)
			}
			if tc.expired {
				clock.SetTime(clock.Now().Add(5 * time.Minute))
			}
			if tc.inconclusive {
				// The validation controller suppresses transient Unknown results.
				// The operation controller will still see the original False.
				access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(nil, errors.New("unavailable"))
				result := validator.Validate(ctx, sub, cluster)
				require.Equal(t, validationutils.OutcomeTypeUnknown, result.Outcome.Type)
			}
			storedCluster := cluster.DeepCopy()
			if tc.beforeCommit != nil {
				tc.beforeCommit(storedCluster, op)
			}
			db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{storedCluster, op})
			require.NoError(t, err)
			spc, err := corecosmosstorage.GetOrCreateServiceProviderCluster(ctx, db, cluster.ID)
			require.NoError(t, err)
			spc.Status.Validations = []metav1.Condition{condition}
			if tc.shortageOperationID != "" {
				spc.Status.Placement = &coreapi.ServiceProviderClusterPlacementStatus{
					ObservedOperationID: tc.shortageOperationID,
					Conditions: []metav1.Condition{{
						Type: coreapi.CapacityAvailableConditionType, Status: metav1.ConditionFalse, Reason: coreapi.CapacityReasonInsufficientCapacity,
					}},
				}
			}
			if tc.otherFailure {
				spc.Status.Validations = append(spc.Status.Validations, metav1.Condition{
					Type: "Other", Status: metav1.ConditionUnknown, Reason: "InternalError", LastTransitionTime: condition.LastTransitionTime,
				})
			}
			spcs := db.ServiceProviderClusters(cluster.ID.SubscriptionID, cluster.ID.ResourceGroupName, cluster.ID.Name)
			spc, err = spcs.Replace(ctx, spc, nil)
			require.NoError(t, err)
			recordShortage := func() {
				latest, err := spcs.Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.NoError(t, err)
				latest.Status.Placement = &coreapi.ServiceProviderClusterPlacementStatus{
					ObservedOperationID: op.OperationID.Name,
					Conditions: []metav1.Condition{{
						Type: coreapi.CapacityAvailableConditionType, Status: metav1.ConditionFalse, Reason: coreapi.CapacityReasonInsufficientCapacity,
					}},
				}
				_, err = spcs.Replace(ctx, latest, nil)
				require.NoError(t, err)
			}
			if tc.shortageBeforeWrite {
				recordShortage()
			}
			var writeDB corecosmosstorage.ResourcesDBClient = db
			if tc.shortageDuringWrite {
				writeDB = pausedWriteDB{db, func(cosmosstorageutils.DBTransaction) error {
					recordShortage()
					return nil
				}}
			}
			ops := db.Operations(operationtesting.TestSubscriptionID)
			stored, err := ops.Get(ctx, operationtesting.TestOperationName)
			require.NoError(t, err)
			controller := &operationClusterCreate{
				clock:                        clock,
				resourcesDBClient:            writeDB,
				statusWriter:                 operationbase.StatusWriter{WriteFailureClassification: true, PermissionEvidence: evidence},
				activeOperationLister:        &corelistertesting.SliceActiveOperationLister{Operations: []*coreapi.Operation{stored}},
				clusterLister:                &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}},
				serviceProviderClusterLister: &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: []*coreapi.ServiceProviderCluster{spc}},
				readDesireLister:             &kubeapplierlistertesting.SliceReadDesireLister{},
			}
			controller.statusCalculators, err = controller.newStatusCalculators()
			require.NoError(t, err)
			require.NoError(t, controller.SynchronizeOperation(ctx, f.OperationKey()))
			got, err := ops.Get(ctx, operationtesting.TestOperationName)
			require.NoError(t, err)
			if tc.shortageDuringWrite {
				require.False(t, got.Status.IsTerminal(), "the conflicting write must be retried, not committed")
				controller.resourcesDBClient = db
				require.NoError(t, controller.SynchronizeOperation(ctx, f.OperationKey()))
				got, err = ops.Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
			}
			require.Equal(t, coreapi.ProvisioningStateFailed, got.Status)
			require.NotNil(t, got.Error)
			require.Equal(t, coreapi.CloudErrorCodeInvalidResource, got.Error.Code)
			require.NotNil(t, got.Failure)
			require.Equal(t, tc.want, got.Failure.Class)
			require.Nil(t, stored.Failure, "the cached operation must remain read-only")
			if tc.want == coreapi.OperationFailureClassCustomer {
				require.Equal(t, validator.Name(), got.Failure.Source)
				require.Equal(t, condition.Reason, got.Failure.Reason)
			}
		})
	}
}

func TestOverlappingPermissionChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		f := operationtesting.NewClusterTestFixture()
		cluster := f.NewCluster(nil)
		op := f.NewOperation(coreapi.OperationRequestCreate)
		op.StartTime = operationtesting.MustParseTime("2026-09-23T12:00:00Z")
		clock := clocktesting.NewFakePassiveClock(op.StartTime)
		evidence := validationutils.NewControlPlanePermissionEvidence(clock)
		validator, access := routeTableValidator(t, cluster, evidence, false)
		sub := &coreapi.Subscription{Properties: &coreapi.SubscriptionProperties{TenantId: ptr.To(op.TenantID)}}
		missing := &azurecheckaccessv2client.AuthorizationDecisionResponse{
			Value: []azurecheckaccessv2client.AuthorizationDecision{{
				ActionId: "Microsoft.Network/routeTables/join/action", AccessDecision: azurecheckaccessv2client.NotAllowed,
			}},
		}
		access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(missing, nil).Times(8)
		for i := range 8 {
			clock.SetTime(op.StartTime.Add(time.Duration(i) * 75 * time.Second))
			require.Equal(t, validationutils.OutcomeTypeFailed, validator.Validate(ctx, sub, cluster).Outcome.Type)
		}
		clock.SetTime(op.StartTime.Add(10 * time.Minute))
		confirmed := func() bool { return evidence.Confirmed(op, cluster, operationbase.ClusterValidationFailureTimeout) }
		require.True(t, confirmed())

		// Hold each check at the Azure call until the test chooses which finishes first.
		start := func(response *azurecheckaccessv2client.AuthorizationDecisionResponse, err error) func() {
			resume := make(chan struct{})
			access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, azurecheckaccessv2client.AuthorizationRequest) (*azurecheckaccessv2client.AuthorizationDecisionResponse, error) {
				<-resume
				return response, err
			})
			go validator.Validate(ctx, sub, cluster.DeepCopy())
			synctest.Wait()
			return func() {
				close(resume)
				synctest.Wait()
			}
		}

		unavailable := errors.New("unavailable")
		finishOlder := start(nil, unavailable)
		finishLatest := start(missing, nil)
		assert.False(t, confirmed(), "an in-flight check is not proof")
		finishLatest()
		assert.False(t, confirmed(), "the older check could still report a successful grant")
		finishOlder()
		require.True(t, confirmed(), "a late error cannot erase the newer confirmation")

		finishOlder = start(missing, nil)
		finishLatest = start(missing, nil)
		finishOlder()
		finishLatest()
		require.True(t, confirmed(), "overlapping checks that agree preserve the grace period")

		allowed := &azurecheckaccessv2client.AuthorizationDecisionResponse{
			Value: []azurecheckaccessv2client.AuthorizationDecision{{
				ActionId: "Microsoft.Network/routeTables/join/action", AccessDecision: azurecheckaccessv2client.Allowed,
			}},
		}
		for _, order := range []string{"success first", "success last", "success during third check"} {
			finishOlder = start(allowed, nil)
			finishLatest = start(missing, nil)
			switch order {
			case "success first":
				finishOlder()
				finishLatest()
			case "success last":
				finishLatest()
				finishOlder()
			case "success during third check":
				finishLatest()
				finishThird := start(missing, nil)
				finishOlder()
				finishThird()
			}
			require.False(t, confirmed(), "%s must interrupt the missing grant streak", order)
			access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(missing, nil).Times(6)
			restart := clock.Now()
			for i := range 6 {
				clock.SetTime(restart.Add(time.Duration(i) * 2 * time.Minute))
				require.Equal(t, validationutils.OutcomeTypeFailed, validator.Validate(ctx, sub, cluster).Outcome.Type)
				require.Equal(t, i == 5, confirmed(), "%s, minute %d of the new grace period", order, i*2)
			}
		}

		finishOlder = start(missing, nil)
		finishLatest = start(nil, unavailable)
		finishOlder()
		assert.False(t, confirmed(), "the latest check is still pending")
		finishLatest()
		require.False(t, confirmed(), "an inconclusive recheck invalidates the grant")

		for _, seeded := range []bool{false, true} {
			first := clock.Now()
			finishOlder = start(allowed, nil)
			if seeded {
				interrupt := start(allowed, nil)
				finishLatest = start(missing, nil)
				interrupt()
			} else {
				finishLatest = start(missing, nil)
			}
			finishLatest()
			clock.SetTime(first.Add(time.Minute))
			finishOlder()
			access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(missing, nil).Times(6)
			for i := 2; i <= 12; i += 2 {
				clock.SetTime(first.Add(time.Duration(i) * time.Minute))
				validator.Validate(ctx, sub, cluster)
				require.Equal(t, i == 12, confirmed(), "seeded=%t, minute %d after the overlap began", seeded, i)
			}
		}

		// Pause checks at their last lookup to control completion order.
		both, bothAccess := routeTableValidator(t, cluster, evidence, true, azure.ClusterOperatorIdentifierFileCSIDriver)
		expectNSG := func(decision azurecheckaccessv2client.AuthorizationDecision) {
			decision.ActionId = nsgReadAction
			bothAccess.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(&azurecheckaccessv2client.AuthorizationDecisionResponse{
				Value: []azurecheckaccessv2client.AuthorizationDecision{decision},
			}, nil)
		}
		expectCCM := func(join *azurecheckaccessv2client.AuthorizationDecisionResponse) {
			expectNSG(allowed.Value[0])
			bothAccess.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(join, nil)
		}
		pauseCheck := func(last *azurecheckaccessv2client.AuthorizationDecisionResponse, err error) func() validationutils.ValidationResult {
			resume := make(chan struct{})
			bothAccess.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, azurecheckaccessv2client.AuthorizationRequest) (*azurecheckaccessv2client.AuthorizationDecisionResponse, error) {
				<-resume
				return last, err
			})
			result := make(chan validationutils.ValidationResult, 1)
			go func() { result <- both.Validate(ctx, sub, cluster.DeepCopy()) }()
			synctest.Wait()
			return func() validationutils.ValidationResult {
				close(resume)
				return <-result
			}
		}
		onlyJoin := func() metav1.Condition {
			expectCCM(missing)
			expectNSG(allowed.Value[0])
			bothAccess.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(allowed, nil)
			return both.Validate(ctx, sub, cluster).ToCondition(both.Name())
		}
		expectCCM(missing)
		expectNSG(allowed.Value[0])
		finishMixed := pauseCheck(missing, nil)
		sole := onlyJoin()
		require.Equal(t, validationutils.OutcomeTypeFailed, finishMixed().Outcome.Type)
		require.False(t, evidence.MatchesCondition(op, sole), "a late second blocker rules out the cached single-grant condition")
		require.False(t, confirmed(), "the writer must reject a previously selected customer cause")
		require.True(t, evidence.MatchesCondition(op, onlyJoin()))
		require.True(t, confirmed(), "a fresh sole-grant result retains the original grace period")

		for _, operator := range []azure.ClusterOperatorIdentifier{azure.ClusterOperatorIdentifierFileCSIDriver, azure.ClusterOperatorIdentifierCloudControllerManager} {
			if operator == azure.ClusterOperatorIdentifierFileCSIDriver {
				expectCCM(missing)
			}
			expectNSG(missing.Value[0])
			finishNSG := pauseCheck(nil, unavailable)
			sole = onlyJoin()
			require.Equal(t, validationutils.OutcomeTypeUnknown, finishNSG().Outcome.Type)
			assert.False(t, evidence.MatchesCondition(op, sole), "%s NSG failure must survive a later lookup error", operator)
			assert.False(t, confirmed(), "the partial result rules out customer attribution")
			require.True(t, evidence.MatchesCondition(op, onlyJoin()))
			require.True(t, confirmed(), "clearing the NSG blocker preserves join history")
		}

		expectCCM(missing)
		expectNSG(missing.Value[0])
		finishNSG := pauseCheck(nil, unavailable)
		expectCCM(missing)
		expectNSG(allowed.Value[0])
		finishSole := pauseCheck(allowed, nil)
		require.Equal(t, validationutils.OutcomeTypeUnknown, finishNSG().Outcome.Type)
		require.Equal(t, validationutils.OutcomeTypeFailed, finishSole().Outcome.Type)
		assert.False(t, confirmed(), "an already running check cannot clear a conflicting result")
		onlyJoin()
		require.True(t, confirmed(), "a check started after the conflict restores eligibility")

		expectCCM(allowed)
		expectNSG(allowed.Value[0])
		finishPartial := pauseCheck(nil, unavailable)
		onlyJoin()
		require.Equal(t, validationutils.OutcomeTypeUnknown, finishPartial().Outcome.Type)
		require.False(t, confirmed(), "an unrelated lookup failure cannot hide a successful join")

		// The latest check reads the join grant first but finishes last.
		interrupted := clock.Now()
		expectNSG(allowed.Value[0])
		finishAllowed := pauseCheck(allowed, nil)
		expectCCM(missing)
		expectNSG(allowed.Value[0])
		finishStale := pauseCheck(allowed, nil)
		clock.SetTime(interrupted.Add(time.Minute))
		expectNSG(allowed.Value[0])
		bothAccess.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(allowed, nil)
		require.Equal(t, validationutils.OutcomeTypePassed, finishAllowed().Outcome.Type)
		require.Equal(t, validationutils.OutcomeTypeFailed, finishStale().Outcome.Type)
		for i := 2; i <= 12; i += 2 {
			clock.SetTime(interrupted.Add(time.Duration(i) * time.Minute))
			onlyJoin()
			require.Equal(t, i == 12, confirmed(), "minute %d, the grant was allowed at minute 1", i)
		}

		for range 5 {
			onlyJoin()
			clock.SetTime(clock.Now().Add(2 * time.Minute))
		}
		expectCCM(missing)
		expectNSG(allowed.Value[0])
		finishSlow := pauseCheck(allowed, nil)
		clock.SetTime(clock.Now().Add(90 * time.Second))
		require.Equal(t, validationutils.OutcomeTypeFailed, finishSlow().Outcome.Type)
		require.True(t, confirmed(), "the join decision is still fresh after 90 seconds")
		clock.SetTime(clock.Now().Add(31 * time.Second))
		assert.False(t, confirmed(), "file storage cannot refresh a 121-second-old join decision")
	})
}

type pausedWriteDB struct {
	corecosmosstorage.ResourcesDBClient
	beforeClusterWrite func(cosmosstorageutils.DBTransaction) error
}

func (db pausedWriteDB) HCPClusters(subscriptionID, resourceGroupName string) corecosmosstorage.HCPClusterCRUD {
	return pausedClusterWrite{db.ResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName), db.beforeClusterWrite}
}

type pausedClusterWrite struct {
	corecosmosstorage.HCPClusterCRUD
	beforeClusterWrite func(cosmosstorageutils.DBTransaction) error
}

func (c pausedClusterWrite) AddReplaceToTransaction(ctx context.Context, tx cosmosstorageutils.DBTransaction, cluster *coreapi.Cluster, opts *azcosmos.TransactionalBatchItemOptions) (string, error) {
	// The operation has already been serialized, but the batch hasn't run.
	if err := c.beforeClusterWrite(tx); err != nil {
		return "", err
	}
	return c.HCPClusterCRUD.AddReplaceToTransaction(ctx, tx, cluster, opts)
}

func TestPermissionRetryDuringTerminalWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "commit"},
		{name: "write failed", err: errors.New("write failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
				f := operationtesting.NewClusterTestFixture()
				cluster := f.NewCluster(nil)
				op := f.NewOperation(coreapi.OperationRequestCreate)
				clock := clocktesting.NewFakePassiveClock(op.StartTime)
				evidence := validationutils.NewControlPlanePermissionEvidence(clock)
				validator, access := routeTableValidator(t, cluster, evidence, false)
				sub := &coreapi.Subscription{Properties: &coreapi.SubscriptionProperties{TenantId: ptr.To(op.TenantID)}}
				access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(&azurecheckaccessv2client.AuthorizationDecisionResponse{
					Value: []azurecheckaccessv2client.AuthorizationDecision{{
						ActionId: "Microsoft.Network/routeTables/join/action", AccessDecision: azurecheckaccessv2client.NotAllowed,
					}},
				}, nil).Times(6)
				var condition metav1.Condition
				for i := range 6 {
					clock.SetTime(op.StartTime.Add(time.Duration(i) * 2 * time.Minute))
					condition = validator.Validate(ctx, sub, cluster).ToCondition(validator.Name())
				}
				require.True(t, evidence.Confirmed(op, cluster, operationbase.ClusterValidationFailureTimeout))
				db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, op})
				require.NoError(t, err)
				spc, err := corecosmosstorage.GetOrCreateServiceProviderCluster(ctx, db, cluster.ID)
				require.NoError(t, err)
				spc.Status.Validations = []metav1.Condition{condition}
				_, err = db.ServiceProviderClusters(cluster.ID.SubscriptionID, cluster.ID.ResourceGroupName, cluster.ID.Name).Replace(ctx, spc, nil)
				require.NoError(t, err)
				ops := db.Operations(operationtesting.TestSubscriptionID)
				stored, err := ops.Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(nil, errors.New("unavailable")).Times(2)
				retryDone := make(chan struct{})
				assertWaiting := func() {
					t.Helper()
					synctest.Wait()
					select {
					case <-retryDone:
						t.Error("retry ran before the transaction finished")
					default:
					}
				}
				paused := pausedWriteDB{db, func(tx cosmosstorageutils.DBTransaction) error {
					go func() {
						validator.Validate(ctx, sub, cluster.DeepCopy())
						close(retryDone)
					}()
					assertWaiting()
					tx.OnSuccess(func(cosmosstorageutils.DBTransactionResult) { assertWaiting() })
					canceled, cancel := context.WithCancel(ctx)
					cancel()
					require.Equal(t, validationutils.OutcomeTypeUnknown, validator.Validate(canceled, sub, cluster).Outcome.Type)
					other := cluster.DeepCopy()
					other.ServiceProviderProperties.ActiveOperationID = "another-attempt"
					validator.Validate(ctx, sub, other)
					return tc.err
				}}
				writer := operationbase.StatusWriter{WriteFailureClassification: true, PermissionEvidence: evidence}
				err = writer.UpdateOperationStatus(ctx, clock, paused, stored, coreapi.ProvisioningStateFailed, &coreapi.CloudErrorBody{Code: coreapi.CloudErrorCodeInvalidResource}, operationbase.FailureMissingRequiredPermissions)
				require.ErrorIs(t, err, tc.err)
				<-retryDone
				require.False(t, evidence.Confirmed(op, cluster, operationbase.ClusterValidationFailureTimeout))
				got, err := ops.Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				if tc.err != nil {
					require.Nil(t, got.Failure)
				} else {
					require.NotNil(t, got.Failure)
					require.Equal(t, coreapi.OperationFailureClassCustomer, got.Failure.Class)
				}
			})
		})
	}
}

const nsgReadAction = "Microsoft.Network/networkSecurityGroups/read"

func routeTableValidator(t *testing.T, cluster *coreapi.Cluster, evidence *validationutils.ControlPlanePermissionEvidence, checkNSG bool, additionalOperators ...azure.ClusterOperatorIdentifier) (*validationutils.ControlPlaneIdentitiesPermissionsClusterValidation, *azureclient.MockCheckAccessV2Client) {
	t.Helper()
	ctrl := gomock.NewController(t)
	platform := &cluster.CustomerProperties.Platform
	platform.ManagedResourceGroup = "managed"
	prefix := "/subscriptions/" + cluster.ID.SubscriptionID + "/resourceGroups/network/providers/"
	platform.SubnetID = metadataapi.Must(azcorearm.ParseResourceID(prefix + "Microsoft.Network/virtualNetworks/net/subnets/nodes"))
	platform.NetworkSecurityGroupID = metadataapi.Must(azcorearm.ParseResourceID(prefix + "Microsoft.Network/networkSecurityGroups/nsg"))
	identity := metadataapi.Must(azcorearm.ParseResourceID(prefix + "Microsoft.ManagedIdentity/userAssignedIdentities/controller"))
	platform.OperatorsAuthentication.UserAssignedIdentities.ServiceManagedIdentity = metadataapi.Must(azcorearm.ParseResourceID(prefix + "Microsoft.ManagedIdentity/userAssignedIdentities/service"))
	operator := azure.ClusterOperatorIdentifierCloudControllerManager
	platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators = map[string]*azcorearm.ResourceID{string(operator): identity}
	roleID := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + cluster.ID.SubscriptionID + "/providers/Microsoft.Authorization/roleDefinitions/test-role"))
	config := &azure.ClusterScopedIdentitiesConfig{ControlPlaneOperatorsIdentities: azure.ControlPlaneOperatorsIdentities{
		operator: {BaseClusterScopedOperatorIdentity: azure.BaseClusterScopedOperatorIdentity{
			BaseClusterScopedIdentity: azure.BaseClusterScopedIdentity{RoleDefinitions: []*azure.ClusterScopedIdentityRoleDefinition{{ResourceID: roleID}}},
		}},
	}}
	roles := cachedreader.NewMockRoleDefinitionsCachedReader(ctrl)
	actions := []*string{ptr.To("Microsoft.Network/routeTables/join/action")}
	if checkNSG {
		actions = append(actions, ptr.To(nsgReadAction))
	}
	roles.EXPECT().GetCachedByID(gomock.Any(), roleID.String(), nil).Return(armauthorization.RoleDefinitionsClientGetByIDResponse{
		RoleDefinition: armauthorization.RoleDefinition{Properties: &armauthorization.RoleDefinitionProperties{
			Permissions: []*armauthorization.Permission{{Actions: actions}},
		}},
	}, nil).AnyTimes()
	smi := azureclient.NewMockServiceManagedIdentityClientBuilder(ctrl)
	subnets := azureclient.NewMockSubnetsClient(ctrl)
	smi.EXPECT().SubnetsClient(gomock.Any(), gomock.Any(), gomock.Any(), cluster.ID.SubscriptionID).Return(subnets, nil).AnyTimes()
	route := prefix + "Microsoft.Network/routeTables/routes"
	subnets.EXPECT().Get(gomock.Any(), "network", "net", "nodes", nil).Return(armnetwork.SubnetsClientGetResponse{
		Subnet: armnetwork.Subnet{Properties: &armnetwork.SubnetPropertiesFormat{RouteTable: &armnetwork.RouteTable{ID: &route}}},
	}, nil).AnyTimes()
	tokens := azureclient.NewMockMIDataplaneBasedIdentityAccessTokenRetrieverBuilder(ctrl)
	token := azureclient.NewMockMIDataplaneBasedIdentityAccessTokenRetriever(ctrl)
	tokens.EXPECT().Build(gomock.Any(), identity).Return(token, nil).AnyTimes()
	for _, extra := range additionalOperators {
		extraID := metadataapi.Must(azcorearm.ParseResourceID(prefix + "Microsoft.ManagedIdentity/userAssignedIdentities/" + string(extra)))
		platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators[string(extra)] = extraID
		config.ControlPlaneOperatorsIdentities[extra] = config.ControlPlaneOperatorsIdentities[operator]
		tokens.EXPECT().Build(gomock.Any(), extraID).Return(token, nil).AnyTimes()
	}
	token.EXPECT().GetToken(gomock.Any(), gomock.Any()).Return(azcore.AccessToken{}, nil).AnyTimes()
	builder := azureclient.NewMockCheckAccessV2ClientBuilder(ctrl)
	access := azureclient.NewMockCheckAccessV2Client(ctrl)
	if checkNSG {
		access.EXPECT().CreateAuthorizationRequest(platform.NetworkSecurityGroupID.String(), []string{nsgReadAction}, gomock.Any()).Return(&azurecheckaccessv2client.AuthorizationRequest{}, nil).AnyTimes()
	}
	builder.EXPECT().Build(operationtesting.TestTenantID).Return(access, nil).AnyTimes()
	access.EXPECT().CreateAuthorizationRequest(route, []string{"Microsoft.Network/routeTables/join/action"}, gomock.Any()).Return(&azurecheckaccessv2client.AuthorizationRequest{}, nil).AnyTimes()
	return validationutils.NewControlPlaneIdentitiesPermissionsClusterValidation(smi, config,
		&cachedreader.BackendIdentityAzureCachedReaders{RoleDefinitionsCachedReader: roles}, builder, tokens, "test", evidence), access
}

func TestClusterValidationOperationState(t *testing.T) {
	t.Parallel()
	now := operationtesting.MustParseTime("2026-09-23T12:00:00Z")
	condition := func(name string, status metav1.ConditionStatus, age time.Duration) metav1.Condition {
		return metav1.Condition{
			Type: name, Status: status, Reason: "ValidationResult", Message: name + " details",
			LastTransitionTime: metav1.NewTime(now.Add(-age)),
		}
	}
	tests := []struct {
		name        string
		validations []metav1.Condition
		wantState   coreapi.ProvisioningState
		wantCode    string
		wantMessage string
	}{
		{
			name: "no recorded validations", wantState: coreapi.ProvisioningStateSucceeded,
		},
		{
			name: "all validations passed",
			validations: []metav1.Condition{
				condition("Subnet", metav1.ConditionTrue, time.Hour),
				condition("Identity", metav1.ConditionTrue, time.Hour),
			},
			wantState: coreapi.ProvisioningStateSucceeded,
		},
		{
			name: "recent failure is provisioning and invalid",
			validations: []metav1.Condition{
				condition("Subnet", metav1.ConditionFalse, 4*time.Minute),
				condition("Identity", metav1.ConditionTrue, time.Hour),
			},
			wantState: coreapi.ProvisioningStateProvisioning, wantCode: coreapi.CloudErrorCodeInvalidResource,
			wantMessage: "Subnet: ValidationResult: Subnet details",
		},
		{
			name:        "validation at exactly ten minutes fails an older operation",
			validations: []metav1.Condition{condition("Subnet", metav1.ConditionFalse, 10*time.Minute)},
			wantState:   coreapi.ProvisioningStateFailed, wantCode: coreapi.CloudErrorCodeInvalidResource,
			wantMessage: "Subnet: ValidationResult: Subnet details",
		},
		{
			name: "any failure older than ten minutes fails and all failures are reported",
			validations: []metav1.Condition{
				condition("Subnet", metav1.ConditionFalse, 10*time.Minute+time.Second),
				condition("Identity", metav1.ConditionFalse, time.Minute),
				condition("Quota", metav1.ConditionTrue, time.Hour),
			},
			wantState: coreapi.ProvisioningStateFailed, wantCode: coreapi.CloudErrorCodeInvalidResource,
			wantMessage: "Identity: ValidationResult: Identity details; Subnet: ValidationResult: Subnet details",
		},
		{
			name:        "recent unknown validation does not fail the operation",
			validations: []metav1.Condition{condition("Subnet", metav1.ConditionUnknown, 4*time.Minute)},
			wantState:   coreapi.ProvisioningStateProvisioning, wantCode: coreapi.CloudErrorCodeInvalidResource,
			wantMessage: "Subnet: ValidationResult: Subnet details",
		},
		{
			name:        "old unknown validation fails the operation same as a failed one",
			validations: []metav1.Condition{condition("Subnet", metav1.ConditionUnknown, 10*time.Minute)},
			wantState:   coreapi.ProvisioningStateFailed, wantCode: coreapi.CloudErrorCodeInvalidResource,
			wantMessage: "Subnet: ValidationResult: Subnet details",
		},
		{
			name: "fresh unknown validation does not extend a failure timeout",
			validations: []metav1.Condition{
				condition("Subnet", metav1.ConditionFalse, 11*time.Minute),
				condition("Identity", metav1.ConditionUnknown, time.Minute),
			},
			wantState: coreapi.ProvisioningStateFailed, wantCode: coreapi.CloudErrorCodeInvalidResource,
			wantMessage: "Identity: ValidationResult: Identity details; Subnet: ValidationResult: Subnet details",
		},
		{
			name: "old unknown validation alongside a fresh failure still fails",
			validations: []metav1.Condition{
				condition("Subnet", metav1.ConditionFalse, 4*time.Minute),
				condition("Identity", metav1.ConditionUnknown, 10*time.Minute),
			},
			wantState: coreapi.ProvisioningStateFailed, wantCode: coreapi.CloudErrorCodeInvalidResource,
			wantMessage: "Identity: ValidationResult: Identity details; Subnet: ValidationResult: Subnet details",
		},
		{
			name:        "missing transition time does not imply an expired failure",
			validations: []metav1.Condition{{Type: "Subnet", Status: metav1.ConditionFalse, Reason: "InvalidSubnet"}},
			wantState:   coreapi.ProvisioningStateProvisioning, wantCode: coreapi.CloudErrorCodeInvalidResource,
			wantMessage: "Subnet: InvalidSubnet",
		},
		{
			name:        "missing transition time does not imply an expired unknown failure",
			validations: []metav1.Condition{{Type: "Subnet", Status: metav1.ConditionUnknown, Reason: "InternalError"}},
			wantState:   coreapi.ProvisioningStateProvisioning, wantCode: coreapi.CloudErrorCodeInvalidResource,
			wantMessage: "Subnet: InternalError",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			spc := &coreapi.ServiceProviderCluster{Status: coreapi.ServiceProviderClusterStatus{Validations: tt.validations}}
			original := spc.DeepCopy()
			got := clusterValidationOperationState(spc, now.Add(-time.Hour), now)
			assert.Equal(t, tt.wantState, got.ProvisioningState)
			assert.Equal(t, tt.wantCode, got.CloudErrorCode)
			assert.Equal(t, tt.wantMessage, got.Message)
			if tt.wantState == coreapi.ProvisioningStateFailed {
				require.NotNil(t, got.Error)
				assert.Equal(t, tt.wantCode, got.Error.Code)
				assert.Equal(t, tt.wantMessage, got.Error.Message)
			} else {
				assert.Nil(t, got.Error)
			}
			assert.Equal(t, original, spc)
		})
	}
}

func TestClusterValidationOperationAge(t *testing.T) {
	t.Parallel()
	now := operationtesting.MustParseTime("2026-09-23T12:00:00Z")
	statuses := []struct {
		name   string
		status metav1.ConditionStatus
		reason string
	}{
		{name: "failed", status: metav1.ConditionFalse, reason: "InvalidSubnet"},
		{name: "unknown", status: metav1.ConditionUnknown, reason: "InternalError"},
	}
	tests := []struct {
		name      string
		startTime time.Time
		wantState coreapi.ProvisioningState
	}{
		{name: "new operation", startTime: now, wantState: coreapi.ProvisioningStateProvisioning},
		{name: "operation just under 10 minutes", startTime: now.Add(-10*time.Minute + time.Second), wantState: coreapi.ProvisioningStateProvisioning},
		{name: "both clocks exactly 10 minutes", startTime: now.Add(-10 * time.Minute), wantState: coreapi.ProvisioningStateFailed},
		{name: "older operation", startTime: now.Add(-time.Hour), wantState: coreapi.ProvisioningStateFailed},
		{name: "missing operation start time", wantState: coreapi.ProvisioningStateProvisioning},
		{name: "future operation start time", startTime: now.Add(time.Minute), wantState: coreapi.ProvisioningStateProvisioning},
	}
	for _, st := range statuses {
		t.Run(st.name, func(t *testing.T) {
			t.Parallel()
			spc := &coreapi.ServiceProviderCluster{Status: coreapi.ServiceProviderClusterStatus{
				Validations: []metav1.Condition{{
					Type: "Subnet", Status: st.status, Reason: st.reason,
					LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
				}},
			}}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					got := clusterValidationOperationState(spc, tt.startTime, now)
					assert.Equal(t, tt.wantState, got.ProvisioningState)
					assert.Equal(t, coreapi.CloudErrorCodeInvalidResource, got.CloudErrorCode)
					assert.Equal(t, "Subnet: "+st.reason, got.Message)
				})
			}
		})
	}
}

func TestClusterValidationRecovery(t *testing.T) {
	t.Parallel()
	now := operationtesting.MustParseTime("2026-09-23T12:00:00Z")
	spc := &coreapi.ServiceProviderCluster{Status: coreapi.ServiceProviderClusterStatus{
		Validations: []metav1.Condition{{
			Type: "Subnet", Status: metav1.ConditionFalse, Reason: "InvalidSubnet",
			LastTransitionTime: metav1.NewTime(now.Add(-4 * time.Minute)),
		}},
	}}
	assert.Equal(t, coreapi.ProvisioningStateProvisioning, clusterValidationOperationState(spc, now.Add(-time.Hour), now).ProvisioningState)
	spc.Status.Validations[0].Status = metav1.ConditionTrue
	spc.Status.Validations[0].LastTransitionTime = metav1.NewTime(now)
	got := clusterValidationOperationState(spc, now.Add(-time.Hour), now.Add(2*time.Minute))
	assert.Equal(t, coreapi.ProvisioningStateSucceeded, got.ProvisioningState)
	assert.Empty(t, got.CloudErrorCode)
	assert.Empty(t, got.Message)
	// A subsequent failure gets its own ten-minute grace period.
	spc.Status.Validations[0].Status = metav1.ConditionFalse
	spc.Status.Validations[0].LastTransitionTime = metav1.NewTime(now.Add(2 * time.Minute))
	got = clusterValidationOperationState(spc, now.Add(-time.Hour), now.Add(3*time.Minute))
	assert.Equal(t, coreapi.ProvisioningStateProvisioning, got.ProvisioningState)
	assert.Equal(t, coreapi.CloudErrorCodeInvalidResource, got.CloudErrorCode)
}

func TestOperationClusterCreate_ClusterValidationNotCached(t *testing.T) {
	t.Parallel()
	c := &clusterCreateValidationCheck{serviceProviderClusterLister: &corelistertesting.SliceServiceProviderClusterLister{}}
	operation := operationtesting.NewClusterTestFixture().NewOperation(coreapi.OperationRequestCreate)
	got, err := c.CalculateOperationStatus(context.Background(), operation, struct{}{})
	require.NoError(t, err)
	assert.Equal(t, coreapi.ProvisioningStateAccepted, got.ProvisioningState)
	assert.Equal(t, coreapi.CloudErrorCodeInternalServerError, got.CloudErrorCode)
	assert.Equal(t, "ServiceProviderCluster not cached yet", got.Message)
}
