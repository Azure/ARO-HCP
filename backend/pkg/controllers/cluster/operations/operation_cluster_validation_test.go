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
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilsclock "k8s.io/utils/clock"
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
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/validation"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	operationtesting "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils/operationtesting"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/validationutils"
	"github.com/Azure/ARO-HCP/internal/azure"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/billingcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestClusterCreatePermissionClassification(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		inconclusive, otherFailure    bool
		deny, managed, retry, expired bool
		uncheckedRetry                bool
		missingNSGChecks              int
		lateJoinFailure               bool
		additionalOperators           []azure.ClusterOperatorIdentifier
		firstCheckDelay               time.Duration
		beforeCommit                  func(*coreapi.Cluster, *coreapi.Operation)
		unplaced                      bool
		want                          coreapi.OperationFailureClass
	}{
		{name: "confirmed missing customer grant with a new leader for every check", want: coreapi.OperationFailureClassCustomer},
		{name: "controller and file storage both missing join on the same table", additionalOperators: []azure.ClusterOperatorIdentifier{azure.ClusterOperatorIdentifierFileCSIDriver}, want: coreapi.OperationFailureClassUnknown},
		{name: "NSG fixed after eight minutes with join missing throughout", missingNSGChecks: 6, want: coreapi.OperationFailureClassCustomer},
		{name: "NSG still missing at failure", missingNSGChecks: 8, want: coreapi.OperationFailureClassUnknown},
		{name: "join first fails when NSG is fixed", missingNSGChecks: 6, lateJoinFailure: true, want: coreapi.OperationFailureClassUnknown},
		{name: "grace expires at the persisted condition's precision", firstCheckDelay: 5700 * time.Millisecond, want: coreapi.OperationFailureClassCustomer},
		{name: "retained False after an inconclusive recheck", inconclusive: true, want: coreapi.OperationFailureClassUnknown},
		{name: "another validation also failed", otherFailure: true, want: coreapi.OperationFailureClassUnknown},
		{name: "not placed on a management cluster", unplaced: true, want: coreapi.OperationFailureClassUnknown},
		{name: "explicit deny is not a missing grant", deny: true, want: coreapi.OperationFailureClassUnknown},
		{name: "resources in the managed group", managed: true, want: coreapi.OperationFailureClassUnknown},
		{name: "fresh grant check after a retry cannot inherit the earlier grace period", retry: true, want: coreapi.OperationFailureClassUnknown},
		{name: "retry not checked yet", uncheckedRetry: true, want: coreapi.OperationFailureClassUnknown},
		{name: "validation stopped running", expired: true, want: coreapi.OperationFailureClassUnknown},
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
			synctest.Test(t, func(t *testing.T) {
				ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
				h := newPermissionChecks(t, tc.missingNSGChecks > 0, tc.additionalOperators...)
				db, f := h.db, operationtesting.NewClusterTestFixture()
				decision := azurecheckaccessv2client.NotAllowed
				if tc.deny {
					decision = azurecheckaccessv2client.Denied
				}
				h.updateCluster(func(cluster *coreapi.Cluster) {
					if tc.managed {
						cluster.CustomerProperties.Platform.ManagedResourceGroup = "network"
					}
					if tc.retry || tc.uncheckedRetry {
						cluster.ServiceProviderProperties.ActiveOperationID = "previous-attempt"
					}
				})
				time.Sleep(tc.firstCheckDelay)
				for i := range 8 {
					if i > 0 {
						time.Sleep(80 * time.Second)
					}
					if tc.retry && i == 7 {
						h.updateCluster(func(cluster *coreapi.Cluster) {
							cluster.ServiceProviderProperties.ActiveOperationID = operationtesting.TestOperationName
						})
					}
					if tc.missingNSGChecks > 0 {
						nsgDecision := azurecheckaccessv2client.Allowed
						if i < tc.missingNSGChecks {
							nsgDecision = azurecheckaccessv2client.NotAllowed
						}
						h.expect(nsgReadAction, nsgDecision)
					}
					joinDecision := decision
					if tc.lateJoinFailure && i < tc.missingNSGChecks {
						joinDecision = azurecheckaccessv2client.Allowed
					}
					for range 1 + len(tc.additionalOperators) {
						h.expect(routeTableJoinAction, joinDecision)
					}
					require.NoError(t, h.check())
				}
				spc := h.stored()
				require.Len(t, spc.Status.Validations, 1)
				condition := spc.Status.Validations[0]
				require.Equal(t, metav1.ConditionFalse, condition.Status)
				time.Sleep(time.Until(condition.LastTransitionTime.Add(10 * time.Minute)))
				if tc.expired {
					time.Sleep(5 * time.Minute)
				}
				if tc.inconclusive {
					// The validation controller suppresses transient Unknown results.
					// The operation controller will still see the original False.
					h.access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(nil, errors.New("unavailable"))
					require.Error(t, h.check())
					spc = h.stored()
					require.Equal(t, metav1.ConditionFalse, spc.Status.Validations[0].Status)
				}
				if tc.uncheckedRetry {
					h.updateCluster(func(cluster *coreapi.Cluster) {
						cluster.ServiceProviderProperties.ActiveOperationID = operationtesting.TestOperationName
					})
				}
				cluster, err := db.HCPClusters(h.id.SubscriptionID, h.id.ResourceGroupName).Get(ctx, h.id.Name)
				require.NoError(t, err)
				ops := db.Operations(operationtesting.TestSubscriptionID)
				op, err := ops.Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				if tc.beforeCommit != nil {
					h.updateCluster(func(cluster *coreapi.Cluster) { tc.beforeCommit(cluster, op) })
					op, err = ops.Replace(ctx, op, nil)
					require.NoError(t, err)
				}
				if tc.unplaced {
					spc.Spec.ManagementClusterResourceID = nil
				}
				if tc.otherFailure {
					spc.Status.Validations = append(spc.Status.Validations, metav1.Condition{
						Type: "Other", Status: metav1.ConditionUnknown, Reason: "InternalError", LastTransitionTime: condition.LastTransitionTime,
					})
				}
				spcs := h.serviceProviderClusters()
				spc, err = spcs.Replace(ctx, spc, nil)
				require.NoError(t, err)
				stored, err := ops.Get(ctx, operationtesting.TestOperationName)
				require.NoError(t, err)
				controller := &operationClusterCreate{
					clock:                        utilsclock.RealClock{},
					resourcesDBClient:            db,
					statusWriter:                 operationbase.StatusWriter{WriteFailureClassification: true},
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
				require.Equal(t, coreapi.ProvisioningStateFailed, got.Status)
				require.NotNil(t, got.Error)
				require.Equal(t, coreapi.CloudErrorCodeInvalidResource, got.Error.Code)
				require.NotNil(t, got.Failure)
				require.Equal(t, tc.want, got.Failure.Class)
				require.Nil(t, stored.Failure, "the cached operation must remain read-only")
				if tc.want == coreapi.OperationFailureClassCustomer {
					require.Equal(t, validationutils.ControlPlanePermissionsValidationName, got.Failure.Source)
					require.Equal(t, condition.Reason, got.Failure.Reason)
				}
			})
		})
	}
}

// permissionChecks runs the real validation controller against stored documents.
// Every check uses a new validator and controller, so nothing can depend on process memory.
type permissionChecks struct {
	t            *testing.T
	db           *corecosmosstoragetesting.MockResourcesDBClient
	id           *azcorearm.ResourceID
	newValidator func() validationutils.ClusterValidation
	access       *azureclient.MockCheckAccessV2Client
}

func newPermissionChecks(t *testing.T, checkNSG bool, additionalOperators ...azure.ClusterOperatorIdentifier) *permissionChecks {
	t.Helper()
	ctx := t.Context()
	f := operationtesting.NewClusterTestFixture()
	cluster := f.NewCluster(nil)
	cluster.ServiceProviderProperties.ClusterServiceID = nil
	op := f.NewOperation(coreapi.OperationRequestCreate)
	op.StartTime = time.Now()
	newValidator, access := routeTableValidator(t, cluster, checkNSG, additionalOperators...)
	subscriptionID := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + cluster.ID.SubscriptionID))
	db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, op, &coreapi.Subscription{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: subscriptionID, PartitionKey: strings.ToLower(subscriptionID.SubscriptionID)},
		State:          coreapi.SubscriptionStateRegistered,
		Properties:     &coreapi.SubscriptionProperties{TenantId: ptr.To(op.TenantID)},
	}})
	require.NoError(t, err)
	spc, err := corecosmosstorage.GetOrCreateServiceProviderCluster(ctx, db, cluster.ID)
	require.NoError(t, err)
	h := &permissionChecks{t: t, db: db, id: cluster.ID, newValidator: newValidator, access: access}
	spc = spc.DeepCopy()
	spc.Spec.ManagementClusterResourceID = metadataapi.Must(azcorearm.ParseResourceID("/providers/Microsoft.RedHatOpenShift/stamps/1/managementClusters/default"))
	_, err = h.serviceProviderClusters().Replace(ctx, spc, nil)
	require.NoError(t, err)
	return h
}

func (h *permissionChecks) serviceProviderClusters() cosmosstorageutils.ResourceCRUD[coreapi.ServiceProviderCluster, *coreapi.ServiceProviderCluster] {
	return h.db.ServiceProviderClusters(h.id.SubscriptionID, h.id.ResourceGroupName, h.id.Name)
}

func (h *permissionChecks) stored() *coreapi.ServiceProviderCluster {
	h.t.Helper()
	spc, err := h.serviceProviderClusters().Get(h.t.Context(), coreapi.ServiceProviderClusterResourceName)
	require.NoError(h.t, err)
	return spc
}

func (h *permissionChecks) updateCluster(mutate func(*coreapi.Cluster)) {
	h.t.Helper()
	clusters := h.db.HCPClusters(h.id.SubscriptionID, h.id.ResourceGroupName)
	cluster, err := clusters.Get(h.t.Context(), h.id.Name)
	require.NoError(h.t, err)
	mutate(cluster)
	_, err = clusters.Replace(h.t.Context(), cluster, nil)
	require.NoError(h.t, err)
}

func accessResponse(action string, decision azurecheckaccessv2client.AccessDecision) *azurecheckaccessv2client.AuthorizationDecisionResponse {
	return &azurecheckaccessv2client.AuthorizationDecisionResponse{
		Value: []azurecheckaccessv2client.AuthorizationDecision{{ActionId: action, AccessDecision: decision}},
	}
}

func (h *permissionChecks) expect(action string, decision azurecheckaccessv2client.AccessDecision) {
	h.access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).Return(accessResponse(action, decision), nil)
}

func (h *permissionChecks) newCheck() func() error {
	ctx := utils.ContextWithLogger(h.t.Context(), testr.New(h.t))
	informers := coreinformers.NewBackendInformers(ctx, h.db.ResourcesGlobalListers(), h.db, billingcosmosstoragetesting.NewMockBillingDBClient().BillingGlobalListers())
	// The informers never start. The controller only looks up whether the cluster
	// exists there, and reads its content from the database.
	cluster, err := h.db.HCPClusters(h.id.SubscriptionID, h.id.ResourceGroupName).Get(ctx, h.id.Name)
	require.NoError(h.t, err)
	clusterInformer, _ := informers.Clusters()
	require.NoError(h.t, clusterInformer.GetStore().Add(cluster))
	controller := validation.NewClusterValidationController(h.newValidator(), h.db,
		&corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: h.db}, informers)
	h.t.Cleanup(func() {
		// Running with a canceled context only shuts down the workqueue.
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		controller.Run(canceled, 0)
	})
	return func() error {
		return controller.SyncOnce(ctx, controllerutils.HCPClusterKey{
			SubscriptionID: h.id.SubscriptionID, ResourceGroupName: h.id.ResourceGroupName, HCPClusterName: h.id.Name,
		})
	}
}

func (h *permissionChecks) check() error {
	h.t.Helper()
	return h.newCheck()()
}

// hold starts a check and pauses it at the Azure call until the returned
// function is called, so the test chooses which check saves first.
func (h *permissionChecks) hold(check func() error, decision azurecheckaccessv2client.AccessDecision, checkErr error) func() error {
	resume, done := make(chan struct{}), make(chan error, 1)
	h.access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, azurecheckaccessv2client.AuthorizationRequest) (*azurecheckaccessv2client.AuthorizationDecisionResponse, error) {
		<-resume
		if checkErr != nil {
			return nil, checkErr
		}
		return accessResponse(routeTableJoinAction, decision), nil
	})
	go func() { done <- check() }()
	synctest.Wait()
	return func() error {
		close(resume)
		return <-done
	}
}

// missFor records a missing grant now and every two minutes until the duration ends.
func (h *permissionChecks) missFor(duration time.Duration) {
	h.t.Helper()
	for end := time.Now().Add(duration); ; time.Sleep(2 * time.Minute) {
		h.expect(routeTableJoinAction, azurecheckaccessv2client.NotAllowed)
		require.NoError(h.t, h.check())
		if !time.Now().Before(end) {
			return
		}
	}
}

func TestOverlappingPermissionChecks(t *testing.T) {
	const missing, allowed = azurecheckaccessv2client.NotAllowed, azurecheckaccessv2client.Allowed
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *permissionChecks)
		// wantRestart is false when the original start time must survive.
		wantRestart bool
	}{
		{name: "grant present, older missing result saves last", wantRestart: true, run: func(t *testing.T, h *permissionChecks) {
			finishOlder := h.hold(h.newCheck(), missing, nil)
			h.expect(routeTableJoinAction, allowed)
			require.NoError(t, h.check())
			require.NoError(t, finishOlder())
			require.Nil(t, h.stored().Status.MissingRouteTableJoin, "a check that started before the grant was seen cannot restore the record")
		}},
		{name: "rejected grant result is rechecked without a cooldown", wantRestart: true, run: func(t *testing.T, h *permissionChecks) {
			check := h.newCheck()
			finishOlder := h.hold(check, allowed, nil)
			time.Sleep(time.Second)
			h.expect(routeTableJoinAction, missing)
			require.NoError(t, h.check())
			require.NoError(t, finishOlder())
			require.NotNil(t, h.stored().Status.MissingRouteTableJoin)
			h.expect(routeTableJoinAction, allowed)
			require.NoError(t, check())
			require.Nil(t, h.stored().Status.MissingRouteTableJoin)
		}},
		{name: "older inconclusive result saves last", run: func(t *testing.T, h *permissionChecks) {
			finishOlder := h.hold(h.newCheck(), "", errors.New("unavailable"))
			time.Sleep(time.Second)
			h.expect(routeTableJoinAction, missing)
			require.NoError(t, h.check())
			require.NoError(t, finishOlder())
		}},
		{name: "both checks miss the grant", run: func(t *testing.T, h *permissionChecks) {
			finishOlder := h.hold(h.newCheck(), missing, nil)
			finishLatest := h.hold(h.newCheck(), missing, nil)
			time.Sleep(time.Second)
			require.NoError(t, finishOlder())
			require.NoError(t, finishLatest())
		}},
		{name: "operation ended", wantRestart: true, run: func(t *testing.T, h *permissionChecks) {
			setActive := func(id string) {
				h.updateCluster(func(cluster *coreapi.Cluster) { cluster.ServiceProviderProperties.ActiveOperationID = id })
			}
			setActive("")
			h.missFor(0)
			require.Nil(t, h.stored().Status.MissingRouteTableJoin)
			setActive(operationtesting.TestOperationName)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newPermissionChecks(t, false)
				first := time.Now()
				h.missFor(4 * time.Minute)
				time.Sleep(time.Minute)
				tc.run(t, h)
				time.Sleep(time.Minute)
				if tc.wantRestart {
					first = time.Now()
				}
				h.missFor(0)
				record := h.stored().Status.MissingRouteTableJoin
				require.NotNil(t, record)
				require.WithinDuration(t, first, record.FirstObservedTime.Time, 0)
				require.WithinDuration(t, time.Now(), record.LastObservedTime.Time, 0)
			})
		})
	}
}

// The check of the cloud controller manager has to come first, and its time must
// not move while the remaining operators are checked.
func TestSlowOperatorDoesNotRefreshJoinCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPermissionChecks(t, false, azure.ClusterOperatorIdentifierFileCSIDriver)
		// Repeated because map iteration order is random.
		for range 10 {
			checkedAt := time.Now()
			h.expect(routeTableJoinAction, azurecheckaccessv2client.NotAllowed)
			h.access.EXPECT().CheckAccess(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, azurecheckaccessv2client.AuthorizationRequest) (*azurecheckaccessv2client.AuthorizationDecisionResponse, error) {
				time.Sleep(5 * time.Minute)
				return accessResponse(routeTableJoinAction, azurecheckaccessv2client.Allowed), nil
			})
			require.NoError(t, h.check())
			record := h.stored().Status.MissingRouteTableJoin
			require.NotNil(t, record)
			require.WithinDuration(t, checkedAt, record.LastObservedTime.Time, 0)
			time.Sleep(time.Minute)
		}
	})
}

type slowReadDB struct {
	corecosmosstorage.ResourcesDBClient
	delay time.Duration
}

func (db slowReadDB) ServiceProviderClusters(subscriptionID, resourceGroupName, clusterName string) cosmosstorageutils.ResourceCRUD[coreapi.ServiceProviderCluster, *coreapi.ServiceProviderCluster] {
	return slowServiceProviderClusterRead{db.ResourcesDBClient.ServiceProviderClusters(subscriptionID, resourceGroupName, clusterName), db.delay}
}

type slowServiceProviderClusterRead struct {
	cosmosstorageutils.ResourceCRUD[coreapi.ServiceProviderCluster, *coreapi.ServiceProviderCluster]
	delay time.Duration
}

func (c slowServiceProviderClusterRead) Get(ctx context.Context, name string) (*coreapi.ServiceProviderCluster, error) {
	time.Sleep(c.delay)
	return c.ResourceCRUD.Get(ctx, name)
}

func TestPermissionRecordExpiresDuringTerminalWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
		h := newPermissionChecks(t, false)
		h.missFor(10 * time.Minute)
		time.Sleep(time.Minute)
		ops := h.db.Operations(operationtesting.TestSubscriptionID)
		op, err := ops.Get(ctx, operationtesting.TestOperationName)
		require.NoError(t, err)
		writer := operationbase.StatusWriter{WriteFailureClassification: true}
		require.NoError(t, writer.UpdateOperationStatus(ctx, utilsclock.RealClock{}, slowReadDB{h.db, 90 * time.Second}, op, coreapi.ProvisioningStateFailed,
			&coreapi.CloudErrorBody{Code: coreapi.CloudErrorCodeInvalidResource}, operationbase.FailureMissingRequiredPermissions))
		got, err := ops.Get(ctx, operationtesting.TestOperationName)
		require.NoError(t, err)
		require.NotNil(t, got.Failure)
		require.Equal(t, coreapi.OperationFailureClassUnknown, got.Failure.Class)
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

func TestPermissionCheckDuringTerminalWrite(t *testing.T) {
	for _, tc := range []struct {
		name     string
		decision azurecheckaccessv2client.AccessDecision
		want     coreapi.OperationFailureClass
	}{
		{name: "grant appeared", decision: azurecheckaccessv2client.Allowed, want: coreapi.OperationFailureClassUnknown},
		{name: "grant still missing", decision: azurecheckaccessv2client.NotAllowed, want: coreapi.OperationFailureClassCustomer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
				h := newPermissionChecks(t, false)
				h.missFor(10 * time.Minute)
				time.Sleep(time.Minute)
				ops := h.db.Operations(operationtesting.TestSubscriptionID)
				fail := func(db corecosmosstorage.ResourcesDBClient) (*coreapi.Operation, error) {
					op, err := ops.Get(ctx, operationtesting.TestOperationName)
					require.NoError(t, err)
					writer := operationbase.StatusWriter{WriteFailureClassification: true}
					err = writer.UpdateOperationStatus(ctx, utilsclock.RealClock{}, db, op, coreapi.ProvisioningStateFailed, &coreapi.CloudErrorBody{Code: coreapi.CloudErrorCodeInvalidResource}, operationbase.FailureMissingRequiredPermissions)
					got, getErr := ops.Get(ctx, operationtesting.TestOperationName)
					require.NoError(t, getErr)
					return got, err
				}
				got, err := fail(pausedWriteDB{h.db, func(cosmosstorageutils.DBTransaction) error {
					h.expect(routeTableJoinAction, tc.decision)
					return h.check()
				}})
				require.True(t, cosmosstorageutils.IsPreconditionFailedError(err), "a check saved during the write must reject it: %v", err)
				require.False(t, got.Status.IsTerminal())
				require.Nil(t, got.Failure)

				got, err = fail(h.db)
				require.NoError(t, err)
				require.NotNil(t, got.Failure)
				require.Equal(t, tc.want, got.Failure.Class)
			})
		})
	}
}

const (
	nsgReadAction        = "Microsoft.Network/networkSecurityGroups/read"
	routeTableJoinAction = "Microsoft.Network/routeTables/join/action"
)

func routeTableValidator(t *testing.T, cluster *coreapi.Cluster, checkNSG bool, additionalOperators ...azure.ClusterOperatorIdentifier) (func() validationutils.ClusterValidation, *azureclient.MockCheckAccessV2Client) {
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
	actions := []*string{ptr.To(routeTableJoinAction)}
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
	access.EXPECT().CreateAuthorizationRequest(route, []string{routeTableJoinAction}, gomock.Any()).Return(&azurecheckaccessv2client.AuthorizationRequest{}, nil).AnyTimes()
	return func() validationutils.ClusterValidation {
		return validationutils.NewControlPlaneIdentitiesPermissionsClusterValidation(smi, config,
			&cachedreader.BackendIdentityAzureCachedReaders{RoleDefinitionsCachedReader: roles}, builder, tokens, "test", utilsclock.RealClock{}, true)
	}, access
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
