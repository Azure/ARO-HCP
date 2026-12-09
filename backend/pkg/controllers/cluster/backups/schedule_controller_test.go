// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package backups

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	velerov1api "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	hyperv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/backup"
	internalcontrollerutils "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/kubeappliercosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/fleetlistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
)

func TestDeleteStaleApplyDesires(t *testing.T) {
	managementClusterResourceID := metadataapi.Must(fleetapihelpers.ToManagementClusterResourceID("mc1"))

	testKey := controllerutils.HCPClusterKey{
		SubscriptionID:    "test-sub",
		ResourceGroupName: "test-rg",
		HCPClusterName:    "test-cluster",
	}

	makeDesiredApplyDesire := func(name string) *kubeapplierapi.ApplyDesire {
		resourceIDStr := kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString("test-sub", "test-rg", "test-cluster", name)
		resourceID := metadataapi.Must(azcorearm.ParseResourceID(resourceIDStr))
		return &kubeapplierapi.ApplyDesire{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: strings.ToLower(managementClusterResourceID.String())},
			Spec: kubeapplierapi.ApplyDesireSpec{
				ManagementCluster: managementClusterResourceID,
			},
			Tags: map[string]string{backup.DesireTagKeySchedule: ""},
		}
	}

	makeReadDesire := func(name string) *kubeapplierapi.ReadDesire {
		resourceIDStr := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString("test-sub", "test-rg", "test-cluster", name)
		resourceID := metadataapi.Must(azcorearm.ParseResourceID(resourceIDStr))
		return &kubeapplierapi.ReadDesire{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: strings.ToLower(managementClusterResourceID.String())},
			Spec: kubeapplierapi.ReadDesireSpec{
				ManagementCluster: managementClusterResourceID,
			},
			Tags: map[string]string{backup.DesireTagKeySchedule: ""},
		}
	}

	newSyncer := func(clients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) *backupScheduleSyncer {
		mcLister := &fleetlistertesting.SliceManagementClusterLister{
			ManagementClusters: []*fleetapi.ManagementCluster{
				{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: managementClusterResourceID}},
			},
		}
		return &backupScheduleSyncer{
			applyDesireLister: &kubeapplierlistertesting.DBApplyDesireLister{Clients: clients, Lister: mcLister},
			readDesireLister:  &kubeapplierlistertesting.DBReadDesireLister{Clients: clients, Lister: mcLister},
		}
	}

	t.Run("replaces stale ApplyDesire with Delete type", func(t *testing.T) {
		mockKubeApplier := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
		mockClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
		mockClients.Register(managementClusterResourceID, mockKubeApplier)

		applyDesireCRUD, _ := mockKubeApplier.ApplyDesiresForCluster("test-sub", "test-rg", "test-cluster")
		readDesireCRUD, _ := mockKubeApplier.ReadDesiresForCluster("test-sub", "test-rg", "test-cluster")

		staleApplyDesire := makeDesiredApplyDesire(backup.BackupScheduleDesireNamePrefix + "old")
		staleApplyDesire.Spec.TargetItem = kubeapplierapi.ResourceReference{
			Group: backup.VeleroGroup, Version: backup.VeleroVersion,
			Resource: backup.VeleroScheduleResource, Namespace: backup.VeleroNamespace, Name: "old-schedule",
		}
		_, _ = applyDesireCRUD.Create(context.Background(), staleApplyDesire, nil)
		_, _ = applyDesireCRUD.Create(context.Background(), makeDesiredApplyDesire(backup.BackupScheduleDesireNamePrefix+"current"), nil)
		_, _ = readDesireCRUD.Create(context.Background(), makeReadDesire(backup.BackupScheduleDesireNamePrefix+"old"), nil)

		syncer := newSyncer(mockClients)
		_, err := syncer.deleteStaleApplyDesires(context.Background(), testKey, applyDesireCRUD,
			map[string]bool{backup.BackupScheduleDesireNamePrefix + "current": true})
		require.NoError(t, err)

		applyDesire, err := applyDesireCRUD.Get(context.Background(), backup.BackupScheduleDesireNamePrefix+"old")
		require.NoError(t, err, "stale ApplyDesire should still exist but with Delete type")
		assert.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, applyDesire.Spec.Type)
		assert.Equal(t, "old-schedule", applyDesire.Spec.TargetItem.Name)
		assert.Nil(t, applyDesire.Spec.ServerSideApply)

		_, err = applyDesireCRUD.Get(context.Background(), backup.BackupScheduleDesireNamePrefix+"current")
		assert.NoError(t, err, "desired ApplyDesire should still exist")
	})

	t.Run("removes Delete-type ApplyDesire once its delete has succeeded", func(t *testing.T) {
		mockKubeApplier := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
		mockClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
		mockClients.Register(managementClusterResourceID, mockKubeApplier)

		applyDesireCRUD, _ := mockKubeApplier.ApplyDesiresForCluster("test-sub", "test-rg", "test-cluster")

		// EnsureApplyDesireRemoved purges a Delete-type ApplyDesire once the
		// ApplyDesire's own delete condition reports success.
		staleApplyDesire := makeDesiredApplyDesire(backup.BackupScheduleDesireNamePrefix + "old")
		staleApplyDesire.Spec.Type = kubeapplierapi.ApplyDesireTypeDelete
		staleApplyDesire.Status.Conditions = []metav1.Condition{
			{Type: kubeapplierapi.ConditionTypeSuccessfullyDeleted, Status: metav1.ConditionTrue},
		}
		_, _ = applyDesireCRUD.Create(context.Background(), staleApplyDesire, nil)

		syncer := newSyncer(mockClients)
		requeue, err := syncer.deleteStaleApplyDesires(context.Background(), testKey, applyDesireCRUD, nil)
		require.NoError(t, err)
		assert.True(t, requeue)
		_, err = applyDesireCRUD.Get(context.Background(), backup.BackupScheduleDesireNamePrefix+"old")
		assert.True(t, cosmosstorageutils.IsNotFoundError(err), "Delete-type ApplyDesire should be purged once its delete has succeeded")
	})

	t.Run("leaves Delete-type ApplyDesire when ReadDesire has not yet synced", func(t *testing.T) {
		mockKubeApplier := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
		mockClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
		mockClients.Register(managementClusterResourceID, mockKubeApplier)

		applyDesireCRUD, _ := mockKubeApplier.ApplyDesiresForCluster("test-sub", "test-rg", "test-cluster")
		readDesireCRUD, _ := mockKubeApplier.ReadDesiresForCluster("test-sub", "test-rg", "test-cluster")

		staleApplyDesire := makeDesiredApplyDesire(backup.BackupScheduleDesireNamePrefix + "old")
		staleApplyDesire.Spec.Type = kubeapplierapi.ApplyDesireTypeDelete
		_, _ = applyDesireCRUD.Create(context.Background(), staleApplyDesire, nil)

		rd := makeReadDesire(backup.BackupScheduleDesireNamePrefix + "old")
		_, _ = readDesireCRUD.Create(context.Background(), rd, nil)

		syncer := newSyncer(mockClients)
		requeue, err := syncer.deleteStaleApplyDesires(context.Background(), testKey, applyDesireCRUD, nil)
		require.NoError(t, err)
		assert.False(t, requeue)

		applyDesire, err := applyDesireCRUD.Get(context.Background(), backup.BackupScheduleDesireNamePrefix+"old")
		require.NoError(t, err, "pending Delete-type ApplyDesire should remain in Cosmos")
		assert.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, applyDesire.Spec.Type)
	})

	t.Run("skips ApplyDesire with no tags", func(t *testing.T) {
		mockKubeApplier := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
		mockClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
		mockClients.Register(managementClusterResourceID, mockKubeApplier)

		applyDesireCRUD, _ := mockKubeApplier.ApplyDesiresForCluster("test-sub", "test-rg", "test-cluster")

		noTagDesire := makeDesiredApplyDesire("unrelated-notags")
		noTagDesire.Tags = nil
		noTagDesire.Spec.Type = kubeapplierapi.ApplyDesireTypeServerSideApply
		_, _ = applyDesireCRUD.Create(context.Background(), noTagDesire, nil)

		syncer := newSyncer(mockClients)
		requeue, err := syncer.deleteStaleApplyDesires(context.Background(), testKey, applyDesireCRUD, nil)
		require.NoError(t, err)
		assert.False(t, requeue)

		got, err := applyDesireCRUD.Get(context.Background(), "unrelated-notags")
		require.NoError(t, err, "ApplyDesire with no tags should be untouched")
		assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, got.Spec.Type)
	})

	t.Run("skips ApplyDesire without schedule tag", func(t *testing.T) {
		mockKubeApplier := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
		mockClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
		mockClients.Register(managementClusterResourceID, mockKubeApplier)

		applyDesireCRUD, _ := mockKubeApplier.ApplyDesiresForCluster("test-sub", "test-rg", "test-cluster")

		unrelatedDesire := makeDesiredApplyDesire("unrelated-abc123")
		unrelatedDesire.Tags = map[string]string{"someothertag": ""}
		unrelatedDesire.Spec.Type = kubeapplierapi.ApplyDesireTypeServerSideApply
		_, _ = applyDesireCRUD.Create(context.Background(), unrelatedDesire, nil)

		scheduleDesire := makeDesiredApplyDesire(backup.BackupScheduleDesireNamePrefix + "current")
		_, _ = applyDesireCRUD.Create(context.Background(), scheduleDesire, nil)

		syncer := newSyncer(mockClients)
		requeue, err := syncer.deleteStaleApplyDesires(context.Background(), testKey, applyDesireCRUD,
			map[string]bool{backup.BackupScheduleDesireNamePrefix + "current": true})
		require.NoError(t, err)
		assert.False(t, requeue)

		got, err := applyDesireCRUD.Get(context.Background(), "unrelated-abc123")
		require.NoError(t, err, "ApplyDesire without schedule tag should be untouched")
		assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, got.Spec.Type)
	})
}

func TestDeleteStaleReadDesires(t *testing.T) {
	managementClusterResourceID := metadataapi.Must(fleetapihelpers.ToManagementClusterResourceID("mc1"))

	testKey := controllerutils.HCPClusterKey{
		SubscriptionID:    "test-sub",
		ResourceGroupName: "test-rg",
		HCPClusterName:    "test-cluster",
	}

	makeDesiredReadDesire := func(name string) *kubeapplierapi.ReadDesire {
		resourceIDStr := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString("test-sub", "test-rg", "test-cluster", name)
		resourceID := metadataapi.Must(azcorearm.ParseResourceID(resourceIDStr))
		return &kubeapplierapi.ReadDesire{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: strings.ToLower(managementClusterResourceID.String())},
			Spec: kubeapplierapi.ReadDesireSpec{
				ManagementCluster: managementClusterResourceID,
			},
			Tags: map[string]string{backup.DesireTagKeySchedule: ""},
		}
	}

	newSyncer := func(clients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) *backupScheduleSyncer {
		mcLister := &fleetlistertesting.SliceManagementClusterLister{
			ManagementClusters: []*fleetapi.ManagementCluster{
				{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: managementClusterResourceID}},
			},
		}
		return &backupScheduleSyncer{
			applyDesireLister: &kubeapplierlistertesting.DBApplyDesireLister{Clients: clients, Lister: mcLister},
			readDesireLister:  &kubeapplierlistertesting.DBReadDesireLister{Clients: clients, Lister: mcLister},
		}
	}

	makeApplyDesire := func(name string) *kubeapplierapi.ApplyDesire {
		resourceIDStr := kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString("test-sub", "test-rg", "test-cluster", name)
		resourceID := metadataapi.Must(azcorearm.ParseResourceID(resourceIDStr))
		return &kubeapplierapi.ApplyDesire{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: strings.ToLower(managementClusterResourceID.String())},
			Spec: kubeapplierapi.ApplyDesireSpec{
				ManagementCluster: managementClusterResourceID,
			},
			Tags: map[string]string{backup.DesireTagKeySchedule: ""},
		}
	}

	t.Run("deletes stale ReadDesire when no matching ApplyDesire exists", func(t *testing.T) {
		mockKubeApplier := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
		mockClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
		mockClients.Register(managementClusterResourceID, mockKubeApplier)

		applyDesireCRUD, _ := mockKubeApplier.ApplyDesiresForCluster("test-sub", "test-rg", "test-cluster")
		readDesireCRUD, _ := mockKubeApplier.ReadDesiresForCluster("test-sub", "test-rg", "test-cluster")

		_, _ = readDesireCRUD.Create(context.Background(), makeDesiredReadDesire(backup.BackupScheduleDesireNamePrefix+"old"), nil)
		_, _ = readDesireCRUD.Create(context.Background(), makeDesiredReadDesire(backup.BackupScheduleDesireNamePrefix+"current"), nil)
		_, _ = applyDesireCRUD.Create(context.Background(), makeApplyDesire(backup.BackupScheduleDesireNamePrefix+"current"), nil)

		syncer := newSyncer(mockClients)
		requeue, err := syncer.deleteStaleReadDesires(context.Background(), testKey, readDesireCRUD)
		require.NoError(t, err)
		assert.True(t, requeue)

		_, err = readDesireCRUD.Get(context.Background(), backup.BackupScheduleDesireNamePrefix+"old")
		assert.True(t, cosmosstorageutils.IsNotFoundError(err), "stale ReadDesire should be removed")
		_, err = readDesireCRUD.Get(context.Background(), backup.BackupScheduleDesireNamePrefix+"current")
		assert.NoError(t, err, "ReadDesire with matching ApplyDesire should still exist")
	})

	t.Run("keeps ReadDesire when matching ApplyDesire still exists", func(t *testing.T) {
		mockKubeApplier := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
		mockClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
		mockClients.Register(managementClusterResourceID, mockKubeApplier)

		applyDesireCRUD, _ := mockKubeApplier.ApplyDesiresForCluster("test-sub", "test-rg", "test-cluster")
		readDesireCRUD, _ := mockKubeApplier.ReadDesiresForCluster("test-sub", "test-rg", "test-cluster")

		desireName := backup.BackupScheduleDesireNamePrefix + "old"
		adResourceIDStr := kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString("test-sub", "test-rg", "test-cluster", desireName)
		adResourceID := metadataapi.Must(azcorearm.ParseResourceID(adResourceIDStr))
		_, _ = applyDesireCRUD.Create(context.Background(), &kubeapplierapi.ApplyDesire{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: adResourceID, PartitionKey: strings.ToLower(managementClusterResourceID.String())},
			Spec: kubeapplierapi.ApplyDesireSpec{
				ManagementCluster: managementClusterResourceID,
				Type:              kubeapplierapi.ApplyDesireTypeDelete,
			},
			Tags: map[string]string{backup.DesireTagKeySchedule: ""},
		}, nil)
		_, _ = readDesireCRUD.Create(context.Background(), makeDesiredReadDesire(desireName), nil)

		syncer := newSyncer(mockClients)
		requeue, err := syncer.deleteStaleReadDesires(context.Background(), testKey, readDesireCRUD)
		require.NoError(t, err)
		assert.False(t, requeue)

		_, err = readDesireCRUD.Get(context.Background(), desireName)
		assert.NoError(t, err, "ReadDesire should remain while its ApplyDesire is mid-delete")
	})

	t.Run("no-op when all ReadDesires have matching ApplyDesires", func(t *testing.T) {
		mockKubeApplier := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
		mockClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
		mockClients.Register(managementClusterResourceID, mockKubeApplier)

		applyDesireCRUD, _ := mockKubeApplier.ApplyDesiresForCluster("test-sub", "test-rg", "test-cluster")
		readDesireCRUD, _ := mockKubeApplier.ReadDesiresForCluster("test-sub", "test-rg", "test-cluster")

		_, _ = readDesireCRUD.Create(context.Background(), makeDesiredReadDesire(backup.BackupScheduleDesireNamePrefix+"current"), nil)
		_, _ = applyDesireCRUD.Create(context.Background(), makeApplyDesire(backup.BackupScheduleDesireNamePrefix+"current"), nil)

		syncer := newSyncer(mockClients)
		requeue, err := syncer.deleteStaleReadDesires(context.Background(), testKey, readDesireCRUD)
		require.NoError(t, err)
		assert.False(t, requeue)
	})

	t.Run("skips ReadDesire with no tags", func(t *testing.T) {
		mockKubeApplier := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
		mockClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
		mockClients.Register(managementClusterResourceID, mockKubeApplier)

		readDesireCRUD, _ := mockKubeApplier.ReadDesiresForCluster("test-sub", "test-rg", "test-cluster")

		noTagReadDesire := makeDesiredReadDesire("unrelated-notags")
		noTagReadDesire.Tags = nil
		_, _ = readDesireCRUD.Create(context.Background(), noTagReadDesire, nil)

		syncer := newSyncer(mockClients)
		requeue, err := syncer.deleteStaleReadDesires(context.Background(), testKey, readDesireCRUD)
		require.NoError(t, err)
		assert.False(t, requeue)

		_, err = readDesireCRUD.Get(context.Background(), "unrelated-notags")
		assert.NoError(t, err, "ReadDesire with no tags should be untouched")
	})

	t.Run("skips ReadDesire without schedule tag", func(t *testing.T) {
		mockKubeApplier := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
		mockClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
		mockClients.Register(managementClusterResourceID, mockKubeApplier)

		readDesireCRUD, _ := mockKubeApplier.ReadDesiresForCluster("test-sub", "test-rg", "test-cluster")

		unrelatedReadDesire := makeDesiredReadDesire("unrelated-abc123")
		unrelatedReadDesire.Tags = map[string]string{"someothertag": ""}
		_, _ = readDesireCRUD.Create(context.Background(), unrelatedReadDesire, nil)

		syncer := newSyncer(mockClients)
		requeue, err := syncer.deleteStaleReadDesires(context.Background(), testKey, readDesireCRUD)
		require.NoError(t, err)
		assert.False(t, requeue)

		_, err = readDesireCRUD.Get(context.Background(), "unrelated-abc123")
		assert.NoError(t, err, "ReadDesire without schedule tag should be untouched")
	})
}

func TestBackupScheduleSyncer_SyncOnce(t *testing.T) {
	const (
		testClusterID    = "11111111111111111111111111111111"
		testClusterIDStr = "/api/aro_hcp/v1alpha1/clusters/" + testClusterID
		testEnvID        = "test-env"
		testDomainPrefix = "test-domprefix"
		testStampID      = "mc1"
	)

	testBackupConfig := &BackupConfig{
		BackupCadenceProfile: BackupCadenceProduction,
	}
	testingBackupConfig := &BackupConfig{
		BackupCadenceProfile: BackupCadenceTesting,
	}
	productionSchedules := testBackupConfig.Schedules()
	testingSchedules := testingBackupConfig.Schedules()
	require.NotEmpty(t, productionSchedules, "production profile must provide schedules to exercise")
	require.NotEmpty(t, testingSchedules, "testing profile must provide schedules to exercise")

	testMgmtClusterResourceID := func() *azcorearm.ResourceID {
		return metadataapi.Must(fleetapihelpers.ToManagementClusterResourceID(testStampID))
	}

	testKey := controllerutils.HCPClusterKey{
		SubscriptionID:    "test-sub",
		ResourceGroupName: "test-rg",
		HCPClusterName:    "test-cluster",
	}

	hostedClusterNamespace := controllerutils.HostedClusterNamespace(testEnvID, testClusterID)
	testArmResourceIDStr := "/subscriptions/" + testKey.SubscriptionID +
		"/resourceGroups/" + testKey.ResourceGroupName +
		"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testKey.HCPClusterName
	testSchedulePrefix := hostedClusterNamespace

	newTestCluster := func(opts ...func(*coreapi.Cluster)) *coreapi.Cluster {
		resourceID := metadataapi.Must(azcorearm.ParseResourceID(
			"/subscriptions/" + testKey.SubscriptionID +
				"/resourceGroups/" + testKey.ResourceGroupName +
				"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testKey.HCPClusterName,
		))
		csID := metadataapi.Must(metadataapi.NewInternalID(testClusterIDStr))
		cluster := &coreapi.Cluster{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: strings.ToLower(resourceID.SubscriptionID)},
			TrackedResource: coreapi.TrackedResource{
				Resource: coreapi.Resource{ID: resourceID},
			},
			CustomerProperties: coreapi.ClusterCustomerProperties{
				DNS: coreapi.CustomerDNSProfile{
					BaseDomainPrefix: testDomainPrefix,
				},
			},
			ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{
				ProvisioningState:       coreapi.ProvisioningStateSucceeded,
				ClusterServiceID:        &csID,
				BillingDocumentCosmosID: "test-billing-doc-id",
			},
		}
		for _, opt := range opts {
			opt(cluster)
		}
		return cluster
	}

	newTestServiceProviderCluster := func(opts ...func(*coreapi.ServiceProviderCluster)) *coreapi.ServiceProviderCluster {
		clusterResourceID := metadataapi.Must(azcorearm.ParseResourceID(
			"/subscriptions/" + testKey.SubscriptionID +
				"/resourceGroups/" + testKey.ResourceGroupName +
				"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testKey.HCPClusterName,
		))
		serviceProviderClusterResourceID := metadataapi.Must(azcorearm.ParseResourceID(fmt.Sprintf("%s/%s/%s",
			clusterResourceID.String(), coreapi.ServiceProviderClusterResourceTypeName, coreapi.ServiceProviderClusterResourceName)))
		controlPlaneNamespace := fmt.Sprintf("%s-%s", hostedClusterNamespace, testDomainPrefix)
		serviceProviderCluster := &coreapi.ServiceProviderCluster{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   serviceProviderClusterResourceID,
				PartitionKey: strings.ToLower(testKey.SubscriptionID),
			},
			Status: coreapi.ServiceProviderClusterStatus{
				ManagementClusterResourceID: testMgmtClusterResourceID(),
				HostedClusterNamespace:      hostedClusterNamespace,
				ControlPlaneNamespace:       controlPlaneNamespace,
			},
		}
		for _, opt := range opts {
			opt(serviceProviderCluster)
		}
		return serviceProviderCluster
	}

	// verifyPaused asserts spec.paused on every Velero Schedule the syncer shipped.
	verifyPaused := func(want bool) func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
		return func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
			t.Helper()
			applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
			require.NoError(t, err)
			for _, scheduleConfig := range testBackupConfig.Schedules() {
				desireName := backupApplyDesireName(testClusterID + "-" + scheduleConfig.Name)
				applyDesire, err := applyDesireCRUD.Get(ctx, desireName)
				require.NoError(t, err, "ApplyDesire %s should exist", desireName)
				require.NotNil(t, applyDesire.Spec.ServerSideApply)

				var got velerov1api.Schedule
				require.NoError(t, json.Unmarshal(applyDesire.Spec.ServerSideApply.KubeContent.Raw, &got))
				assert.Equal(t, want, got.Spec.Paused, "%s should have spec.paused=%v", scheduleConfig.Name, want)
			}
		}
	}

	withBackupScheduleOverride := func(c *coreapi.Cluster) {
		c.ServiceProviderProperties.ExperimentalFeatures.BackupScheduleOverride = coreapi.BackupScheduleStateEnabled
	}

	withAdminAPIPause := func(spc *coreapi.ServiceProviderCluster) {
		spc.Spec.BackupScheduleState = coreapi.BackupScheduleStateDisabled
	}

	// seedHostedClusterReadDesire creates the ReadDesire that mirrors the live
	// HostedCluster's observed encryption status, matching the pattern used by
	// key_rotation_controller_test.go's completedRotationHC/migratingHC helpers.
	seedHostedClusterReadDesire := func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient, keyVaultName, keyName, keyVersion string) {
		t.Helper()
		hc := &hyperv1beta1.HostedCluster{}
		hc.Status.SecretEncryption = hyperv1beta1.SecretEncryptionStatus{
			ActiveKey: hyperv1beta1.SecretEncryptionKeyStatus{
				Azure: hyperv1beta1.AzureKMSKey{KeyVaultName: keyVaultName, KeyName: keyName, KeyVersion: keyVersion},
			},
		}
		raw, err := json.Marshal(hc)
		require.NoError(t, err)
		rdResourceIDStr := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
			testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName,
			kubeapplierhelpers.ReadDesireNameReadonlyHostedCluster,
		)
		readDesire := &kubeapplierapi.ReadDesire{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   metadataapi.Must(azcorearm.ParseResourceID(rdResourceIDStr)),
				PartitionKey: strings.ToLower(testMgmtClusterResourceID().String()),
			},
			Status: kubeapplierapi.ReadDesireStatus{
				KubeContent: &runtime.RawExtension{Raw: raw},
			},
		}
		readDesireCRUD, err := mockKubeApplier.ReadDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
		require.NoError(t, err)
		_, err = readDesireCRUD.Create(ctx, readDesire, nil)
		require.NoError(t, err)
	}

	seedAllDesiresForConfig := func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient, config *BackupConfig) ([]*kubeapplierapi.ApplyDesire, []*kubeapplierapi.ReadDesire) {
		t.Helper()
		controlPlaneNamespace := fmt.Sprintf("%s-%s", hostedClusterNamespace, testDomainPrefix)
		managementClusterResourceID := testMgmtClusterResourceID()
		configSchedules := config.Schedules()
		applyDesires := make([]*kubeapplierapi.ApplyDesire, 0, len(configSchedules))
		for _, scheduleConfig := range configSchedules {
			schedule := NewScheduledBackup(testArmResourceIDStr, "", hostedClusterNamespace, controlPlaneNamespace, scheduleConfig, false)
			applyDesire, err := buildApplyDesireFromSchedule(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName, backupApplyDesireName(testClusterID+"-"+scheduleConfig.Name), managementClusterResourceID, schedule)
			require.NoError(t, err)
			applyDesires = append(applyDesires, applyDesire)
		}
		applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
		require.NoError(t, err)
		for _, applyDesire := range applyDesires {
			_, err := applyDesireCRUD.Create(ctx, applyDesire, nil)
			require.NoError(t, err)
		}
		readDesireCRUD, err := mockKubeApplier.ReadDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
		require.NoError(t, err)
		var readDesires []*kubeapplierapi.ReadDesire
		for _, applyDesire := range applyDesires {
			rdResourceIDStr := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
				testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName, applyDesire.ResourceID.Name,
			)
			rdResourceID := metadataapi.Must(azcorearm.ParseResourceID(rdResourceIDStr))
			readDesire := &kubeapplierapi.ReadDesire{
				CosmosMetadata: coreapi.CosmosMetadata{ResourceID: rdResourceID, PartitionKey: applyDesire.PartitionKey},
				Spec: kubeapplierapi.ReadDesireSpec{
					ManagementCluster: applyDesire.Spec.ManagementCluster,
					TargetItem:        applyDesire.Spec.TargetItem,
				},
				Tags: applyDesire.Tags,
			}
			_, err := readDesireCRUD.Create(ctx, readDesire, nil)
			require.NoError(t, err)
			readDesires = append(readDesires, readDesire)
		}
		return applyDesires, readDesires
	}

	confirmedDeletions := make(map[string]bool)
	confirmScheduleDeletions := func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
		t.Helper()
		applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
		require.NoError(t, err)
		readDesireCRUD, err := mockKubeApplier.ReadDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
		require.NoError(t, err)
		iter, err := applyDesireCRUD.List(ctx, nil)
		require.NoError(t, err)
		for _, ad := range iter.Items(ctx) {
			if ad.Spec.Type != kubeapplierapi.ApplyDesireTypeDelete {
				continue
			}
			assert.Nil(t, ad.Spec.ServerSideApply, "Delete-type ApplyDesire %s must not have ServerSideApply", ad.ResourceID.Name)
			_, err := readDesireCRUD.Get(ctx, ad.ResourceID.Name)
			require.NoError(t, err, "ReadDesire %s must remain until deletion is confirmed", ad.ResourceID.Name)
			if !confirmedDeletions[ad.ResourceID.Name] {
				assert.False(t, isDesireSuccessful(ad.Status.Conditions), "ApplyDesire %s must wait for deletion confirmation", ad.ResourceID.Name)
			}
			ad.Status.Conditions = []metav1.Condition{
				{Type: kubeapplierapi.ConditionTypeSuccessfullyDeleted, Status: metav1.ConditionTrue},
			}
			_, err = applyDesireCRUD.Replace(ctx, ad, nil)
			require.NoError(t, err)
			confirmedDeletions[ad.ResourceID.Name] = true
		}
		require.NoError(t, iter.GetError(), "failed to list ApplyDesires awaiting deletion confirmation")
	}
	tests := []struct {
		name            string
		seedDB          func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient)
		seedKubeApplier func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) ([]*kubeapplierapi.ApplyDesire, []*kubeapplierapi.ReadDesire)
		afterSync       func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient)
		hasPlacement    bool
		backupConfig    *BackupConfig
		syncCount       int
		clusterOpts     []func(*coreapi.Cluster)
		spcOpts         []func(*coreapi.ServiceProviderCluster)
		expectError     bool
		errorContains   string
		verify          func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient)
	}{
		{
			name: "cluster not found in DB is no-op",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
			},
		},
		{
			name: "installing cluster is skipped",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(func(c *coreapi.Cluster) {
					c.ServiceProviderProperties.ProvisioningState = coreapi.ProvisioningStateProvisioning
				}), nil)
				require.NoError(t, err)
			},
		},
		{
			name: "cluster without billing doc is skipped via needsWork",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
			},
			clusterOpts: []func(*coreapi.Cluster){func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.BillingDocumentCosmosID = ""
			}},
			hasPlacement: true,
			verify: func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
				t.Helper()
				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				for _, scheduleConfig := range testBackupConfig.Schedules() {
					desireName := backupApplyDesireName(testClusterID + "-" + scheduleConfig.Name)
					_, err := applyDesireCRUD.Get(ctx, desireName)
					assert.True(t, cosmosstorageutils.IsNotFoundError(err), "desire %s should not exist when BillingDocumentCosmosID is empty", desireName)
				}
			},
		},
		{
			name: "cluster marked for deletion with failed state is skipped",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				now := metav1.Now()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(func(c *coreapi.Cluster) {
					c.ServiceProviderProperties.ProvisioningState = coreapi.ProvisioningStateFailed
					c.ServiceProviderProperties.DeletionTimestamp = &now
				}), nil)
				require.NoError(t, err)
			},
			verify: func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
				t.Helper()
				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				for _, scheduleConfig := range testBackupConfig.Schedules() {
					desireName := backupApplyDesireName(testClusterID + "-" + scheduleConfig.Name)
					_, err := applyDesireCRUD.Get(ctx, desireName)
					assert.True(t, cosmosstorageutils.IsNotFoundError(err), "desire %s should not exist for cluster targeted for deletion", desireName)
				}
			},
		},
		{
			name: "creates ApplyDesires and ReadDesires when not found",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(), nil)
				require.NoError(t, err)
			},
			hasPlacement: true,
			syncCount:    1,
			verify: func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
				t.Helper()
				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				readDesireCRUD, err := mockKubeApplier.ReadDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				for _, scheduleConfig := range testBackupConfig.Schedules() {
					desireName := backupApplyDesireName(testClusterID + "-" + scheduleConfig.Name)
					applyDesire, err := applyDesireCRUD.Get(ctx, desireName)
					require.NoError(t, err, "ApplyDesire %s should exist", desireName)
					assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, applyDesire.Spec.Type)
					require.NotNil(t, applyDesire.Spec.ServerSideApply)
					assert.NotNil(t, applyDesire.Spec.ServerSideApply.KubeContent)
					_, err = readDesireCRUD.Get(ctx, desireName)
					assert.NoError(t, err, "ReadDesire %s should exist", desireName)
				}
			},
		},
		{
			name:         "replaces namespace-prefixed schedule without orphaning it",
			seedDB:       func(*testing.T, context.Context, *corecosmosstoragetesting.MockResourcesDBClient) {},
			hasPlacement: true,
			seedKubeApplier: func(t *testing.T, ctx context.Context, client *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) ([]*kubeapplierapi.ApplyDesire, []*kubeapplierapi.ReadDesire) {
				config := productionSchedules[0]
				legacySchedule := NewScheduledBackup(testArmResourceIDStr, "", hostedClusterNamespace, hostedClusterNamespace+"-"+testDomainPrefix, config, false)
				legacySchedule.Name = hostedClusterNamespace + "-" + config.Name
				legacyDesire, err := buildApplyDesireFromSchedule(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName, backupApplyDesireName(config.Name), testMgmtClusterResourceID(), legacySchedule)
				require.NoError(t, err)
				applyDesires, err := client.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				_, err = applyDesires.Create(ctx, legacyDesire, nil)
				require.NoError(t, err)
				return nil, nil
			},
			verify: func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, client *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
				applyDesires, err := client.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				cadence := productionSchedules[0].Name
				legacy, err := applyDesires.Get(ctx, backupApplyDesireName(cadence))
				require.NoError(t, err)
				assert.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, legacy.Spec.Type)
				assert.Equal(t, hostedClusterNamespace+"-"+cadence, legacy.Spec.TargetItem.Name)
				current, err := applyDesires.Get(ctx, backupApplyDesireName(testClusterID+"-"+cadence))
				require.NoError(t, err)
				assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, current.Spec.Type)
				assert.Equal(t, testClusterID+"-"+cadence, current.Spec.TargetItem.Name)
			},
		},
		{
			name: "no-op when desires already exist",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(), nil)
				require.NoError(t, err)
			},
			hasPlacement: true,
			seedKubeApplier: func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) ([]*kubeapplierapi.ApplyDesire, []*kubeapplierapi.ReadDesire) {
				t.Helper()
				return seedAllDesiresForConfig(t, ctx, mockKubeApplier, testBackupConfig)
			},
		},
		{
			name: "deletes stale desires when schedule is removed from config",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(), nil)
				require.NoError(t, err)
			},
			hasPlacement: true,
			seedKubeApplier: func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) ([]*kubeapplierapi.ApplyDesire, []*kubeapplierapi.ReadDesire) {
				t.Helper()
				return seedAllDesiresForConfig(t, ctx, mockKubeApplier, testBackupConfig)
			},
			backupConfig: testingBackupConfig,
			syncCount:    1,
			verify: func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
				t.Helper()
				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				readDesireCRUD, err := mockKubeApplier.ReadDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)

				for _, schedule := range testingSchedules {
					desireName := backupApplyDesireName(testClusterID + "-" + schedule.Name)
					applyDesire, err := applyDesireCRUD.Get(ctx, desireName)
					require.NoError(t, err, "testing ApplyDesire %s should exist", desireName)
					assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, applyDesire.Spec.Type)
					_, err = readDesireCRUD.Get(ctx, desireName)
					assert.NoError(t, err, "testing ReadDesire %s should exist", desireName)
				}

				for _, schedule := range testBackupConfig.Schedules() {
					name := schedule.Name
					desireName := backupApplyDesireName(testClusterID + "-" + name)
					applyDesire, err := applyDesireCRUD.Get(ctx, desireName)
					require.NoError(t, err, "stale %s ApplyDesire should still exist with Delete type", name)
					assert.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, applyDesire.Spec.Type, "stale %s ApplyDesire should be Delete type", name)
					assert.Nil(t, applyDesire.Spec.ServerSideApply, "stale %s ApplyDesire should not have ServerSideApply", name)
					// ReadDesire cleanup waits for kube-applier to confirm deletion.
					_, err = readDesireCRUD.Get(ctx, desireName)
					assert.NoError(t, err, "stale %s ReadDesire must still exist until kube-applier confirms deletion", name)
				}
			},
		},
		{
			name: "cluster marked for deletion purges schedule desires after confirmed deletion",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				now := metav1.Now()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(func(c *coreapi.Cluster) {
					c.ServiceProviderProperties.DeletionTimestamp = &now
				}), nil)
				require.NoError(t, err)
			},
			clusterOpts: []func(*coreapi.Cluster){func(c *coreapi.Cluster) {
				now := metav1.Now()
				c.ServiceProviderProperties.DeletionTimestamp = &now
			}},
			hasPlacement: true,
			seedKubeApplier: func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) ([]*kubeapplierapi.ApplyDesire, []*kubeapplierapi.ReadDesire) {
				t.Helper()
				return seedAllDesiresForConfig(t, ctx, mockKubeApplier, testBackupConfig)
			},
			afterSync: confirmScheduleDeletions,
			// Convert each apply to Delete, purge it after confirmation, then remove each read.
			syncCount: 3 * len(productionSchedules),
			verify: func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
				t.Helper()
				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				readDesireCRUD, err := mockKubeApplier.ReadDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)

				for _, schedule := range productionSchedules {
					desireName := backupApplyDesireName(testClusterID + "-" + schedule.Name)
					assert.True(t, confirmedDeletions[desireName], "ApplyDesire %s must go through confirmed deletion before purge", desireName)
					_, err := applyDesireCRUD.Get(ctx, desireName)
					assert.True(t, cosmosstorageutils.IsNotFoundError(err), "ApplyDesire %s should be purged after full deletion lifecycle", desireName)
					_, err = readDesireCRUD.Get(ctx, desireName)
					assert.True(t, cosmosstorageutils.IsNotFoundError(err), "ReadDesire %s should be removed after full deletion lifecycle", desireName)
				}
			},
		},
		{
			name: "cluster marked for deletion purges SuccessfullyDeleted Delete-type desires",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				now := metav1.Now()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(func(c *coreapi.Cluster) {
					c.ServiceProviderProperties.DeletionTimestamp = &now
				}), nil)
				require.NoError(t, err)
			},
			clusterOpts: []func(*coreapi.Cluster){func(c *coreapi.Cluster) {
				now := metav1.Now()
				c.ServiceProviderProperties.DeletionTimestamp = &now
			}},
			hasPlacement: true,
			seedKubeApplier: func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) ([]*kubeapplierapi.ApplyDesire, []*kubeapplierapi.ReadDesire) {
				t.Helper()
				managementClusterResourceID := testMgmtClusterResourceID()
				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				readDesireCRUD, err := mockKubeApplier.ReadDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)

				var applyDesires []*kubeapplierapi.ApplyDesire
				var readDesires []*kubeapplierapi.ReadDesire
				for _, schedule := range productionSchedules {
					scheduleName := fmt.Sprintf("%s-%s", testSchedulePrefix, schedule.Name)
					desireName := backupApplyDesireName(scheduleName)
					resourceIDStr := kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName, desireName)
					resourceID := metadataapi.Must(azcorearm.ParseResourceID(resourceIDStr))
					applyDesire := &kubeapplierapi.ApplyDesire{
						CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: strings.ToLower(managementClusterResourceID.String())},
						Spec: kubeapplierapi.ApplyDesireSpec{
							ManagementCluster: managementClusterResourceID,
							Type:              kubeapplierapi.ApplyDesireTypeDelete,
							TargetItem: kubeapplierapi.ResourceReference{
								Group: "velero.io", Version: "v1", Resource: "schedules",
								Namespace: "velero", Name: scheduleName,
							},
						},
						Tags: map[string]string{backup.DesireTagKeySchedule: ""},
					}
					applyDesire.Status.Conditions = []metav1.Condition{
						{Type: kubeapplierapi.ConditionTypeSuccessfullyDeleted, Status: metav1.ConditionTrue},
					}
					created, err := applyDesireCRUD.Create(ctx, applyDesire, nil)
					require.NoError(t, err)
					applyDesires = append(applyDesires, created)

					readDesireResourceIDStr := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName, desireName)
					readDesireResourceID := metadataapi.Must(azcorearm.ParseResourceID(readDesireResourceIDStr))
					readDesire := &kubeapplierapi.ReadDesire{
						CosmosMetadata: coreapi.CosmosMetadata{ResourceID: readDesireResourceID, PartitionKey: strings.ToLower(managementClusterResourceID.String())},
						Spec: kubeapplierapi.ReadDesireSpec{
							ManagementCluster: managementClusterResourceID,
							TargetItem: kubeapplierapi.ResourceReference{
								Group: "velero.io", Version: "v1", Resource: "schedules",
								Namespace: "velero", Name: scheduleName,
							},
						},
						Status: kubeapplierapi.ReadDesireStatus{
							Conditions: []metav1.Condition{
								{Type: kubeapplierapi.ConditionTypeSuccessful, Status: metav1.ConditionTrue},
							},
						},
						Tags: map[string]string{backup.DesireTagKeySchedule: ""},
					}
					created2, err := readDesireCRUD.Create(ctx, readDesire, nil)
					require.NoError(t, err)
					readDesires = append(readDesires, created2)
				}
				return applyDesires, readDesires
			},
			// Purge each confirmed Delete-type apply, then remove each read.
			syncCount: 2 * len(productionSchedules),
			verify: func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
				t.Helper()
				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				readDesireCRUD, err := mockKubeApplier.ReadDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)

				for _, schedule := range productionSchedules {
					desireName := backupApplyDesireName(fmt.Sprintf("%s-%s", testSchedulePrefix, schedule.Name))
					_, err := applyDesireCRUD.Get(ctx, desireName)
					assert.True(t, cosmosstorageutils.IsNotFoundError(err), "successful Delete-type ApplyDesire %s should be purged", desireName)
					_, err = readDesireCRUD.Get(ctx, desireName)
					assert.True(t, cosmosstorageutils.IsNotFoundError(err), "ReadDesire %s should be deleted", desireName)
				}
			},
		},
		{
			name: "cluster marked for deletion without ManagementClusterResourceID is no-op",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				now := metav1.Now()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(func(c *coreapi.Cluster) {
					c.ServiceProviderProperties.DeletionTimestamp = &now
				}), nil)
				require.NoError(t, err)
			},
			clusterOpts: []func(*coreapi.Cluster){func(c *coreapi.Cluster) {
				now := metav1.Now()
				c.ServiceProviderProperties.DeletionTimestamp = &now
			}},
			// hasPlacement false — no ServiceProviderCluster, so ManagementClusterResourceID is nil
		},
		{
			name: "cluster marked for deletion with no existing desires is no-op",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				now := metav1.Now()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(func(c *coreapi.Cluster) {
					c.ServiceProviderProperties.DeletionTimestamp = &now
				}), nil)
				require.NoError(t, err)
			},
			clusterOpts: []func(*coreapi.Cluster){func(c *coreapi.Cluster) {
				now := metav1.Now()
				c.ServiceProviderProperties.DeletionTimestamp = &now
			}},
			hasPlacement: true,
			verify: func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
				t.Helper()
				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				for _, scheduleConfig := range testBackupConfig.Schedules() {
					desireName := backupApplyDesireName(testClusterID + "-" + scheduleConfig.Name)
					_, err := applyDesireCRUD.Get(ctx, desireName)
					assert.True(t, cosmosstorageutils.IsNotFoundError(err), "no desires should exist for cluster being deleted with no pre-existing desires")
				}
			},
		},
		{
			name: "upgrades testing desires to production when cadence changes",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(), nil)
				require.NoError(t, err)
			},
			hasPlacement: true,
			seedKubeApplier: func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) ([]*kubeapplierapi.ApplyDesire, []*kubeapplierapi.ReadDesire) {
				t.Helper()
				return seedAllDesiresForConfig(t, ctx, mockKubeApplier, testingBackupConfig)
			},
			backupConfig: testBackupConfig,
			syncCount:    1,
			verify: func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
				t.Helper()
				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				readDesireCRUD, err := mockKubeApplier.ReadDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)

				for _, scheduleConfig := range productionSchedules {
					desireName := backupApplyDesireName(testClusterID + "-" + scheduleConfig.Name)
					applyDesire, err := applyDesireCRUD.Get(ctx, desireName)
					require.NoError(t, err, "production ApplyDesire %s should exist", desireName)
					assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, applyDesire.Spec.Type)
					require.NotNil(t, applyDesire.Spec.ServerSideApply)

					var got velerov1api.Schedule
					require.NoError(t, json.Unmarshal(applyDesire.Spec.ServerSideApply.KubeContent.Raw, &got))
					assert.Equal(t, scheduleConfig.Schedule, got.Spec.Schedule, "production %s should have correct cron", scheduleConfig.Name)
					assert.Equal(t, metav1.Duration{Duration: scheduleConfig.TTL}, got.Spec.Template.TTL, "production %s should have correct TTL", scheduleConfig.Name)

					_, err = readDesireCRUD.Get(ctx, desireName)
					assert.NoError(t, err, "production ReadDesire %s should exist", desireName)
				}

				for _, schedule := range testingSchedules {
					desireName := backupApplyDesireName(testClusterID + "-" + schedule.Name)
					applyDesire, err := applyDesireCRUD.Get(ctx, desireName)
					require.NoError(t, err, "stale %s ApplyDesire should still exist with Delete type", schedule.Name)
					assert.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, applyDesire.Spec.Type, "stale %s ApplyDesire should be Delete type", schedule.Name)
					assert.Nil(t, applyDesire.Spec.ServerSideApply, "stale %s ApplyDesire should not have ServerSideApply", schedule.Name)
					_, err = readDesireCRUD.Get(ctx, desireName)
					assert.NoError(t, err, "stale %s ReadDesire must still exist until kube-applier confirms deletion", schedule.Name)
				}
			},
		},
		{
			name: "updates schedule annotation when KMS key rotates",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(func(c *coreapi.Cluster) {
					c.CustomerProperties.Etcd.DataEncryption.CustomerManaged = &coreapi.CustomerManagedEncryptionProfile{
						Kms: &coreapi.KmsEncryptionProfile{
							ActiveKey: coreapi.KmsKey{Version: "v2", Name: "key1", VaultName: "vault1"},
						},
					}
				}), nil)
				require.NoError(t, err)
			},
			clusterOpts: []func(*coreapi.Cluster){func(c *coreapi.Cluster) {
				c.CustomerProperties.Etcd.DataEncryption.CustomerManaged = &coreapi.CustomerManagedEncryptionProfile{
					Kms: &coreapi.KmsEncryptionProfile{
						ActiveKey: coreapi.KmsKey{Version: "v2", Name: "key1", VaultName: "vault1"},
					},
				}
			}},
			hasPlacement: true,
			seedKubeApplier: func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) ([]*kubeapplierapi.ApplyDesire, []*kubeapplierapi.ReadDesire) {
				t.Helper()
				hostedClusterNamespace := controllerutils.HostedClusterNamespace(testEnvID, testClusterID)
				controlPlaneNamespace := fmt.Sprintf("%s-%s", hostedClusterNamespace, testDomainPrefix)
				managementClusterResourceID := testMgmtClusterResourceID()

				oldFingerprint := backup.AzureKMSKeyFingerprint("vault1", "key1", "v1")
				configSchedules := testBackupConfig.Schedules()
				applyDesires := make([]*kubeapplierapi.ApplyDesire, 0, len(configSchedules))
				for _, scheduleConfig := range configSchedules {
					schedule := NewScheduledBackup(testArmResourceIDStr, oldFingerprint, hostedClusterNamespace, controlPlaneNamespace, scheduleConfig, false)
					applyDesire, err := buildApplyDesireFromSchedule(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName, backupApplyDesireName(testClusterID+"-"+scheduleConfig.Name), managementClusterResourceID, schedule)
					require.NoError(t, err)
					applyDesires = append(applyDesires, applyDesire)
				}

				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				for _, applyDesire := range applyDesires {
					_, err := applyDesireCRUD.Create(ctx, applyDesire, nil)
					require.NoError(t, err)
				}

				readDesireCRUD, err := mockKubeApplier.ReadDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				var readDesires []*kubeapplierapi.ReadDesire
				for _, applyDesire := range applyDesires {
					rdResourceIDStr := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
						testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName, applyDesire.ResourceID.Name,
					)
					rdResourceID := metadataapi.Must(azcorearm.ParseResourceID(rdResourceIDStr))
					readDesire := &kubeapplierapi.ReadDesire{
						CosmosMetadata: coreapi.CosmosMetadata{ResourceID: rdResourceID, PartitionKey: applyDesire.PartitionKey},
						Spec: kubeapplierapi.ReadDesireSpec{
							ManagementCluster: applyDesire.Spec.ManagementCluster,
							TargetItem:        applyDesire.Spec.TargetItem,
						},
						Tags: applyDesire.Tags,
					}
					_, err := readDesireCRUD.Create(ctx, readDesire, nil)
					require.NoError(t, err)
					readDesires = append(readDesires, readDesire)
				}

				// The live HostedCluster mirror confirms etcd is already
				// re-encrypted with the new key, so the schedule can pick it up.
				seedHostedClusterReadDesire(t, ctx, mockKubeApplier, "vault1", "key1", "v2")

				return applyDesires, readDesires
			},
			syncCount: 1,
			verify: func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
				t.Helper()
				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)

				for _, scheduleConfig := range testBackupConfig.Schedules() {
					desireName := backupApplyDesireName(testClusterID + "-" + scheduleConfig.Name)
					applyDesire, err := applyDesireCRUD.Get(ctx, desireName)
					require.NoError(t, err, "ApplyDesire %s should exist", desireName)
					assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, applyDesire.Spec.Type)
					require.NotNil(t, applyDesire.Spec.ServerSideApply)

					var got velerov1api.Schedule
					require.NoError(t, json.Unmarshal(applyDesire.Spec.ServerSideApply.KubeContent.Raw, &got))
					expectedFingerprint := backup.AzureKMSKeyFingerprint("vault1", "key1", "v2")
					assert.Equal(t, expectedFingerprint, got.Annotations[internalcontrollerutils.HcpClusterKmsKeyFingerprintAnnotation],
						"%s should have updated KMS key fingerprint annotation", scheduleConfig.Name)
				}
			},
		},
		{
			// Regression guard: a customer-requested rotation must not be reflected
			// in the schedule annotation until the live HostedCluster confirms etcd
			// has actually been re-encrypted with the new key. Otherwise a scheduled
			// backup taken mid-rotation would be tagged with a key that doesn't
			// match the data's real encryption state.
			name: "does not advance annotation ahead of the live HostedCluster during an in-flight rotation",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(func(c *coreapi.Cluster) {
					c.CustomerProperties.Etcd.DataEncryption.CustomerManaged = &coreapi.CustomerManagedEncryptionProfile{
						Kms: &coreapi.KmsEncryptionProfile{
							ActiveKey: coreapi.KmsKey{Version: "v2", Name: "key1", VaultName: "vault1"},
						},
					}
				}), nil)
				require.NoError(t, err)
			},
			clusterOpts: []func(*coreapi.Cluster){func(c *coreapi.Cluster) {
				c.CustomerProperties.Etcd.DataEncryption.CustomerManaged = &coreapi.CustomerManagedEncryptionProfile{
					Kms: &coreapi.KmsEncryptionProfile{
						// Customer already requested v2, but the HostedCluster
						// mirror seeded below still shows v1 as active.
						ActiveKey: coreapi.KmsKey{Version: "v2", Name: "key1", VaultName: "vault1"},
					},
				}
			}},
			hasPlacement: true,
			seedKubeApplier: func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) ([]*kubeapplierapi.ApplyDesire, []*kubeapplierapi.ReadDesire) {
				t.Helper()
				// Rotation is still in flight: etcd is actually still encrypted
				// with v1.
				seedHostedClusterReadDesire(t, ctx, mockKubeApplier, "vault1", "key1", "v1")
				return nil, nil
			},
			syncCount: 1,
			verify: func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
				t.Helper()
				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)

				expectedFingerprint := backup.AzureKMSKeyFingerprint("vault1", "key1", "v1")
				for _, scheduleConfig := range testBackupConfig.Schedules() {
					desireName := backupApplyDesireName(testClusterID + "-" + scheduleConfig.Name)
					applyDesire, err := applyDesireCRUD.Get(ctx, desireName)
					require.NoError(t, err, "ApplyDesire %s should exist", desireName)
					require.NotNil(t, applyDesire.Spec.ServerSideApply)

					var got velerov1api.Schedule
					require.NoError(t, json.Unmarshal(applyDesire.Spec.ServerSideApply.KubeContent.Raw, &got))
					assert.Equal(t, expectedFingerprint, got.Annotations[internalcontrollerutils.HcpClusterKmsKeyFingerprintAnnotation],
						"%s must be tagged with the actually-active key (v1), not the customer-desired key (v2), while rotation is in flight", scheduleConfig.Name)
				}
			},
		},
		{
			name: "updates existing production desires when config parameters change",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(), nil)
				require.NoError(t, err)
			},
			hasPlacement: true,
			seedKubeApplier: func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) ([]*kubeapplierapi.ApplyDesire, []*kubeapplierapi.ReadDesire) {
				t.Helper()
				hostedClusterNamespace := controllerutils.HostedClusterNamespace(testEnvID, testClusterID)
				controlPlaneNamespace := fmt.Sprintf("%s-%s", hostedClusterNamespace, testDomainPrefix)
				managementClusterResourceID := testMgmtClusterResourceID()

				backupConfig := BackupConfig{
					BackupScheduleState:  coreapi.BackupScheduleStateEnabled,
					BackupCadenceProfile: BackupCadenceProduction,
				}
				schedules := backupConfig.Schedules()

				applyDesires := make([]*kubeapplierapi.ApplyDesire, 0, len(schedules))
				for _, schedule := range schedules {
					oldSchedule := NewScheduledBackup(testArmResourceIDStr, "", hostedClusterNamespace, controlPlaneNamespace, schedule, false)
					oldSchedule.Spec.Schedule = "0 0 * * *"
					oldSchedule.Spec.Template.TTL = metav1.Duration{Duration: schedule.TTL / 2}
					applyDesire, err := buildApplyDesireFromSchedule(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName, backupApplyDesireName(testClusterID+"-"+schedule.Name), managementClusterResourceID, oldSchedule)
					require.NoError(t, err)
					applyDesires = append(applyDesires, applyDesire)
				}

				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				for _, applyDesire := range applyDesires {
					_, err := applyDesireCRUD.Create(ctx, applyDesire, nil)
					require.NoError(t, err)
				}

				readDesireCRUD, err := mockKubeApplier.ReadDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)
				var readDesires []*kubeapplierapi.ReadDesire
				for _, applyDesire := range applyDesires {
					rdResourceIDStr := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
						testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName, applyDesire.ResourceID.Name,
					)
					rdResourceID := metadataapi.Must(azcorearm.ParseResourceID(rdResourceIDStr))
					readDesire := &kubeapplierapi.ReadDesire{
						CosmosMetadata: coreapi.CosmosMetadata{ResourceID: rdResourceID, PartitionKey: applyDesire.PartitionKey},
						Spec: kubeapplierapi.ReadDesireSpec{
							ManagementCluster: applyDesire.Spec.ManagementCluster,
							TargetItem:        applyDesire.Spec.TargetItem,
						},
						Tags: applyDesire.Tags,
					}
					_, err := readDesireCRUD.Create(ctx, readDesire, nil)
					require.NoError(t, err)
					readDesires = append(readDesires, readDesire)
				}
				return applyDesires, readDesires
			},
			syncCount: 1,
			verify: func(t *testing.T, ctx context.Context, _ *corecosmosstoragetesting.MockResourcesDBClient, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) {
				t.Helper()
				applyDesireCRUD, err := mockKubeApplier.ApplyDesiresForCluster(testKey.SubscriptionID, testKey.ResourceGroupName, testKey.HCPClusterName)
				require.NoError(t, err)

				for _, scheduleConfig := range testBackupConfig.Schedules() {
					desireName := backupApplyDesireName(testClusterID + "-" + scheduleConfig.Name)
					applyDesire, err := applyDesireCRUD.Get(ctx, desireName)
					require.NoError(t, err, "ApplyDesire %s should exist", desireName)
					assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, applyDesire.Spec.Type)
					require.NotNil(t, applyDesire.Spec.ServerSideApply)

					var got velerov1api.Schedule
					require.NoError(t, json.Unmarshal(applyDesire.Spec.ServerSideApply.KubeContent.Raw, &got))
					assert.Equal(t, scheduleConfig.Schedule, got.Spec.Schedule, "%s should have updated cron", scheduleConfig.Name)
					assert.Equal(t, metav1.Duration{Duration: scheduleConfig.TTL}, got.Spec.Template.TTL, "%s should have updated TTL", scheduleConfig.Name)
				}
			},
		},
		{
			name: "deployment-wide Disabled pauses schedules",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(), nil)
				require.NoError(t, err)
			},
			hasPlacement: true,
			backupConfig: &BackupConfig{
				BackupScheduleState:  coreapi.BackupScheduleStateDisabled,
				BackupCadenceProfile: BackupCadenceProduction,
			},
			syncCount: 6,
			verify:    verifyPaused(true),
		},
		{
			name: "admin API pause pauses schedules",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(), nil)
				require.NoError(t, err)
			},
			hasPlacement: true,
			backupConfig: &BackupConfig{
				BackupScheduleState:  coreapi.BackupScheduleStateEnabled,
				BackupCadenceProfile: BackupCadenceProduction,
			},
			spcOpts:   []func(*coreapi.ServiceProviderCluster){withAdminAPIPause},
			syncCount: 6,
			verify:    verifyPaused(true),
		},
		{
			name: "override lifts the deployment-wide pause",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(withBackupScheduleOverride), nil)
				require.NoError(t, err)
			},
			hasPlacement: true,
			backupConfig: &BackupConfig{
				BackupScheduleState:  coreapi.BackupScheduleStateDisabled,
				BackupCadenceProfile: BackupCadenceProduction,
			},
			clusterOpts: []func(*coreapi.Cluster){withBackupScheduleOverride},
			syncCount:   6,
			verify:      verifyPaused(false),
		},
		{
			name: "admin API pause outranks the override",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(withBackupScheduleOverride), nil)
				require.NoError(t, err)
			},
			hasPlacement: true,
			backupConfig: &BackupConfig{
				BackupScheduleState:  coreapi.BackupScheduleStateDisabled,
				BackupCadenceProfile: BackupCadenceProduction,
			},
			clusterOpts: []func(*coreapi.Cluster){withBackupScheduleOverride},
			spcOpts:     []func(*coreapi.ServiceProviderCluster){withAdminAPIPause},
			syncCount:   6,
			verify:      verifyPaused(true),
		},
		{
			name: "admin API pause re-pauses an overridden cluster",
			seedDB: func(t *testing.T, ctx context.Context, mockDB *corecosmosstoragetesting.MockResourcesDBClient) {
				t.Helper()
				_, err := mockDB.HCPClusters(testKey.SubscriptionID, testKey.ResourceGroupName).Create(ctx, newTestCluster(withBackupScheduleOverride), nil)
				require.NoError(t, err)
			},
			hasPlacement: true,
			// seedAllDesiresForConfig ships unpaused Schedules, standing in for the
			// steady state of a cluster whose override already lifted the
			// deployment-wide pause.
			seedKubeApplier: func(t *testing.T, ctx context.Context, mockKubeApplier *kubeappliercosmosstoragetesting.MockKubeApplierDBClient) ([]*kubeapplierapi.ApplyDesire, []*kubeapplierapi.ReadDesire) {
				t.Helper()
				return seedAllDesiresForConfig(t, ctx, mockKubeApplier, testBackupConfig)
			},
			backupConfig: &BackupConfig{
				BackupScheduleState:  coreapi.BackupScheduleStateDisabled,
				BackupCadenceProfile: BackupCadenceProduction,
			},
			clusterOpts: []func(*coreapi.Cluster){withBackupScheduleOverride},
			spcOpts:     []func(*coreapi.ServiceProviderCluster){withAdminAPIPause},
			syncCount:   1,
			verify:      verifyPaused(true),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			confirmedDeletions = make(map[string]bool)
			ctx := context.Background()
			mockResourcesDBClient := corecosmosstoragetesting.NewMockResourcesDBClient()
			mockKubeApplierDBClient := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
			mockKubeApplierDBClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
			mockKubeApplierDBClients.Register(testMgmtClusterResourceID(), mockKubeApplierDBClient)

			tt.seedDB(t, ctx, mockResourcesDBClient)
			if tt.seedKubeApplier != nil {
				_, _ = tt.seedKubeApplier(t, ctx, mockKubeApplierDBClient)
			}

			cfg := testBackupConfig
			if tt.backupConfig != nil {
				cfg = tt.backupConfig
			}

			clusterLister := &corelistertesting.SliceClusterLister{
				Clusters: []*coreapi.Cluster{newTestCluster(tt.clusterOpts...)},
			}

			var serviceProviderClusterList []*coreapi.ServiceProviderCluster
			if tt.hasPlacement {
				serviceProviderClusterList = []*coreapi.ServiceProviderCluster{newTestServiceProviderCluster(tt.spcOpts...)}
			}

			mcLister := &fleetlistertesting.SliceManagementClusterLister{
				ManagementClusters: []*fleetapi.ManagementCluster{
					{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: testMgmtClusterResourceID()}},
				},
			}

			syncer := &backupScheduleSyncer{
				cosmosClient:                        mockResourcesDBClient,
				clusterLister:                       clusterLister,
				serviceProviderClusterLister:        &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: serviceProviderClusterList},
				kubeApplierDBClients:                mockKubeApplierDBClients,
				applyDesireLister:                   &kubeapplierlistertesting.DBApplyDesireLister{Clients: mockKubeApplierDBClients, Lister: mcLister},
				readDesireLister:                    &kubeapplierlistertesting.DBReadDesireLister{Clients: mockKubeApplierDBClients, Lister: mcLister},
				hostedClusterNamespaceEnvIdentifier: testEnvID,
				backupConfig:                        cfg,
			}

			syncCount := max(tt.syncCount, 1)
			var err error
			for range syncCount {
				err = syncer.SyncOnce(ctx, testKey)
				if err != nil {
					break
				}
				if tt.afterSync != nil {
					tt.afterSync(t, ctx, mockKubeApplierDBClient)
				}
			}

			if tt.expectError {
				require.Error(t, err)
				if tt.errorContains != "" {
					assert.Contains(t, err.Error(), tt.errorContains)
				}
			} else {
				require.NoError(t, err)
			}

			if tt.verify != nil {
				tt.verify(t, ctx, mockResourcesDBClient, mockKubeApplierDBClient)
			}
		})
	}
}
