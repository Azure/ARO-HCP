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

package deletion

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	operationtesting "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils/operationtesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/azureresourcescosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/billingcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// Simulate failure before commit and a lost response after commit at each write.
type completionFault struct{ before, after bool }

func (f *completionFault) write(write func() error) error {
	if f.before {
		f.before = false
		return errors.New("write unavailable")
	}
	if err := write(); err != nil {
		return err
	}
	if f.after {
		f.after = false
		return errors.New("write response lost")
	}
	return nil
}

type completionResources struct {
	corecosmosstorage.ResourcesDBClient
	operationFault, deletionFault *completionFault
}
type completionOperations struct {
	corecosmosstorage.OperationCRUD
	fault *completionFault
}

func (db completionResources) Operations(sub string) corecosmosstorage.OperationCRUD {
	return completionOperations{db.ResourcesDBClient.Operations(sub), db.operationFault}
}
func (crud completionOperations) Replace(ctx context.Context, op *coreapi.Operation, opts *azcosmos.ItemOptions) (result *coreapi.Operation, err error) {
	err = crud.fault.write(func() error { var err error; result, err = crud.OperationCRUD.Replace(ctx, op, opts); return err })
	return
}

type completionClusters struct {
	corecosmosstorage.HCPClusterCRUD
	fault *completionFault
}

func (db completionResources) HCPClusters(sub, rg string) corecosmosstorage.HCPClusterCRUD {
	return completionClusters{db.ResourcesDBClient.HCPClusters(sub, rg), db.deletionFault}
}
func (crud completionClusters) Delete(ctx context.Context, name string) error {
	return crud.fault.write(func() error { return crud.HCPClusterCRUD.Delete(ctx, name) })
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
func (crud completionBillingCRUD) PatchByClusterID(ctx context.Context, id *azcorearm.ResourceID, patch billingcosmosstorage.BillingDocumentPatchOperations) error {
	return crud.fault.write(func() error { return crud.BillingDocCRUD.PatchByClusterID(ctx, id, patch) })
}

func TestDeletionCompletionTimeSurvivesRetries(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		operation, billing, deletion completionFault
	}{
		{name: "success"},
		{name: "operation write fails", operation: completionFault{before: true}},
		{name: "operation response lost", operation: completionFault{after: true}},
		{name: "billing write fails", billing: completionFault{before: true}},
		{name: "billing response lost", billing: completionFault{after: true}},
		{name: "cluster delete fails", deletion: completionFault{before: true}},
		{name: "cluster delete response lost", deletion: completionFault{after: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
			fixture := operationtesting.NewClusterTestFixture()
			op := fixture.NewOperation(cosmosstorageutils.OperationRequestDelete)
			op.StartTime = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
			now := op.StartTime.Add(time.Hour)
			clock := clocktesting.NewFakePassiveClock(now)
			cluster := fixture.NewCluster(nil)
			cluster.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: op.StartTime}
			cluster.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: op.StartTime}
			cluster.ServiceProviderProperties.ClusterServiceID = nil
			resources, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, op})
			require.NoError(t, err)
			billing := billingcosmosstoragetesting.NewMockBillingDBClient()
			doc := billingcosmosstorage.NewBillingDocument("billing", cluster.ID)
			doc.CreationTime = op.StartTime.Add(-time.Hour)
			require.NoError(t, billing.BillingDocs(doc.SubscriptionID).Create(ctx, doc))
			controller := &clusterDeletionController{
				clusterLister:                &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}},
				serviceProviderClusterLister: &corelistertesting.SliceServiceProviderClusterLister{},
				resourcesDBClient:            completionResources{resources, &tc.operation, &tc.deletion},
				billingDBClient:              completionBilling{billing, &tc.billing},
				azureResourcesDBClient:       azureresourcescosmosstoragetesting.NewMockAzureResourcesDBClient(), passiveClock: clock,
			}
			key := controllerutils.HCPClusterKey{SubscriptionID: cluster.ID.SubscriptionID, ResourceGroupName: cluster.ID.ResourceGroupName, HCPClusterName: cluster.ID.Name}
			err = controller.SyncOnce(ctx, key)
			if tc.name == "success" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			persisted, err := resources.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
			require.NoError(t, err)
			chosen := persisted.ClusterDeletionCompletionTime
			if tc.name == "operation write fails" || tc.name == "operation response lost" || tc.name == "billing write fails" {
				_, err = resources.HCPClusters(cluster.ID.SubscriptionID, cluster.ID.ResourceGroupName).Get(ctx, cluster.ID.Name)
				require.NoError(t, err, "cluster must remain until billing is stopped")
			}
			clock.SetTime(now.Add(time.Hour))
			require.NoError(t, controller.SyncOnce(ctx, key))
			persisted, err = resources.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
			require.NoError(t, err)
			if !chosen.IsZero() {
				require.Equal(t, chosen, persisted.ClusterDeletionCompletionTime)
			}
			closed, err := billing.BillingDocs(doc.SubscriptionID).GetByID(ctx, doc.ID)
			require.NoError(t, err)
			require.Equal(t, &persisted.ClusterDeletionCompletionTime, closed.DeletionTime)
			_, err = resources.HCPClusters(cluster.ID.SubscriptionID, cluster.ID.ResourceGroupName).Get(ctx, cluster.ID.Name)
			require.True(t, cosmosstorageutils.IsNotFoundError(err))
			// Operation publication happens later and must still expose the cutoff.
			clock.SetTime(now.Add(2 * time.Hour))
			publicationFault := &completionFault{before: true}
			publicationDB := completionResources{resources, publicationFault, &completionFault{}}
			require.Error(t, operationbase.SetDeleteOperationAsCompleted(ctx, clock, publicationDB, persisted, nil))
			clock.SetTime(now.Add(3 * time.Hour))
			require.NoError(t, operationbase.SetDeleteOperationAsCompleted(ctx, clock, resources, persisted, nil))
			completed, err := resources.Operations(op.OperationID.SubscriptionID).Get(ctx, op.OperationID.Name)
			require.NoError(t, err)
			require.Equal(t, closed.DeletionTime, cosmosstorageutils.ToStatus(completed).EndTime)
		})
	}
}
