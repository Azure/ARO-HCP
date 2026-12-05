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

package namespacedeletion

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	azureclient "github.com/Azure/ARO-HCP/backend/pkg/azure/client"
	backendcontrollerutils "github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/fleetcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/kubeappliercosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listers/fleetlisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

var errInjectedFleetWrite = errors.New("injected Fleet status write failure")

type failingFleetClient struct {
	fleetcosmosstorage.FleetDBClient
}

func (c failingFleetClient) Stamps() fleetcosmosstorage.StampsCRUD {
	return failingStampsCRUD{StampsCRUD: c.FleetDBClient.Stamps()}
}

type failingStampsCRUD struct{ fleetcosmosstorage.StampsCRUD }

func (c failingStampsCRUD) ManagementClusters(stamp string) fleetcosmosstorage.ManagementClustersCRUD {
	return failingManagementClustersCRUD{ManagementClustersCRUD: c.StampsCRUD.ManagementClusters(stamp)}
}

type failingManagementClustersCRUD struct {
	fleetcosmosstorage.ManagementClustersCRUD
}

func (c failingManagementClustersCRUD) NamespaceDeletions() cosmosstorageutils.ValidatingResourceCRUD[fleetapi.NamespaceDeletion, *fleetapi.NamespaceDeletion] {
	return failingNamespaceDeletionCRUD{ValidatingResourceCRUD: c.ManagementClustersCRUD.NamespaceDeletions()}
}

type failingNamespaceDeletionCRUD struct {
	cosmosstorageutils.ValidatingResourceCRUD[fleetapi.NamespaceDeletion, *fleetapi.NamespaceDeletion]
}

func (failingNamespaceDeletionCRUD) Replace(context.Context, *fleetapi.NamespaceDeletion, *fleetapi.NamespaceDeletion, *azcosmos.ItemOptions) (*fleetapi.NamespaceDeletion, error) {
	return nil, errInjectedFleetWrite
}

func observedReadDesire(t *testing.T, stamp, name string, target kubeapplierapi.ResourceReference, object any) *kubeapplierapi.ReadDesire {
	t.Helper()
	managementCluster, err := fleetapihelpers.ToManagementClusterResourceID(stamp)
	require.NoError(t, err)
	desire := controllerutil.BuildReadDesire(
		kubeapplierapihelpers.ToManagementClusterScopedReadDesireResourceIDString(stamp, name), managementCluster, target)
	meta.SetStatusCondition(&desire.Status.Conditions, metav1.Condition{
		Type: kubeapplierapi.ConditionTypeSuccessful, Status: metav1.ConditionTrue, Reason: "NoErrors", Message: "observed",
	})
	if object != nil {
		content, err := json.Marshal(object)
		require.NoError(t, err)
		desire.Status.KubeContent = &runtime.RawExtension{Raw: content}
	}
	return desire
}

func TestNamespaceDeletionRejectsOtherEnvironmentBeforePublishingDesires(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	const stamp = "stamp"
	namespaceName := "ocm-arohcpstg-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	key := backendcontrollerutils.NamespaceDeletionKey{StampIdentifier: stamp, Name: namespaceName}
	resourceID, err := fleetapihelpers.ToNamespaceDeletionResourceID(stamp, namespaceName)
	require.NoError(t, err)
	request := &fleetapi.NamespaceDeletion{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: stamp},
		Spec: fleetapi.NamespaceDeletionSpec{
			ManagementClusterName:      fleetapi.ManagementClusterResourceName,
			HostedClusterNamespaceName: namespaceName,
			HostedClusterName:          "hcp1",
			RequestReason:              "test environment guard",
		},
	}
	fleetDB, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, []any{request})
	require.NoError(t, err)
	managementCluster, err := fleetapihelpers.ToManagementClusterResourceID(stamp)
	require.NoError(t, err)
	client := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
	clients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
	clients.Register(managementCluster, client)
	syncer := &namespaceDeletionSyncer{
		fleetDBClient: fleetDB, kubeApplierDBClients: clients,
		config: Config{EnvIdentifier: "arohcpprod"},
	}
	require.NoError(t, syncer.SyncOnce(ctx, key))
	stored, err := fleetDB.Stamps().ManagementClusters(stamp).NamespaceDeletions().Get(ctx, namespaceName)
	require.NoError(t, err)
	require.True(t, meta.IsStatusConditionTrue(stored.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionStopped))
	readCRUD, err := client.ReadDesiresForManagementCluster(stamp)
	require.NoError(t, err)
	_, err = readCRUD.Get(ctx, ReadDesireNameFor(namespaceName))
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "a wrong-environment request must not publish a read desire")
	requireNoApplyDesires(t, ctx, client)
}

func TestNamespaceDeletionPersistsStopBeforeReadDesireRetirement(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	const stamp = "stamp"
	namespaceName := "ocm-arohcpstg-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	key := backendcontrollerutils.NamespaceDeletionKey{StampIdentifier: stamp, Name: namespaceName}
	resourceID, err := fleetapihelpers.ToNamespaceDeletionResourceID(stamp, namespaceName)
	require.NoError(t, err)
	request := &fleetapi.NamespaceDeletion{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: stamp},
		Spec: fleetapi.NamespaceDeletionSpec{
			ManagementClusterName:      fleetapi.ManagementClusterResourceName,
			HostedClusterNamespaceName: namespaceName,
			HostedClusterName:          "hcp1",
			RequestReason:              "test eligibility and retention",
		},
	}
	fleetDB, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, []any{request})
	require.NoError(t, err)
	crud := fleetDB.Stamps().ManagementClusters(stamp).NamespaceDeletions()
	request, err = crud.Get(ctx, namespaceName)
	require.NoError(t, err)
	indexer := cache.NewIndexer(func(obj any) (string, error) {
		return strings.ToLower(obj.(*fleetapi.NamespaceDeletion).ResourceID.String()), nil
	}, cache.Indexers{})
	require.NoError(t, indexer.Add(request))
	clients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
	syncer := &namespaceDeletionSyncer{
		fleetDBClient: fleetDB, kubeApplierDBClients: clients,
		requestLister: fleetlisters.NewNamespaceDeletionLister(indexer),
		config:        Config{EnvIdentifier: "arohcpprod"},
	}
	require.NoError(t, syncer.SyncOnce(ctx, key))
	require.Empty(t, request.Status.Conditions, "the cached request must not be mutated")
	stored, err := crud.Get(ctx, namespaceName)
	require.NoError(t, err)
	require.True(t, meta.IsStatusConditionTrue(stored.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionStopped))
	require.Nil(t, stored.Status.CompletedAt)
	require.NoError(t, indexer.Update(stored))
	require.ErrorContains(t, syncer.SyncOnce(ctx, key), "cannot confirm desires were retired")

	managementCluster, err := fleetapihelpers.ToManagementClusterResourceID(stamp)
	require.NoError(t, err)
	clients.Register(managementCluster, kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient())
	require.NoError(t, syncer.SyncOnce(ctx, key))
	stored, err = crud.Get(ctx, namespaceName)
	require.NoError(t, err)
	require.NotNil(t, stored.Status.CompletedAt)

	expired := stored.DeepCopy()
	old := metav1.NewTime(time.Now().Add(-terminalRetentionPeriod - time.Hour))
	expired.Status.CompletedAt = &old
	expired, err = crud.Replace(ctx, expired, stored, nil)
	require.NoError(t, err)
	require.NoError(t, indexer.Update(expired))
	require.NoError(t, syncer.SyncOnce(ctx, key))
	_, err = crud.Get(ctx, namespaceName)
	require.True(t, cosmosstorageutils.IsNotFoundError(err))
}

func TestNamespaceDeletionUnavailableOwnershipIsRetryable(t *testing.T) {
	request := &fleetapi.NamespaceDeletion{}
	cause := errors.New("Cosmos lookup failed")
	stop := &ownershipStop{degraded: true, reason: reasonOwnershipCheckFailed, message: cause.Error(), cause: cause}
	err := stop.apply(request)
	require.ErrorIs(t, err, cause)
	require.True(t, meta.IsStatusConditionTrue(request.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionDegraded))
	require.False(t, meta.IsStatusConditionTrue(request.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionStopped))
}

func TestNamespaceDeletionOwnershipChecksApplyDesireWithReadDesireName(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	const stamp = "stamp"
	namespaceName := "ocm-arohcpprod-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	key := backendcontrollerutils.NamespaceDeletionKey{StampIdentifier: stamp, Name: namespaceName}
	relationship, err := fleetapihelpers.RelateHostedClusterNamespace(namespaceName, "hcp1", "arohcpprod")
	require.NoError(t, err)
	managementCluster, err := fleetapihelpers.ToManagementClusterResourceID(stamp)
	require.NoError(t, err)
	desireID, err := azcorearm.ParseResourceID(kubeapplierapihelpers.ToManagementClusterScopedApplyDesireResourceIDString(stamp, ReadDesireNameFor(namespaceName)))
	require.NoError(t, err)
	desire := &kubeapplierapi.ApplyDesire{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: desireID, PartitionKey: managementCluster.String()},
		Spec: kubeapplierapi.ApplyDesireSpec{
			ManagementCluster: managementCluster,
			Type:              kubeapplierapi.ApplyDesireTypeServerSideApply,
			TargetItem:        kubeapplierapi.ResourceReference{Resource: "namespaces", Name: namespaceName},
			ServerSideApply: &kubeapplierapi.ServerSideApplyConfig{
				KubeContent: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"` + namespaceName + `"}}`)},
			},
		},
	}
	client, err := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClientWithResources(ctx, []any{desire})
	require.NoError(t, err)
	clients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
	clients.Register(managementCluster, client)
	syncer := &namespaceDeletionSyncer{resourcesDBClient: corecosmosstoragetesting.NewMockResourcesDBClient(), kubeApplierDBClients: clients}
	request := &fleetapi.NamespaceDeletion{Spec: fleetapi.NamespaceDeletionSpec{HostedClusterNamespaceName: namespaceName}}
	stop := syncer.checkHostedClusterOrphaned(ctx, key, request, relationship)
	require.NotNil(t, stop)
	require.Equal(t, reasonActiveDesirePresent, stop.reason)
}

func requireNoApplyDesires(t *testing.T, ctx context.Context, client *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
	t.Helper()
	desires, err := client.Listers().ApplyDesires().List(ctx, nil)
	require.NoError(t, err)
	for _, desire := range desires.Items(ctx) {
		t.Fatalf("eligibility must not publish an ApplyDesire: %s", desire.ResourceID)
	}
	require.NoError(t, desires.GetError())
}

func TestNamespaceDeletionReportsManagedResourceGroupState(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	const (
		stamp             = "stamp"
		namespaceName     = "ocm-arohcpprod-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		hostedClusterName = "hcp1"
		subscriptionID    = "11111111-1111-1111-1111-111111111111"
		tenantID          = "test-tenant"
	)
	key := backendcontrollerutils.NamespaceDeletionKey{StampIdentifier: stamp, Name: namespaceName}
	managementCluster, err := fleetapihelpers.ToManagementClusterResourceID(stamp)
	require.NoError(t, err)
	client := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
	clients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
	clients.Register(managementCluster, client)
	readIndexer := cache.NewIndexer(func(obj interface{}) (string, error) {
		return strings.ToLower(obj.(*kubeapplierapi.ReadDesire).ResourceID.String()), nil
	}, cache.Indexers{})
	now := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	hostedNamespace := map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{
		"name": namespaceName, "uid": "namespace-uid", "deletionTimestamp": now,
	}}
	controlPlaneNamespace := map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{
		"name": namespaceName + "-" + hostedClusterName, "uid": "control-plane-uid", "deletionTimestamp": now,
	}}
	hostedCluster := map[string]any{
		"apiVersion": "hypershift.openshift.io/v1beta1", "kind": "HostedCluster",
		"metadata": map[string]any{"name": hostedClusterName, "namespace": namespaceName, "uid": "hosted-cluster-uid", "deletionTimestamp": now},
		"spec": map[string]any{"platform": map[string]any{"azure": map[string]any{
			"subscriptionID": subscriptionID, "resourceGroup": "managed-rg",
		}}},
	}
	for _, item := range []struct {
		name   string
		target kubeapplierapi.ResourceReference
		object any
	}{
		{ReadDesireNameFor(namespaceName), namespaceTargetFor(namespaceName), hostedNamespace},
		{HostedClusterReadDesireNameFor(namespaceName), hostedClusterTargetFor(namespaceName, hostedClusterName), hostedCluster},
		{ControlPlaneNamespaceReadDesireNameFor(namespaceName), namespaceTargetFor(namespaceName + "-" + hostedClusterName), controlPlaneNamespace},
	} {
		require.NoError(t, readIndexer.Add(observedReadDesire(t, stamp, item.name, item.target, item.object)))
	}
	resourcesDB := corecosmosstoragetesting.NewMockResourcesDBClient()
	subscriptionResourceID, err := azcorearm.ParseResourceID("/subscriptions/" + subscriptionID)
	require.NoError(t, err)
	tenantIDValue := tenantID
	_, err = resourcesDB.Subscriptions().Create(ctx, &coreapi.Subscription{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: subscriptionResourceID, PartitionKey: subscriptionID},
		Properties:     &coreapi.SubscriptionProperties{TenantId: &tenantIDValue},
	}, nil)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	builder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	rgClient := azureclient.NewMockResourceGroupsClient(ctrl)
	builder.EXPECT().ResourceGroupsClient(tenantID, subscriptionID).Return(rgClient, nil).AnyTimes()
	syncer := &namespaceDeletionSyncer{
		resourcesDBClient: resourcesDB, kubeApplierDBClients: clients,
		readDesireLister:      kubeapplierlisters.NewReadDesireLister(readIndexer),
		azureFPAClientBuilder: builder,
		config:                Config{EnvIdentifier: "arohcpprod", MinimumDwell: time.Hour},
	}
	request := &fleetapi.NamespaceDeletion{
		Spec: fleetapi.NamespaceDeletionSpec{
			ManagementClusterName:      fleetapi.ManagementClusterResourceName,
			HostedClusterNamespaceName: namespaceName, HostedClusterName: hostedClusterName,
		},
		Status: fleetapi.NamespaceDeletionStatus{
			NamespaceUID: "namespace-uid", HostedClusterUID: "hosted-cluster-uid",
			ControlPlaneNamespaceUID: "control-plane-uid",
		},
	}
	for _, tc := range []struct {
		state  string
		reason string
	}{
		{"Deleting", reasonWaitingForManagedResourceGroupDeletion},
		{"Updating", reasonWaitingForManagedResourceGroupDeletion},
		{"Succeeded", reasonManagedResourceGroupPresent},
		{"Failed", reasonManagedResourceGroupDeletionFailed},
	} {
		t.Run(tc.state, func(t *testing.T) {
			rgClient.EXPECT().Get(ctx, "managed-rg", nil).Return(armresources.ResourceGroupsClientGetResponse{
				ResourceGroup: armresources.ResourceGroup{Properties: &armresources.ResourceGroupProperties{ProvisioningState: &tc.state}},
			}, nil)
			reconciled := request.DeepCopy()
			require.NoError(t, syncer.reconcile(ctx, key, reconciled))
			require.False(t, meta.IsStatusConditionTrue(reconciled.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionStopped))
			complete := meta.FindStatusCondition(reconciled.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete)
			require.NotNil(t, complete)
			require.Equal(t, metav1.ConditionFalse, complete.Status)
			require.Equal(t, tc.reason, complete.Reason)
			requireNoApplyDesires(t, ctx, client)
		})
	}

}

func TestNamespaceDeletionPinsIdentityAndReportsEligibilityAfterRestart(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	const (
		stamp             = "stamp"
		hostedClusterName = "hcp1"
		clusterID         = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		subscriptionID    = "11111111-1111-1111-1111-111111111111"
	)
	namespaceName := "ocm-arohcpprod-" + clusterID
	cpNamespaceName := namespaceName + "-" + hostedClusterName
	key := backendcontrollerutils.NamespaceDeletionKey{StampIdentifier: stamp, Name: namespaceName}
	requestResourceID, err := fleetapihelpers.ToNamespaceDeletionResourceID(stamp, namespaceName)
	require.NoError(t, err)
	request := &fleetapi.NamespaceDeletion{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: requestResourceID, PartitionKey: stamp},
		Spec: fleetapi.NamespaceDeletionSpec{
			ManagementClusterName:      fleetapi.ManagementClusterResourceName,
			HostedClusterNamespaceName: namespaceName, HostedClusterName: hostedClusterName,
			RequestReason: "test stuck cluster cleanup",
		},
	}
	fleetDB, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, []any{request})
	require.NoError(t, err)
	resourcesDB := corecosmosstoragetesting.NewMockResourcesDBClient()
	subscriptionARMID, err := azcorearm.ParseResourceID("/subscriptions/" + subscriptionID)
	require.NoError(t, err)
	tenantID := "tenant"
	_, err = resourcesDB.Subscriptions().Create(ctx, &coreapi.Subscription{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: subscriptionARMID, PartitionKey: subscriptionID},
		Properties:     &coreapi.SubscriptionProperties{TenantId: &tenantID},
	}, nil)
	require.NoError(t, err)

	managementCluster, err := fleetapihelpers.ToManagementClusterResourceID(stamp)
	require.NoError(t, err)
	client := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
	clients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
	clients.Register(managementCluster, client)
	readIndexer := cache.NewIndexer(func(obj interface{}) (string, error) {
		return strings.ToLower(obj.(*kubeapplierapi.ReadDesire).ResourceID.String()), nil
	}, cache.Indexers{})
	deletedAt := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	objects := []struct {
		name   string
		target kubeapplierapi.ResourceReference
		object any
	}{
		{ReadDesireNameFor(namespaceName), namespaceTargetFor(namespaceName), map[string]any{
			"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{
				"name": namespaceName, "uid": "namespace-uid", "deletionTimestamp": deletedAt,
			},
		}},
		{HostedClusterReadDesireNameFor(namespaceName), hostedClusterTargetFor(namespaceName, hostedClusterName), map[string]any{
			"apiVersion": "hypershift.openshift.io/v1beta1", "kind": "HostedCluster", "metadata": map[string]any{
				"name": hostedClusterName, "namespace": namespaceName, "uid": "hosted-cluster-uid", "deletionTimestamp": deletedAt,
			},
			"spec": map[string]any{"platform": map[string]any{"azure": map[string]any{
				"subscriptionID": subscriptionID, "resourceGroup": "managed-rg",
			}}},
		}},
		{ControlPlaneNamespaceReadDesireNameFor(namespaceName), namespaceTargetFor(cpNamespaceName), map[string]any{
			"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{
				"name": cpNamespaceName, "uid": "control-plane-uid", "deletionTimestamp": deletedAt,
			},
			"status": map[string]any{"conditions": []metav1.Condition{{
				Type: "NamespaceContentRemaining", Status: metav1.ConditionTrue, Message: "pods are still present",
			}}},
		}},
	}
	readCRUD, err := client.ReadDesiresForManagementCluster(stamp)
	require.NoError(t, err)
	for _, item := range objects {
		desire := observedReadDesire(t, stamp, item.name, item.target, item.object)
		_, err := readCRUD.Create(ctx, desire, nil)
		require.NoError(t, err)
		require.NoError(t, readIndexer.Add(desire))
	}

	ctrl := gomock.NewController(t)
	builder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	rgClient := azureclient.NewMockResourceGroupsClient(ctrl)
	builder.EXPECT().ResourceGroupsClient(tenantID, subscriptionID).Return(rgClient, nil).AnyTimes()
	rgClient.EXPECT().Get(gomock.Any(), "managed-rg", nil).
		Return(armresources.ResourceGroupsClientGetResponse{}, &azcore.ResponseError{StatusCode: 404}).AnyTimes()
	syncer := &namespaceDeletionSyncer{
		fleetDBClient: fleetDB, resourcesDBClient: resourcesDB, kubeApplierDBClients: clients,
		readDesireLister:      kubeapplierlisters.NewReadDesireLister(readIndexer),
		azureFPAClientBuilder: builder,
		config:                Config{EnvIdentifier: "arohcpprod", MinimumDwell: time.Hour},
	}
	for range 3 {
		require.NoError(t, syncer.SyncOnce(ctx, key))
	}
	crud := fleetDB.Stamps().ManagementClusters(stamp).NamespaceDeletions()
	persisted, err := crud.Get(ctx, namespaceName)
	require.NoError(t, err)
	require.Equal(t, "namespace-uid", persisted.Status.NamespaceUID)
	require.Equal(t, "hosted-cluster-uid", persisted.Status.HostedClusterUID)
	require.Equal(t, "control-plane-uid", persisted.Status.ControlPlaneNamespaceUID)
	require.Equal(t, reasonObservationPending, meta.FindStatusCondition(persisted.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete).Reason)

	syncer.fleetDBClient = failingFleetClient{FleetDBClient: fleetDB}
	require.ErrorIs(t, syncer.SyncOnce(ctx, key), errInjectedFleetWrite)
	persisted, err = crud.Get(ctx, namespaceName)
	require.NoError(t, err)
	require.Equal(t, reasonObservationPending, meta.FindStatusCondition(persisted.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete).Reason)
	requireNoApplyDesires(t, ctx, client)

	restarted := *syncer
	restarted.fleetDBClient = fleetDB
	syncer = &restarted
	require.NoError(t, syncer.SyncOnce(ctx, key))
	require.NoError(t, syncer.SyncOnce(ctx, key))
	persisted, err = crud.Get(ctx, namespaceName)
	require.NoError(t, err)
	complete := meta.FindStatusCondition(persisted.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete)
	require.NotNil(t, complete)
	require.Equal(t, metav1.ConditionFalse, complete.Status)
	require.Equal(t, reasonAwaitingExecutor, complete.Reason)
	require.Contains(t, complete.Message, cpNamespaceName)
	require.Contains(t, complete.Message, "CAPI Machines")
	require.Contains(t, complete.Message, "NamespaceContentRemaining=True: pods are still present")
	require.Empty(t, persisted.Status.CleanupIntent)
	require.Nil(t, persisted.Status.CompletedAt)
	requireNoApplyDesires(t, ctx, client)

	syncer.config.MinimumDwell = 3 * time.Hour
	require.NoError(t, syncer.SyncOnce(ctx, key))
	persisted, err = crud.Get(ctx, namespaceName)
	require.NoError(t, err)
	require.Equal(t, reasonDwellNotElapsed, meta.FindStatusCondition(persisted.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete).Reason)
	syncer.config.MinimumDwell = time.Hour

	spcResourceID, err := azcorearm.ParseResourceID(coreapihelpers.ToServiceProviderClusterResourceIDString(subscriptionID, "rg", "cluster"))
	require.NoError(t, err)
	spc := &coreapi.ServiceProviderCluster{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: spcResourceID, PartitionKey: subscriptionID},
	}
	spc.Spec.ManagementClusterResourceID = managementCluster
	spc.Status.HostedClusterNamespace = namespaceName
	_, err = resourcesDB.ServiceProviderClusters(subscriptionID, "rg", "cluster").Create(ctx, spc, nil)
	require.NoError(t, err)
	require.NoError(t, syncer.SyncOnce(ctx, key))
	persisted, err = fleetDB.Stamps().ManagementClusters(stamp).NamespaceDeletions().Get(ctx, namespaceName)
	require.NoError(t, err)
	require.True(t, meta.IsStatusConditionTrue(persisted.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionStopped))
	_, err = readCRUD.Get(ctx, ReadDesireNameFor(namespaceName))
	require.NoError(t, err, "the stop must be persisted before retirement")
	require.NoError(t, syncer.SyncOnce(ctx, key))
	for _, name := range readDesireNames(namespaceName) {
		_, err = readCRUD.Get(ctx, name)
		require.True(t, cosmosstorageutils.IsNotFoundError(err))
	}
	requireNoApplyDesires(t, ctx, client)
}

func TestNamespaceDeletionCompletesOnlyAfterObservedNamespaceAbsence(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	const stamp = "stamp"
	const hostedClusterName = "hcp1"
	namespaceName := "ocm-arohcpprod-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	key := backendcontrollerutils.NamespaceDeletionKey{StampIdentifier: stamp, Name: namespaceName}
	requestResourceID, err := fleetapihelpers.ToNamespaceDeletionResourceID(stamp, namespaceName)
	require.NoError(t, err)
	request := &fleetapi.NamespaceDeletion{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: requestResourceID, PartitionKey: stamp},
		Spec: fleetapi.NamespaceDeletionSpec{
			ManagementClusterName:      fleetapi.ManagementClusterResourceName,
			HostedClusterNamespaceName: namespaceName,
			HostedClusterName:          hostedClusterName,
			RequestReason:              "complete an orphaned namespace cleanup",
		},
	}
	fleetDB, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, []any{request})
	require.NoError(t, err)
	managementCluster, err := fleetapihelpers.ToManagementClusterResourceID(stamp)
	require.NoError(t, err)
	client := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
	clients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
	clients.Register(managementCluster, client)
	readIndexer := cache.NewIndexer(func(obj interface{}) (string, error) {
		return strings.ToLower(obj.(*kubeapplierapi.ReadDesire).ResourceID.String()), nil
	}, cache.Indexers{})
	readCRUD, err := client.ReadDesiresForManagementCluster(stamp)
	require.NoError(t, err)
	deletingNamespace := map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{
			"name": namespaceName, "uid": "namespace-uid",
			"deletionTimestamp": time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339),
		},
	}
	readTargets := []struct {
		name   string
		target kubeapplierapi.ResourceReference
		object any
	}{
		{ReadDesireNameFor(namespaceName), namespaceTargetFor(namespaceName), deletingNamespace},
		{HostedClusterReadDesireNameFor(namespaceName), hostedClusterTargetFor(namespaceName, hostedClusterName), nil},
		{ControlPlaneNamespaceReadDesireNameFor(namespaceName), namespaceTargetFor(namespaceName + "-" + hostedClusterName), map[string]any{
			"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{
				"name": namespaceName + "-" + hostedClusterName, "uid": "control-plane-uid",
				"deletionTimestamp": time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339),
			},
		}},
	}
	for _, item := range readTargets {
		desire := observedReadDesire(t, stamp, item.name, item.target, item.object)
		_, err := readCRUD.Create(ctx, desire, nil)
		require.NoError(t, err)
		require.NoError(t, readIndexer.Add(desire))
	}
	syncer := &namespaceDeletionSyncer{
		fleetDBClient:        fleetDB,
		resourcesDBClient:    corecosmosstoragetesting.NewMockResourcesDBClient(),
		kubeApplierDBClients: clients,
		readDesireLister:     kubeapplierlisters.NewReadDesireLister(readIndexer),
		config:               Config{EnvIdentifier: "arohcpprod", MinimumDwell: time.Hour},
	}
	for range 3 {
		require.NoError(t, syncer.SyncOnce(ctx, key))
	}
	absentControlPlaneNamespace := observedReadDesire(t, stamp, ControlPlaneNamespaceReadDesireNameFor(namespaceName),
		namespaceTargetFor(namespaceName+"-"+hostedClusterName), nil)
	require.NoError(t, readIndexer.Update(absentControlPlaneNamespace))
	require.NoError(t, syncer.SyncOnce(ctx, key))
	require.NoError(t, syncer.SyncOnce(ctx, key))
	persisted, err := fleetDB.Stamps().ManagementClusters(stamp).NamespaceDeletions().Get(ctx, namespaceName)
	require.NoError(t, err)
	require.False(t, meta.IsStatusConditionTrue(persisted.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete),
		"the HostedCluster namespace still exists")

	absentHostedClusterNamespace := observedReadDesire(t, stamp, ReadDesireNameFor(namespaceName), namespaceTargetFor(namespaceName), nil)
	require.NoError(t, readIndexer.Update(absentHostedClusterNamespace))
	require.NoError(t, syncer.SyncOnce(ctx, key))
	persisted, err = fleetDB.Stamps().ManagementClusters(stamp).NamespaceDeletions().Get(ctx, namespaceName)
	require.NoError(t, err)
	require.True(t, meta.IsStatusConditionTrue(persisted.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete))
	require.NoError(t, syncer.SyncOnce(ctx, key))
	for _, name := range readDesireNames(namespaceName) {
		_, err := readCRUD.Get(ctx, name)
		require.True(t, cosmosstorageutils.IsNotFoundError(err))
	}
	requireNoApplyDesires(t, ctx, client)
}

func TestNamespaceDeletionRetryArchivesStopAndWaitsForOldObservations(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	const stamp = "stamp"
	namespaceName := "ocm-arohcpprod-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	key := backendcontrollerutils.NamespaceDeletionKey{StampIdentifier: stamp, Name: namespaceName}
	rid, err := fleetapihelpers.ToNamespaceDeletionResourceID(stamp, namespaceName)
	require.NoError(t, err)
	request := &fleetapi.NamespaceDeletion{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: rid, PartitionKey: stamp},
		Spec: fleetapi.NamespaceDeletionSpec{
			ManagementClusterName:      fleetapi.ManagementClusterResourceName,
			HostedClusterNamespaceName: namespaceName,
			HostedClusterName:          "hcp1",
			RequestReason:              "initial cleanup",
		},
	}
	fleetDB, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, []any{request})
	require.NoError(t, err)
	crud := fleetDB.Stamps().ManagementClusters(stamp).NamespaceDeletions()
	stored, err := crud.Get(ctx, namespaceName)
	require.NoError(t, err)
	stopped := stored.DeepCopy()
	stopped.Status.NamespaceUID = "namespace-uid"
	stopped.Status.HostedClusterUID = "hosted-cluster-uid"
	meta.SetStatusCondition(&stopped.Status.Conditions, metav1.Condition{
		Type: fleetapi.ConditionTypeNamespaceDeletionStopped, Status: metav1.ConditionTrue,
		Reason: reasonActiveDesirePresent, Message: "a foreign ApplyDesire still maintains the target",
	})
	recent := metav1.Now()
	stopped.Status.CompletedAt = &recent
	stored, err = crud.Replace(ctx, stopped, stored, nil)
	require.NoError(t, err)
	retry := stored.DeepCopy()
	retry.Spec.RetryGeneration = 1
	retry.Spec.RetryReason = "confirmed the foreign ApplyDesire was removed"
	_, err = crud.Replace(ctx, retry, stored, nil)
	require.NoError(t, err)

	managementCluster, err := fleetapihelpers.ToManagementClusterResourceID(stamp)
	require.NoError(t, err)
	client := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
	clients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
	clients.Register(managementCluster, client)
	readIndexer := cache.NewIndexer(func(obj interface{}) (string, error) {
		return strings.ToLower(obj.(*kubeapplierapi.ReadDesire).ResourceID.String()), nil
	}, cache.Indexers{})
	syncer := &namespaceDeletionSyncer{
		fleetDBClient: fleetDB, kubeApplierDBClients: clients,
		readDesireLister: kubeapplierlisters.NewReadDesireLister(readIndexer),
	}
	oldObservation := observedReadDesire(t, stamp, ReadDesireNameFor(namespaceName), namespaceTargetFor(namespaceName), nil)
	require.NoError(t, readIndexer.Add(oldObservation))
	readCRUD, err := client.ReadDesiresForManagementCluster(stamp)
	require.NoError(t, err)
	_, err = readCRUD.Create(ctx, oldObservation, nil)
	require.NoError(t, err)
	require.NoError(t, syncer.SyncOnce(ctx, key))
	stored, err = crud.Get(ctx, namespaceName)
	require.NoError(t, err)
	require.Zero(t, stored.Status.AttemptGeneration, "the cache must drop the old observations before reusing their names")
	_, err = readCRUD.Get(ctx, ReadDesireNameFor(namespaceName))
	require.True(t, cosmosstorageutils.IsNotFoundError(err))
	require.NoError(t, readIndexer.Delete(oldObservation))

	require.NoError(t, syncer.SyncOnce(ctx, key))
	stored, err = crud.Get(ctx, namespaceName)
	require.NoError(t, err)
	require.EqualValues(t, 1, stored.Status.AttemptGeneration)
	require.Equal(t, "confirmed the foreign ApplyDesire was removed", stored.Status.AttemptReason)
	require.Equal(t, "namespace-uid", stored.Status.NamespaceUID)
	require.Equal(t, "hosted-cluster-uid", stored.Status.HostedClusterUID)
	require.Empty(t, stored.Status.CleanupIntent)
	require.Empty(t, stored.Status.Conditions)
	require.Nil(t, stored.Status.CompletedAt)
	require.Len(t, stored.Status.PreviousAttempts, 1)
	require.Equal(t, "initial cleanup", stored.Status.PreviousAttempts[0].Reason)
	require.Equal(t, reasonActiveDesirePresent, stored.Status.PreviousAttempts[0].StopReason)
	require.NoError(t, syncer.SyncOnce(ctx, key))
	stored, err = crud.Get(ctx, namespaceName)
	require.NoError(t, err)
	require.Equal(t, reasonObservationPending, meta.FindStatusCondition(stored.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete).Reason)
	_, err = readCRUD.Get(ctx, ReadDesireNameFor(namespaceName))
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "the old soft-deleted document must not supply an observation")
	// The mock does not run Cosmos TTL expiration.
	client.DeleteDocument(oldObservation.GetCosmosUID())
	require.NoError(t, syncer.SyncOnce(ctx, key))
	for _, name := range readDesireNames(namespaceName) {
		observation, err := readCRUD.Get(ctx, name)
		require.NoError(t, err)
		require.Empty(t, observation.Status.Conditions, "retry must create an unobserved ReadDesire")
	}
	replacement := map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{
			"name": namespaceName, "uid": "replacement-uid",
			"deletionTimestamp": time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339),
		},
	}
	for _, item := range []struct {
		name   string
		target kubeapplierapi.ResourceReference
		object any
	}{
		{ReadDesireNameFor(namespaceName), namespaceTargetFor(namespaceName), replacement},
		{HostedClusterReadDesireNameFor(namespaceName), hostedClusterTargetFor(namespaceName, "hcp1"), nil},
		{ControlPlaneNamespaceReadDesireNameFor(namespaceName), namespaceTargetFor(namespaceName + "-hcp1"), nil},
	} {
		require.NoError(t, readIndexer.Add(observedReadDesire(t, stamp, item.name, item.target, item.object)))
	}
	require.NoError(t, syncer.SyncOnce(ctx, key))
	stored, err = crud.Get(ctx, namespaceName)
	require.NoError(t, err)
	require.True(t, meta.IsStatusConditionTrue(stored.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionStopped),
		"a replacement namespace cannot inherit the retry")
	requireNoApplyDesires(t, ctx, client)
}
