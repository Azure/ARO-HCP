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

package capacityreporting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/metrics/legacyregistry"
	"k8s.io/utils/ptr"

	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/fleet/pkg/azure/agentpools"
	"github.com/Azure/ARO-HCP/fleet/pkg/azure/agentpoolspec"
	"github.com/Azure/ARO-HCP/fleet/pkg/azure/skucache"
	fleetcontrollers "github.com/Azure/ARO-HCP/fleet/pkg/controllers/base"
	"github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/fleetcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/informers/fleetinformers"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
	"github.com/Azure/ARO-HCP/internal/kuberesources"
	capacityreportv1alpha1 "github.com/Azure/ARO-HCP/mgmt-agent/pkg/apis/capacityreport/v1alpha1"
)

type scalingTransport func(*http.Request) (*http.Response, error)

func (transport scalingTransport) Do(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func gatheredScaleCeilingTimestamps(t *testing.T) map[string]float64 {
	t.Helper()
	families, err := legacyregistry.DefaultGatherer.Gather()
	require.NoError(t, err)
	byStamp := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "fleet_scale_ceiling_last_success_timestamp_seconds" {
			continue
		}
		for _, sample := range family.Metric {
			require.NotNil(t, sample.Gauge)
			require.Len(t, sample.Label, 1)
			require.Equal(t, "stamp", sample.Label[0].GetName())
			byStamp[sample.Label[0].GetValue()] = sample.Gauge.GetValue()
		}
	}
	return byStamp
}

func TestScaleCeilingWatchInitializesMetricBeforeFirstRead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	cluster := testManagementCluster()
	previouslyCollected := testManagementCluster()
	previouslyCollected.ResourceID = testManagementClusterResourceID()
	previouslyCollected.PartitionKey = testStampIdentifier
	db, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, []any{cluster, previouslyCollected})
	require.NoError(t, err)

	stamp := cluster.GetStampIdentifier()
	scaleCeilingLastSuccess.DeleteLabelValues(stamp)
	scaleCeilingLastSuccess.WithLabelValues(testStampIdentifier).Set(123)
	t.Cleanup(func() {
		scaleCeilingLastSuccess.DeleteLabelValues(stamp)
		scaleCeilingLastSuccess.DeleteLabelValues(testStampIdentifier)
	})

	// The initial list succeeds, but every direct management-cluster Get times out.
	managementClusters := fleetinformers.NewManagementClusterInformer(db.GlobalListers().ManagementClusters(), db)
	stamps := fleetinformers.NewStampInformer(db.GlobalListers().Stamps(), db)
	controller := NewManagementClusterScaleCeilingReportingController(
		managementClusters, stamps,
		&parentReadFailureDB{FleetDBClient: db, err: context.DeadlineExceeded}, nil, "eastus", nil, nil,
		fleetcontrollers.StampWatchingControllerConfig{},
	)
	reconciles := fleetcontrollers.ReconcileTotal.WithLabelValues(ManagementClusterScaleCeilingReportingControllerName)
	before := testutil.ToFloat64(reconciles)
	workers.Go(func() { managementClusters.RunWithContext(ctx) })
	workers.Go(func() { stamps.RunWithContext(ctx) })
	workers.Go(func() { controller.Run(ctx, 1) })
	require.Eventually(t, func() bool { return testutil.ToFloat64(reconciles) >= before+2 }, 5*time.Second, 10*time.Millisecond)
	require.Subset(t, gatheredScaleCeilingTimestamps(t), map[string]float64{stamp: 0, testStampIdentifier: 123})
}

func TestScaleCeilingLastSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		key := testKey()
		cluster := testManagementCluster()
		cluster.ResourceID = testManagementClusterResourceID()
		cluster.PartitionKey = key.StampIdentifier
		db, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, []any{cluster})
		require.NoError(t, err)
		clusters := db.Stamps().ManagementClusters(key.StampIdentifier)
		lister := &errorReadDesireLister{SliceReadDesireLister: &kubeapplierlistertesting.SliceReadDesireLister{}}
		credential := &azfake.TokenCredential{}
		workerCount := 1
		options := &policy.ClientOptions{Transport: scalingTransport(func(request *http.Request) (*http.Response, error) {
			var body string
			switch {
			case strings.HasSuffix(request.URL.Path, "/agentPools"):
				body = fmt.Sprintf(`{"value":[{"properties":{"vmSize":"test","count":%d,"nodeLabels":{"aro-hcp.azure.com/role":"worker"},"tags":{"aks-nic-secondary-count":"2"}}}]}`, workerCount)
			case strings.HasSuffix(request.URL.Path, "/skus"):
				body = `{"value":[{"name":"test","resourceType":"virtualMachines","capabilities":[{"name":"vCPUs","value":"2"},{"name":"MemoryGB","value":"8"}]}]}`
			default:
				t.Fatalf("unexpected Azure request: %s", request.URL.Path)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
		})}
		factory, _ := agentpools.NewClientFactory(credential, options)
		syncer := &scaleCeilingReportingSyncer{
			fleetDBClient: db, readDesireLister: lister,
			agentPoolClientFactory: factory, skuCache: skucache.NewSKUCache("eastus", credential, options, nil),
		}
		t.Cleanup(func() { scaleCeilingLastSuccess.DeleteLabelValues(key.StampIdentifier) })

		// A management cluster waiting for its ReadDesire is visible before the first success.
		require.NoError(t, syncer.SyncOnce(ctx, key))
		require.Subset(t, gatheredScaleCeilingTimestamps(t), map[string]float64{key.StampIdentifier: 0})
		lister.Desires = []*kubeapplierapi.ReadDesire{buildTestReadDesire(nil)}
		require.NoError(t, syncer.SyncOnce(ctx, key))
		require.Equal(t, float64(time.Now().Unix()), gatheredScaleCeilingTimestamps(t)[key.StampIdentifier])
		published, err := clusters.Scheduling().Get(ctx, fleetapi.SchedulingResourceName)
		require.NoError(t, err)

		time.Sleep(scaleCeilingResyncPeriod)
		require.NoError(t, syncer.SyncOnce(ctx, key))
		lastSuccess := float64(time.Now().Unix())
		require.Equal(t, lastSuccess, gatheredScaleCeilingTimestamps(t)[key.StampIdentifier])
		unchanged, err := clusters.Scheduling().Get(ctx, fleetapi.SchedulingResourceName)
		require.NoError(t, err)
		require.Equal(t, published.CosmosETag, unchanged.CosmosETag, "an unchanged ceiling refreshes only the metric")

		time.Sleep(scaleCeilingResyncPeriod)
		lister.err = errors.New("capacity report read failed")
		require.ErrorIs(t, syncer.SyncOnce(ctx, key), lister.err)
		require.Equal(t, lastSuccess, gatheredScaleCeilingTimestamps(t)[key.StampIdentifier])
		lister.err = nil

		workerCount = 2 // Force a different ceiling and a scheduling Replace.
		writeErr := errors.New("injected scheduling replace failure")
		syncer.fleetDBClient = schedulingReplaceFailureDB{db, writeErr}
		require.ErrorIs(t, syncer.SyncOnce(ctx, key), writeErr)
		require.Equal(t, lastSuccess, gatheredScaleCeilingTimestamps(t)[key.StampIdentifier])
		afterFailure, err := clusters.Scheduling().Get(ctx, fleetapi.SchedulingResourceName)
		require.NoError(t, err)
		require.Equal(t, unchanged.CosmosETag, afterFailure.CosmosETag)

		time.Sleep(scaleCeilingResyncPeriod)
		syncer.fleetDBClient = db
		require.NoError(t, syncer.SyncOnce(ctx, key))
		require.Equal(t, float64(time.Now().Unix()), gatheredScaleCeilingTimestamps(t)[key.StampIdentifier])
		afterRetry, err := clusters.Scheduling().Get(ctx, fleetapi.SchedulingResourceName)
		require.NoError(t, err)
		require.Equal(t, int64(4), afterRetry.Status.ScaleCeiling.Capacity.Cpu().Value())

		require.NoError(t, clusters.Delete(ctx, fleetapi.ManagementClusterResourceName))
		require.True(t, cosmosstorageutils.IsNotFoundError(syncer.SyncOnce(ctx, key)))
		require.NotContains(t, gatheredScaleCeilingTimestamps(t), key.StampIdentifier)
	})
}

// Delegate reads to the same database so only the scheduling Replace fails.
type schedulingReplaceFailureDB struct {
	fleetcosmosstorage.FleetDBClient
	err error
}

func (db schedulingReplaceFailureDB) Stamps() fleetcosmosstorage.StampsCRUD {
	return schedulingReplaceFailureStamps{db.FleetDBClient.Stamps(), db.err}
}

type schedulingReplaceFailureStamps struct {
	fleetcosmosstorage.StampsCRUD
	err error
}

func (s schedulingReplaceFailureStamps) ManagementClusters(stamp string) fleetcosmosstorage.ManagementClustersCRUD {
	return schedulingReplaceFailureClusters{s.StampsCRUD.ManagementClusters(stamp), s.err}
}

type schedulingReplaceFailureClusters struct {
	fleetcosmosstorage.ManagementClustersCRUD
	err error
}

type schedulingCRUD = cosmosstorageutils.ResourceCRUD[fleetapi.ManagementClusterScheduling, *fleetapi.ManagementClusterScheduling]

func (c schedulingReplaceFailureClusters) Scheduling() schedulingCRUD {
	return schedulingReplaceFailureCRUD{c.ManagementClustersCRUD.Scheduling(), c.err}
}

type schedulingReplaceFailureCRUD struct {
	schedulingCRUD
	err error
}

func (s schedulingReplaceFailureCRUD) Replace(context.Context, *fleetapi.ManagementClusterScheduling, *azcosmos.ItemOptions) (*fleetapi.ManagementClusterScheduling, error) {
	return nil, s.err
}

func TestScalingSKULookupFailurePreservesScheduling(t *testing.T) {
	for _, test := range []struct {
		name       string
		observed   bool
		configured string
		want       corev1.ResourceList
	}{
		{
			name: "mixed-observed-and-bootstrap", observed: true, configured: "2",
			want: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("12"), corev1.ResourceMemory: resource.MustParse("48Gi"),
				kuberesources.SwiftNICResourceName: resource.MustParse("11"),
			},
		},
		{name: "configured-NIC-only", configured: "2", want: corev1.ResourceList{kuberesources.SwiftNICResourceName: resource.MustParse("8")}},
		{name: "configured-explicit-zero", configured: "0", want: corev1.ResourceList{kuberesources.SwiftNICResourceName: resource.MustParse("0")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			managementCluster := testManagementCluster()
			database, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, []any{managementCluster})
			require.NoError(t, err)
			report := &capacityreportv1alpha1.CapacityReport{Status: capacityreportv1alpha1.CapacityReportStatus{
				Conditions: []metav1.Condition{{Type: capacityreportv1alpha1.ConditionTypeReportCurrent, Status: metav1.ConditionTrue}},
			}}
			pools := []armcontainerservice.AgentPool{{Properties: &armcontainerservice.ManagedClusterAgentPoolProfileProperties{
				VMSize: ptr.To("Standard_Bootstrap"), Count: ptr.To(int32(1)), EnableAutoScaling: ptr.To(true), MaxCount: ptr.To(int32(4)),
				NodeLabels: workerNodeLabels(), Tags: map[string]*string{agentpoolspec.SwiftSecondaryNICCountTag: ptr.To(test.configured)},
			}}}
			if test.observed {
				report.Status.Nodes = []capacityreportv1alpha1.NodeSKUCapacity{{
					SKU: "Standard_Observed", Ready: 2, Allocatable: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourceMemory: resource.MustParse("32Gi"),
						kuberesources.SwiftNICResourceName: resource.MustParse("2"),
					},
				}}
				pools = append(pools, armcontainerservice.AgentPool{Properties: &armcontainerservice.ManagedClusterAgentPoolProfileProperties{
					VMSize: ptr.To("Standard_Observed"), Count: ptr.To(int32(3)), NodeLabels: workerNodeLabels(),
				}})
			}
			lookupFails, skuCalls := true, 0
			transport := scalingTransport(func(request *http.Request) (*http.Response, error) {
				var body any
				status := http.StatusOK
				switch {
				case strings.HasSuffix(request.URL.Path, "/agentPools"):
					body = map[string]any{"value": pools}
				case strings.HasSuffix(request.URL.Path, "/skus"):
					skuCalls++
					body = map[string]any{"value": []any{map[string]any{"name": "Standard_Bootstrap", "resourceType": "virtualMachines", "capabilities": []map[string]string{{"name": "vCPUs", "value": "2"}, {"name": "MemoryGB", "value": "8"}}}}}
					if lookupFails {
						status = http.StatusForbidden
						body = map[string]any{"error": map[string]string{"code": "AuthorizationFailed", "message": "injected SKU lookup failure"}}
					}
				default:
					t.Fatalf("unexpected Azure request: %s", request.URL.Path)
				}
				encoded, err := json.Marshal(body)
				require.NoError(t, err)
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(encoded))), Request: request}, nil
			})
			credential := &azfake.TokenCredential{}
			options := &policy.ClientOptions{Transport: transport}
			factory, _ := agentpools.NewClientFactory(credential, options)
			desire := controllerutils.BuildReadDesire(kubeapplierapihelpers.ToManagementClusterScopedReadDesireResourceIDString(scaleCeilingTestStampIdentifier, ReadDesireName), managementCluster.ResourceID, CapacityReportTarget)
			desire.Status = buildTestReadDesire(report).Status
			syncer := &scaleCeilingReportingSyncer{
				fleetDBClient: database, readDesireLister: &kubeapplierlistertesting.SliceReadDesireLister{Desires: []*kubeapplierapi.ReadDesire{desire}},
				agentPoolClientFactory: factory, skuCache: skucache.NewSKUCache("eastus", credential, options, nil),
			}
			key := fleetcontrollers.StampKey{StampIdentifier: scaleCeilingTestStampIdentifier}
			crud := database.Stamps().ManagementClusters(key.StampIdentifier).Scheduling()
			require.ErrorContains(t, syncer.SyncOnce(ctx, key), "AuthorizationFailed")
			_, err = crud.Get(ctx, fleetapi.SchedulingResourceName)
			require.True(t, cosmosstorageutils.IsNotFoundError(err), "SKU failure must not create scheduling")
			first := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			require.NoError(t, syncer.persistMaxCapacity(ctx, key.StampIdentifier, corev1.ResourceList{kuberesources.SwiftNICResourceName: resource.MustParse("9")}, &first))
			before, err := crud.Get(ctx, fleetapi.SchedulingResourceName)
			require.NoError(t, err)
			require.Positive(t, skuCalls)
			require.ErrorContains(t, syncer.SyncOnce(ctx, key), "AuthorizationFailed")
			stable, err := crud.Get(ctx, fleetapi.SchedulingResourceName)
			require.NoError(t, err)
			require.Equal(t, before, stable, "SKU failure preserves every field, including ceiling, conditions, timestamps and ETag")
			lookupFails = false
			require.NoError(t, syncer.SyncOnce(ctx, key))
			recovered, err := crud.Get(ctx, fleetapi.SchedulingResourceName)
			require.NoError(t, err)
			wantRecovered := test.want.DeepCopy()
			addScaled(wantRecovered, corev1.ResourceCPU, resource.MustParse("2"), 4)
			addScaled(wantRecovered, corev1.ResourceMemory, resource.MustParse("8Gi"), 4)
			assertResourceListEqual(t, wantRecovered, recovered.Status.ScaleCeiling.Capacity, "successful SKU lookup publishes observed and fallback contributions")
			condition := meta.FindStatusCondition(recovered.Status.Conditions, fleetapi.ConditionTypeScalingDataCurrent)
			require.NotNil(t, condition)
			require.Equal(t, metav1.ConditionTrue, condition.Status)
			require.Equal(t, "DataCollected", condition.Reason)
			require.NotEqual(t, before.CosmosETag, recovered.CosmosETag)
		})
	}
}
