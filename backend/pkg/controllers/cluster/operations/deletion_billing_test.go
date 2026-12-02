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
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"

	clocktesting "k8s.io/utils/clock/testing"

	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	operationtesting "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils/operationtesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/billingcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// Fail either before or after a write commits, simulating a lost Cosmos response.
type completionFault struct {
	before, after bool
	status        coreapi.ProvisioningState
}
type completionResources struct {
	corecosmosstorage.ResourcesDBClient
	fault *completionFault
}
type completionOperations struct {
	corecosmosstorage.OperationCRUD
	fault *completionFault
}

func (db completionResources) Operations(sub string) corecosmosstorage.OperationCRUD {
	return completionOperations{db.ResourcesDBClient.Operations(sub), db.fault}
}
func (crud completionOperations) Replace(ctx context.Context, op *coreapi.Operation, opts *azcosmos.ItemOptions) (*coreapi.Operation, error) {
	if crud.fault.status == op.Status && crud.fault.before {
		crud.fault.before = false
		return nil, errors.New("operation write unavailable")
	}
	result, err := crud.OperationCRUD.Replace(ctx, op, opts)
	if err == nil && crud.fault.status == op.Status && crud.fault.after {
		crud.fault.after = false
		return nil, errors.New("operation response lost")
	}
	return result, err
}

type completionBilling struct {
	billingcosmosstorage.BillingDBClient
	fault *completionFault
}
type completionBillingCRUD struct {
	billingcosmosstorage.BillingDocCRUD
	fault *completionFault
}

func (db completionBilling) BillingDocs(sub string) billingcosmosstorage.BillingDocCRUD {
	return completionBillingCRUD{db.BillingDBClient.BillingDocs(sub), db.fault}
}
func (crud completionBillingCRUD) PatchByID(ctx context.Context, id string, patch billingcosmosstorage.BillingDocumentPatchOperations) error {
	if crud.fault.before {
		crud.fault.before = false
		return errors.New("billing write unavailable")
	}
	err := crud.BillingDocCRUD.PatchByID(ctx, id, patch)
	if err == nil && crud.fault.after {
		crud.fault.after = false
		return errors.New("billing response lost")
	}
	return err
}

func TestDeletionBillingMatchesCustomerEndTimeAcrossRetries(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		operationFault, billingFault completionFault
		fail                         bool
	}{
		{name: "success"},
		{name: "timestamp write fails", operationFault: completionFault{before: true, status: coreapi.ProvisioningStateAccepted}, fail: true},
		{name: "timestamp response lost", operationFault: completionFault{after: true, status: coreapi.ProvisioningStateAccepted}, fail: true},
		{name: "billing write fails", billingFault: completionFault{before: true}, fail: true},
		{name: "billing response lost", billingFault: completionFault{after: true}, fail: true},
		{name: "success write fails", operationFault: completionFault{before: true, status: coreapi.ProvisioningStateSucceeded}, fail: true},
		{name: "success response lost", operationFault: completionFault{after: true, status: coreapi.ProvisioningStateSucceeded}, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
			fixture := operationtesting.NewClusterTestFixture()
			op := fixture.NewOperation(cosmosstorageutils.OperationRequestDelete)
			op.Status = coreapi.ProvisioningStateAccepted
			op.ClusterDeletionBillingDocumentID = "original-incarnation"
			now := op.StartTime.Add(time.Hour)
			clock := clocktesting.NewFakePassiveClock(now)
			resources, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{op})
			require.NoError(t, err)
			billing := billingcosmosstoragetesting.NewMockBillingDBClient()
			doc := billingcosmosstorage.NewBillingDocument(op.ClusterDeletionBillingDocumentID, fixture.ClusterResourceID)
			doc.CreationTime = op.StartTime.Add(-time.Hour)
			require.NoError(t, billing.BillingDocs(doc.SubscriptionID).Create(ctx, doc))
			// A second billing document at the same ARM ID must not be touched.
			newer := billingcosmosstorage.NewBillingDocument("other-incarnation", fixture.ClusterResourceID)
			newer.CreationTime = now
			require.NoError(t, billing.BillingDocs(newer.SubscriptionID).Create(ctx, newer))
			controller := &operationClusterDelete{clock: clock, resourcesDBClient: completionResources{resources, &tc.operationFault}, billingDBClient: completionBilling{billing, &tc.billingFault}}
			err = controller.SynchronizeOperation(ctx, fixture.OperationKey())
			if tc.fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			persisted, err := resources.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
			require.NoError(t, err)
			chosen := persisted.ClusterDeletionCompletionTime
			clock.SetTime(now.Add(time.Hour))
			require.NoError(t, controller.SynchronizeOperation(ctx, fixture.OperationKey()))
			persisted, err = resources.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
			require.NoError(t, err)
			closed, err := billing.BillingDocs(doc.SubscriptionID).GetByID(ctx, doc.ID)
			require.NoError(t, err)
			status := cosmosstorageutils.ToStatus(persisted)
			require.Equal(t, coreapi.ProvisioningStateSucceeded, status.Status)
			require.NotNil(t, status.EndTime)
			require.Equal(t, status.EndTime, closed.DeletionTime, "customer endTime must be the exact hosting cutoff")
			if !chosen.IsZero() {
				require.Equal(t, chosen, *status.EndTime, "retry must retain the durable timestamp")
			}
			untouched, err := billing.BillingDocs(newer.SubscriptionID).GetByID(ctx, newer.ID)
			require.NoError(t, err)
			require.Nil(t, untouched.DeletionTime)
		})
	}
}

func TestDeletionBillingPreservesEstablishedCutoff(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	fixture := operationtesting.NewClusterTestFixture()
	op := fixture.NewOperation(cosmosstorageutils.OperationRequestDelete)
	op.ClusterDeletionBillingDocumentID = "billing"
	cutoff := op.StartTime.Add(time.Minute)
	resources, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{op})
	require.NoError(t, err)
	billing := billingcosmosstoragetesting.NewMockBillingDBClient()
	doc := billingcosmosstorage.NewBillingDocument("billing", fixture.ClusterResourceID)
	doc.CreationTime = op.StartTime.Add(-time.Hour)
	doc.DeletionTime = &cutoff
	require.NoError(t, billing.BillingDocs(doc.SubscriptionID).Create(ctx, doc))
	controller := &operationClusterDelete{clock: clocktesting.NewFakePassiveClock(cutoff.Add(time.Hour)), resourcesDBClient: resources, billingDBClient: billing}
	require.NoError(t, controller.SynchronizeOperation(ctx, fixture.OperationKey()))
	completed, err := resources.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
	require.NoError(t, err)
	require.Equal(t, &cutoff, cosmosstorageutils.ToStatus(completed).EndTime)
}

func TestDeletionBillingConcurrentCutoff(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	fixture := operationtesting.NewClusterTestFixture()
	op := fixture.NewOperation(cosmosstorageutils.OperationRequestDelete)
	op.ClusterDeletionBillingDocumentID = "billing"
	op.ClusterDeletionCompletionTime = op.StartTime.Add(time.Minute)
	resources, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{op})
	require.NoError(t, err)
	billing := billingcosmosstoragetesting.NewMockBillingDBClient()
	doc := billingcosmosstorage.NewBillingDocument("billing", fixture.ClusterResourceID)
	doc.CreationTime = op.StartTime.Add(-time.Hour)
	concurrentCutoff := op.StartTime.Add(2 * time.Minute)
	doc.DeletionTime = &concurrentCutoff
	require.NoError(t, billing.BillingDocs(doc.SubscriptionID).Create(ctx, doc))
	controller := &operationClusterDelete{clock: clocktesting.NewFakePassiveClock(concurrentCutoff.Add(time.Hour)), resourcesDBClient: resources, billingDBClient: billing}
	require.NoError(t, controller.SynchronizeOperation(ctx, fixture.OperationKey()))
	completed, err := resources.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
	require.NoError(t, err)
	require.Equal(t, &concurrentCutoff, cosmosstorageutils.ToStatus(completed).EndTime)
}

func TestDeletionBillingMissingDocumentDoesNotPublishSuccess(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	fixture := operationtesting.NewClusterTestFixture()
	op := fixture.NewOperation(cosmosstorageutils.OperationRequestDelete)
	op.ClusterDeletionBillingDocumentID = "missing"
	resources, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{op})
	require.NoError(t, err)
	controller := &operationClusterDelete{clock: clocktesting.NewFakePassiveClock(op.StartTime.Add(time.Hour)), resourcesDBClient: resources, billingDBClient: billingcosmosstoragetesting.NewMockBillingDBClient()}
	require.Error(t, controller.SynchronizeOperation(ctx, fixture.OperationKey()))
	persisted, err := resources.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
	require.NoError(t, err)
	require.False(t, persisted.Status.IsTerminal())
}

func TestDeletionBillingDoesNotDeleteRecreatedCluster(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	fixture := operationtesting.NewClusterTestFixture()
	op := fixture.NewOperation(cosmosstorageutils.OperationRequestDelete)
	op.ClusterDeletionBillingDocumentID = "old-incarnation"
	cluster := fixture.NewCluster(nil)
	cluster.ServiceProviderProperties.ClusterUID = "new-incarnation"
	cluster.ServiceProviderProperties.BillingDocumentCosmosID = "new-incarnation"
	resources, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{op, cluster})
	require.NoError(t, err)
	billing := billingcosmosstoragetesting.NewMockBillingDBClient()
	for _, id := range []string{"old-incarnation", "new-incarnation"} {
		doc := billingcosmosstorage.NewBillingDocument(id, fixture.ClusterResourceID)
		doc.CreationTime = op.StartTime
		require.NoError(t, billing.BillingDocs(doc.SubscriptionID).Create(ctx, doc))
	}
	controller := &operationClusterDelete{clock: clocktesting.NewFakePassiveClock(op.StartTime.Add(time.Hour)), resourcesDBClient: resources, billingDBClient: billing}
	require.NoError(t, controller.SynchronizeOperation(ctx, fixture.OperationKey()))
	current, err := resources.HCPClusters(cluster.ID.SubscriptionID, cluster.ID.ResourceGroupName).Get(ctx, cluster.ID.Name)
	require.NoError(t, err)
	require.Equal(t, "new-incarnation", current.ServiceProviderProperties.ClusterUID)
	newBilling, err := billing.BillingDocs(cluster.ID.SubscriptionID).GetByID(ctx, "new-incarnation")
	require.NoError(t, err)
	require.Nil(t, newBilling.DeletionTime)
	completed, err := resources.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
	require.NoError(t, err)
	oldBilling, err := billing.BillingDocs(cluster.ID.SubscriptionID).GetByID(ctx, "old-incarnation")
	require.NoError(t, err)
	require.Equal(t, cosmosstorageutils.ToStatus(completed).EndTime, oldBilling.DeletionTime)
}
