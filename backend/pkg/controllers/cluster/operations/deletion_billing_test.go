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
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"

	"k8s.io/client-go/tools/cache"
	clocktesting "k8s.io/utils/clock/testing"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	operationtesting "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils/operationtesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// newLinkedBillingRecord returns the billing record of the cluster with the
// given resource ID and UID.
func newLinkedBillingRecord(t *testing.T, clusterResourceID *azcorearm.ResourceID, clusterUID string) *billingapi.BillingRecord {
	t.Helper()
	cluster := &coreapi.Cluster{}
	cluster.ID = clusterResourceID
	cluster.ServiceProviderProperties.ClusterUID = clusterUID
	record, err := billingapi.NewBillingRecord(cluster)
	require.NoError(t, err, "building the linked billing record")
	return record
}

func TestDeleteCompletionUsesExplicitBillingLink(t *testing.T) {
	for _, tc := range []struct {
		name          string
		link          bool
		missing       bool
		open          bool
		wrongIdentity bool
		wrongResource bool
		nilResource   bool
		upperCase     bool
	}{
		{name: "linked"},
		{name: "absent link", link: true},
		{name: "linked document missing", missing: true},
		{name: "linked cutoff not observed yet", open: true},
		{name: "wrong subscription", wrongIdentity: true},
		{name: "wrong resource", wrongResource: true},
		{name: "missing resource identity", nilResource: true},
		{name: "case-insensitive resource identity", upperCase: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
			fixture := operationtesting.NewClusterTestFixture()
			op := fixture.NewOperation(cosmosstorageutils.OperationRequestDelete)
			if !tc.link {
				op.BillingDocumentID = "original-billing"
			}
			now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
			cutoff := now.Add(-time.Minute)
			// A retry's start can be after an existing cutoff; preserve the cutoff.
			op.StartTime = now.Add(-30 * time.Second)
			db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{op})
			require.NoError(t, err)
			indexer := cache.NewIndexer(cache.DeletionHandlingMetaNamespaceKeyFunc, cache.Indexers{})
			doc := newLinkedBillingRecord(t, fixture.ClusterResourceID, "original-billing")
			doc.DeletionTime = &cutoff
			if tc.open {
				doc.DeletionTime = nil
			}
			if tc.wrongIdentity {
				doc.ClusterResourceID, err = azcorearm.ParseResourceID(strings.Replace(fixture.ClusterResourceID.String(), fixture.ClusterResourceID.SubscriptionID, "different-subscription", 1))
				require.NoError(t, err)
			}
			if tc.upperCase {
				doc.ClusterResourceID, err = azcorearm.ParseResourceID(strings.ToUpper(fixture.ClusterResourceID.String()))
				require.NoError(t, err)
			}
			if tc.wrongResource {
				doc.ClusterResourceID = op.OperationID
			}
			if tc.nilResource {
				doc.ClusterResourceID = nil
			}
			if !tc.missing {
				require.NoError(t, indexer.Add(doc))
			}
			other := newLinkedBillingRecord(t, fixture.ClusterResourceID, "other-incarnation")
			other.DeletionTime = &now
			require.NoError(t, indexer.Add(other))
			controller := &operationClusterDelete{clock: clocktesting.NewFakePassiveClock(now), resourcesDBClient: db, billingLister: corelisters.NewBillingLister(indexer)}
			if tc.link {
				controller.billingLister = nil
			} // No lookup at all without the explicit link.
			err = controller.SynchronizeOperation(ctx, fixture.OperationKey())
			if tc.missing || tc.open {
				require.Error(t, err)
				pending, getErr := db.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
				require.NoError(t, getErr)
				require.False(t, pending.Status.IsTerminal())
				// The cache catches up; retry must use the recorded cutoff, not now.
				doc.DeletionTime = &cutoff
				require.NoError(t, indexer.Update(doc))
				controller.clock = clocktesting.NewFakePassiveClock(now.Add(time.Hour))
				err = controller.SynchronizeOperation(ctx, fixture.OperationKey())
			}
			require.NoError(t, err)
			completed, err := db.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
			require.NoError(t, err)
			if tc.wrongIdentity || tc.wrongResource || tc.nilResource {
				require.Equal(t, coreapi.ProvisioningStateFailed, completed.Status)
				require.NotNil(t, completed.Error)
				require.Equal(t, coreapi.CloudErrorCodeInternalServerError, completed.Error.Code)
				require.Equal(t, &now, cosmosstorageutils.ToStatus(completed).EndTime)
				controller.clock = clocktesting.NewFakePassiveClock(now.Add(time.Hour))
				require.NoError(t, controller.SynchronizeOperation(ctx, fixture.OperationKey()))
				repeated, err := db.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
				require.NoError(t, err)
				require.Equal(t, completed, repeated, "terminal failure must not be retried")
				require.Equal(t, &cutoff, doc.DeletionTime, "billing cutoff is unchanged")
				return
			}
			want := cutoff
			if tc.link {
				want = now
			}
			require.Equal(t, coreapi.ProvisioningStateSucceeded, completed.Status)
			require.Equal(t, &want, cosmosstorageutils.ToStatus(completed).EndTime)
			require.Equal(t, &now, other.DeletionTime, "unrelated billing is unchanged")
		})
	}
}

type completionWriteFailure struct {
	corecosmosstorage.ResourcesDBClient
	failed      bool
	afterCommit bool
}
type completionOperationCRUD struct {
	corecosmosstorage.OperationCRUD
	db *completionWriteFailure
}

func (db *completionWriteFailure) Operations(sub string) corecosmosstorage.OperationCRUD {
	return completionOperationCRUD{db.ResourcesDBClient.Operations(sub), db}
}
func (crud completionOperationCRUD) Replace(ctx context.Context, op *coreapi.Operation, opts *azcosmos.ItemOptions) (*coreapi.Operation, error) {
	if !crud.db.failed {
		crud.db.failed = true
		if crud.db.afterCommit {
			if _, err := crud.OperationCRUD.Replace(ctx, op, opts); err != nil {
				return nil, err
			}
		}
		return nil, errors.New("write response unavailable")
	}
	return crud.OperationCRUD.Replace(ctx, op, opts)
}

func TestDeleteCompletionRetryKeepsBillingCutoff(t *testing.T) {
	for _, afterCommit := range []bool{false, true} {
		t.Run(map[bool]string{false: "write failed", true: "response lost"}[afterCommit], func(t *testing.T) {
			ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
			fixture := operationtesting.NewClusterTestFixture()
			op := fixture.NewOperation(cosmosstorageutils.OperationRequestDelete)
			op.BillingDocumentID = "billing"
			resources, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{op})
			require.NoError(t, err)
			cutoff := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
			doc := newLinkedBillingRecord(t, fixture.ClusterResourceID, "billing")
			doc.DeletionTime = &cutoff
			indexer := cache.NewIndexer(cache.DeletionHandlingMetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, indexer.Add(doc))
			controller := &operationClusterDelete{clock: clocktesting.NewFakePassiveClock(cutoff.Add(time.Hour)), resourcesDBClient: &completionWriteFailure{ResourcesDBClient: resources, afterCommit: afterCommit}, billingLister: corelisters.NewBillingLister(indexer)}
			require.Error(t, controller.SynchronizeOperation(ctx, fixture.OperationKey()))
			controller.clock = clocktesting.NewFakePassiveClock(cutoff.Add(2 * time.Hour))
			require.NoError(t, controller.SynchronizeOperation(ctx, fixture.OperationKey()))
			completed, err := resources.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
			require.NoError(t, err)
			require.Equal(t, &cutoff, cosmosstorageutils.ToStatus(completed).EndTime)
		})
	}
}
