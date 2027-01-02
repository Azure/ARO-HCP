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

package billing

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controllerconfig"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/billingcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// Record patch requests while the shared billing fake enforces patch conditions.
type managedRGPatchClient struct {
	billingcosmosstorage.BillingDBClient
	patches     []billingcosmosstorage.BillingRecordPatch
	patchErr    error
	beforePatch func()
}

func (c *managedRGPatchClient) BillingRecords(subscriptionID string) billingcosmosstorage.BillingRecordCRUD {
	return &managedRGPatchCRUD{BillingRecordCRUD: c.BillingDBClient.BillingRecords(subscriptionID), client: c}
}

type managedRGPatchCRUD struct {
	billingcosmosstorage.BillingRecordCRUD
	client *managedRGPatchClient
}

func (c *managedRGPatchCRUD) Get(ctx context.Context, name string) (*billingapi.BillingRecord, error) {
	return nil, errors.New("unexpected live billing read")
}

func (c *managedRGPatchCRUD) Patch(ctx context.Context, name string, patch billingcosmosstorage.BillingRecordPatch) error {
	c.client.patches = append(c.client.patches, patch)
	if c.client.patchErr != nil {
		return c.client.patchErr
	}
	if c.client.beforePatch != nil {
		c.client.beforePatch()
	}
	return c.BillingRecordCRUD.Patch(ctx, name, patch)
}

// requireManagedRGOnlyPatch checks that patch sets only the managed RG, to
// want, so Billing-owned watermarks and other fields are preserved, and that
// it is rejected for a record that already has a deletion time.
func requireManagedRGOnlyPatch(t *testing.T, patch billingcosmosstorage.BillingRecordPatch, want string) {
	t.Helper()
	before := newTestBillingRecord(t, testClusterUID, newTestClusterResourceID(t))
	before.CreationTime = mustParseTime("2025-01-15T10:30:00Z")
	before.ManagedResourceGroup = "previous-rg"
	before.LastBillingTimeOfMngtEvent = ptr.To(mustParseTime("2026-10-01T00:00:00Z"))

	patched := before.DeepCopy()
	require.NoError(t, patch.ApplyTo(patched), "applying the patch to an active record")
	expected := before.DeepCopy()
	expected.ManagedResourceGroup = want
	require.Empty(t, cmp.Diff(expected, patched, cmp.AllowUnexported(azcorearm.ResourceID{}, azcorearm.ResourceType{})), "the patch must change only the managed resource group")

	closed := before.DeepCopy()
	closed.DeletionTime = ptr.To(mustParseTime("2026-10-02T00:00:00Z"))
	require.True(t, cosmosstorageutils.IsPreconditionFailedError(patch.ApplyTo(closed)), "the patch must require an active record")
}

type unexpectedBillingLookup struct {
	corelisters.BillingLister
	t *testing.T
}

func (l unexpectedBillingLookup) GetByID(context.Context, string) (*billingapi.BillingRecord, error) {
	l.t.Fatal("invalid cluster billing link must be rejected before looking up the document")
	return nil, nil
}

func TestReconcileBillingManagedResourceGroup(t *testing.T) {
	created := mustParseTime("2025-01-15T10:30:00Z")
	desired := coreapihelpers.ToResourceGroupResourceIDString(testSubscriptionID, "managed-rg")
	for _, tt := range []struct {
		name                         string
		changeCluster                func(*coreapi.Cluster)
		changeDoc                    func(*billingapi.BillingRecord)
		missingCluster, missingCache bool
		patchErr                     error
		wantErr                      string
		wantPatchError               bool
		wantReason                   string
		wantPatches                  int
		wantRG                       string
		forbidBillingLookup          bool
	}{
		{name: "repairs customer RG", wantPatches: 1, wantRG: desired},
		{name: "repairs missing RG", changeDoc: func(d *billingapi.BillingRecord) { d.ManagedResourceGroup = "" }, wantPatches: 1, wantRG: desired},
		{name: "converged", changeDoc: func(d *billingapi.BillingRecord) { d.ManagedResourceGroup = desired }},
		{name: "noncanonical RG is corrected", changeDoc: func(d *billingapi.BillingRecord) { d.ManagedResourceGroup = strings.ToUpper(desired) + "/" }, wantPatches: 1, wantRG: desired},
		{name: "unset configured RG clears stale billing RG", changeCluster: func(c *coreapi.Cluster) { c.CustomerProperties.Platform.ManagedResourceGroup = "" }, wantPatches: 1, wantRG: "", wantReason: "MissingManagedResourceGroup", wantErr: "cluster has no configured managed resource group"},
		{name: "unset RG already matches", changeCluster: func(c *coreapi.Cluster) { c.CustomerProperties.Platform.ManagedResourceGroup = "" }, changeDoc: func(d *billingapi.BillingRecord) { d.ManagedResourceGroup = "" }, wantReason: "MissingManagedResourceGroup", wantErr: "cluster has no configured managed resource group"},
		{name: "unset RG and patch failure preserve both errors", changeCluster: func(c *coreapi.Cluster) { c.CustomerProperties.Platform.ManagedResourceGroup = "" }, patchErr: errors.New("patch failed"), wantPatchError: true, wantPatches: 1, wantReason: "MissingManagedResourceGroup", wantErr: "cluster has no configured managed resource group"},
		{name: "unset RG and removed document retain configuration error", changeCluster: func(c *coreapi.Cluster) { c.CustomerProperties.Platform.ManagedResourceGroup = "" }, patchErr: &azcore.ResponseError{StatusCode: http.StatusNotFound}, wantPatches: 1, wantReason: "MissingManagedResourceGroup", wantErr: "cluster has no configured managed resource group"},
		{name: "unlinked cluster", changeCluster: func(c *coreapi.Cluster) { c.ServiceProviderProperties.BillingDocumentCosmosID = "" }},
		{name: "missing UID", changeCluster: func(c *coreapi.Cluster) { c.ServiceProviderProperties.ClusterUID = "" }, wantReason: "ClusterIdentityMismatch", forbidBillingLookup: true},
		{name: "UID disagrees with billing link", changeCluster: func(c *coreapi.Cluster) { c.ServiceProviderProperties.ClusterUID = "new-incarnation" }, wantReason: "ClusterIdentityMismatch", forbidBillingLookup: true},
		{name: "wrong resource", changeDoc: func(d *billingapi.BillingRecord) {
			d.ClusterResourceID = metadataapi.Must(azcorearm.ParseResourceID(newTestClusterResourceID(t).String() + "-other"))
		}, wantReason: "ClusterIdentityMismatch"},
		{name: "missing resource ID", changeDoc: func(d *billingapi.BillingRecord) { d.ClusterResourceID = nil }, wantReason: "ClusterIdentityMismatch"},
		{name: "repair uses cluster subscription", changeDoc: func(d *billingapi.BillingRecord) {
			d.ResourceID = metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/another-subscription/providers/Microsoft.RedHatOpenShift/billingRecords/" + testClusterUID))
		}, wantPatches: 1, wantRG: desired},
		{name: "deleted billing", changeDoc: func(d *billingapi.BillingRecord) { d.DeletionTime = &created }},
		{name: "deleting cluster", changeCluster: func(c *coreapi.Cluster) { c.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: created} }},
		{name: "legacy deleting cluster", changeCluster: func(c *coreapi.Cluster) {
			c.ServiceProviderProperties.ProvisioningState = coreapi.ProvisioningStateDeleting
		}},
		{name: "cluster cache miss", missingCluster: true},
		{name: "billing cache miss waits for informer", missingCache: true},
		{name: "patch failure", patchErr: errors.New("patch failed"), wantPatchError: true, wantErr: "patch failed", wantPatches: 1, wantRG: desired},
		{name: "concurrent billing deletion", patchErr: &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed}, wantPatchError: true, wantPatches: 1, wantRG: desired},
		{name: "concurrent document removal", patchErr: &azcore.ResponseError{StatusCode: http.StatusNotFound}, wantPatches: 1, wantRG: desired},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var reasons []string
			logger := funcr.NewJSON(func(line string) {
				var entry map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &entry))
				if entry["event"] == "billing_metadata_inconsistency" {
					reasons = append(reasons, entry["reason"].(string))
				}
			}, funcr.Options{})
			ctx := utils.ContextWithLogger(t.Context(), logger)
			cluster := newTestCluster(t, testClusterUID, coreapi.ProvisioningStateSucceeded, &created)
			cluster.ServiceProviderProperties.BillingDocumentCosmosID = testClusterUID
			cluster.CustomerProperties.Platform.ManagedResourceGroup = "managed-rg"
			if tt.changeCluster != nil {
				tt.changeCluster(cluster)
			}
			billingClient := billingcosmosstoragetesting.NewMockBillingDBClient()
			doc := newTestBillingRecord(t, testClusterUID, newTestClusterResourceID(t))
			doc.CreationTime = created
			doc.ManagedResourceGroup = coreapihelpers.ToResourceGroupResourceIDString(testSubscriptionID, testResourceGroupName)
			require.NoError(t, billingClient.BillingRecords(testSubscriptionID).Create(ctx, doc), "storing the test billing record")
			cachedDoc := doc.DeepCopy()
			if tt.changeDoc != nil {
				tt.changeDoc(cachedDoc)
			}
			var cachedDocs []*billingapi.BillingRecord
			if !tt.missingCache {
				cachedDocs = append(cachedDocs, cachedDoc)
			}
			client := &managedRGPatchClient{BillingDBClient: billingClient, patchErr: tt.patchErr}
			var cachedClusters []*coreapi.Cluster
			if !tt.missingCluster {
				cachedClusters = append(cachedClusters, cluster)
			}
			billingLister := &corelistertesting.SliceBillingLister{BillingRecords: cachedDocs}
			var lookup corelisters.BillingLister = billingLister
			if tt.forbidBillingLookup {
				lookup = unexpectedBillingLookup{t: t}
			}
			syncer := newReconcileBillingManagedResourceGroupSyncer(client,
				&corelistertesting.SliceClusterLister{Clusters: cachedClusters}, lookup)
			err := syncer.SyncOnce(ctx, newTestClusterKey())
			if tt.wantPatchError {
				require.ErrorIs(t, err, tt.patchErr)
			}
			if len(tt.wantErr) != 0 {
				require.ErrorContains(t, err, tt.wantErr)
			} else if !tt.wantPatchError {
				require.NoError(t, err)
			}
			if tt.wantReason != "" {
				if diff := cmp.Diff([]string{tt.wantReason}, reasons); diff != "" {
					t.Fatalf("diagnostics (-want +got):\n%s", diff)
				}
			} else {
				require.Empty(t, reasons)
			}
			require.Len(t, client.patches, tt.wantPatches)
			for _, patch := range client.patches {
				requireManagedRGOnlyPatch(t, patch, tt.wantRG)
			}
			if tt.wantPatches > 0 && tt.patchErr == nil {
				persisted := billingClient.GetBillingRecords()[doc.ResourceID.Name]
				if diff := cmp.Diff(tt.wantRG, persisted.ManagedResourceGroup); diff != "" {
					t.Fatalf("managed RG (-want +got):\n%s", diff)
				}
				billingLister.BillingRecords = []*billingapi.BillingRecord{persisted.DeepCopy()}
				retryErr := syncer.SyncOnce(ctx, newTestClusterKey())
				if len(tt.wantErr) != 0 {
					require.ErrorContains(t, retryErr, tt.wantErr)
				} else {
					require.NoError(t, retryErr)
				}
				require.Len(t, client.patches, 1)
			}
			if tt.missingCache {
				billingLister.BillingRecords = []*billingapi.BillingRecord{doc.DeepCopy()}
				require.NoError(t, syncer.SyncOnce(ctx, newTestClusterKey()))
				require.Len(t, client.patches, 1, "repair resumes when the informer discovers the document")
				require.Empty(t, cmp.Diff(desired, billingClient.GetBillingRecords()[doc.ResourceID.Name].ManagedResourceGroup), "the repaired record must have the desired managed resource group")
			}
		})
	}
}

func TestManagedRGPatchPreservesOtherFieldsAndSkipsClosedRecords(t *testing.T) {
	for _, tc := range []struct {
		name       string
		change     func(*billingapi.BillingRecord)
		wantRepair bool
	}{
		{name: "unrelated update preserved", change: func(d *billingapi.BillingRecord) { d.Location = "westus3" }, wantRepair: true},
		{name: "billing watermark preserved", change: func(d *billingapi.BillingRecord) {
			d.LastBillingTimeOfMngtEvent = ptr.To(mustParseTime("2026-10-01T00:00:00Z"))
		}, wantRepair: true},
		{name: "concurrent deletion stops repair", change: func(d *billingapi.BillingRecord) {
			d.DeletionTime = ptr.To(mustParseTime("2026-10-01T00:00:00Z"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
			created := mustParseTime("2025-01-15T10:30:00Z")
			cluster := newTestCluster(t, testClusterUID, coreapi.ProvisioningStateSucceeded, &created)
			cluster.ServiceProviderProperties.BillingDocumentCosmosID = testClusterUID
			cluster.CustomerProperties.Platform.ManagedResourceGroup = "managed-rg"
			doc := newTestBillingRecord(t, testClusterUID, cluster.ID)
			doc.CreationTime = created
			doc.ManagedResourceGroup = "customer-rg"
			billingDB := billingcosmosstoragetesting.NewMockBillingDBClient()
			require.NoError(t, billingDB.BillingRecords(testSubscriptionID).Create(ctx, doc), "storing the test billing record")
			stored := billingDB.GetBillingRecords()[doc.ResourceID.Name]
			concurrent := stored.DeepCopy()
			tc.change(concurrent)
			want := concurrent.DeepCopy()
			if tc.wantRepair {
				want.ManagedResourceGroup = coreapihelpers.ToResourceGroupResourceIDString(testSubscriptionID, "managed-rg")
			}
			client := &managedRGPatchClient{BillingDBClient: billingDB, beforePatch: func() {
				tc.change(stored)
			}}
			billingLister := &corelistertesting.SliceBillingLister{BillingRecords: []*billingapi.BillingRecord{doc.DeepCopy()}}
			syncer := newReconcileBillingManagedResourceGroupSyncer(client,
				&corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster.DeepCopy()}}, billingLister)
			err := syncer.SyncOnce(ctx, newTestClusterKey())
			if tc.wantRepair {
				require.NoError(t, err)
			} else {
				require.True(t, cosmosstorageutils.IsPreconditionFailedError(err), "%v", err)
			}
			require.Len(t, client.patches, 1)
			persisted := billingDB.GetBillingRecords()[doc.ResourceID.Name]
			want.CosmosETag = persisted.CosmosETag
			want.CosmosTimestamp = persisted.CosmosTimestamp
			if diff := cmp.Diff(want, persisted, cmp.Comparer(func(a, b *azcorearm.ResourceID) bool {
				if a == nil || b == nil {
					return a == b
				}
				return a.String() == b.String()
			})); diff != "" {
				t.Fatalf("persisted document (-want +got):\n%s", diff)
			}
			client.beforePatch = nil
			billingLister.BillingRecords = []*billingapi.BillingRecord{persisted.DeepCopy()}
			require.NoError(t, syncer.SyncOnce(ctx, newTestClusterKey()))
			require.Len(t, client.patches, 1)
		})
	}
}

type managedRGNotifier struct {
	cache.SharedIndexInformer
	handler cache.ResourceEventHandler
	options cache.HandlerOptions
	err     error
}

func (n *managedRGNotifier) HasSynced() bool { return true }

func (n *managedRGNotifier) AddEventHandlerWithOptions(handler cache.ResourceEventHandler, options cache.HandlerOptions) (cache.ResourceEventHandlerRegistration, error) {
	n.handler = handler
	n.options = options
	return nil, n.err
}

type managedRGRecordingSyncer struct {
	keys chan controllerutils.HCPClusterKey
}

func (s *managedRGRecordingSyncer) SyncOnce(_ context.Context, key controllerutils.HCPClusterKey) error {
	s.keys <- key
	return nil
}

type managedRGInformers struct {
	coreinformers.BackendInformers
	clusterInformer *managedRGNotifier
	billingInformer *managedRGNotifier
	clusterLister   corelisters.ClusterLister
	billingLister   corelisters.BillingLister
}

func (i *managedRGInformers) Clusters() (cache.SharedIndexInformer, corelisters.ClusterLister) {
	return i.clusterInformer, i.clusterLister
}

func (i *managedRGInformers) BillingRecords() (cache.SharedIndexInformer, corelisters.BillingLister) {
	return i.billingInformer, i.billingLister
}

func (i *managedRGInformers) ServiceProviderClusters() (cache.SharedIndexInformer, corelisters.ServiceProviderClusterLister) {
	return &managedRGNotifier{}, nil
}

func (i *managedRGInformers) ManagementClusterContents() (cache.SharedIndexInformer, corelisters.ManagementClusterContentLister) {
	return &managedRGNotifier{}, nil
}

func TestManagedRGWatchRouting(t *testing.T) {
	for _, tc := range []struct {
		name      string
		notify    func(*managedRGNotifier, *managedRGNotifier, *coreapi.Cluster, *billingapi.BillingRecord)
		wantNames []string
	}{
		{name: "cluster add", notify: func(c, b *managedRGNotifier, cluster *coreapi.Cluster, doc *billingapi.BillingRecord) {
			c.handler.OnAdd(cluster, true)
		}, wantNames: []string{testClusterName}},
		{name: "cluster resync", notify: func(c, b *managedRGNotifier, cluster *coreapi.Cluster, doc *billingapi.BillingRecord) {
			c.handler.OnUpdate(cluster, cluster)
		}, wantNames: []string{testClusterName}},
		{name: "billing add maps ARM ID rather than document UUID", notify: func(c, b *managedRGNotifier, cluster *coreapi.Cluster, doc *billingapi.BillingRecord) {
			b.handler.OnAdd(doc, true)
		}, wantNames: []string{testClusterName}},
		{name: "billing resync queues current cluster", notify: func(c, b *managedRGNotifier, cluster *coreapi.Cluster, doc *billingapi.BillingRecord) {
			b.handler.OnUpdate(doc, doc)
		}, wantNames: []string{testClusterName}},
		{name: "billing resource ID change queues current cluster only", notify: func(c, b *managedRGNotifier, cluster *coreapi.Cluster, doc *billingapi.BillingRecord) {
			other := metadataapi.Must(billingapi.NewBillingRecord(newBillingTestCluster(doc.ResourceID.Name, metadataapi.Must(azcorearm.ParseResourceID(cluster.ID.String()+"-other")))))
			b.handler.OnUpdate(doc, other)
		}, wantNames: []string{testClusterName + "-other"}},
		{name: "missing billing resource ID", notify: func(c, b *managedRGNotifier, cluster *coreapi.Cluster, doc *billingapi.BillingRecord) {
			b.handler.OnAdd(&billingapi.BillingRecord{}, true)
		}},
		{name: "wrong resource type", notify: func(c, b *managedRGNotifier, cluster *coreapi.Cluster, doc *billingapi.BillingRecord) {
			b.handler.OnAdd(metadataapi.Must(billingapi.NewBillingRecord(newBillingTestCluster(doc.ResourceID.Name, metadataapi.Must(azcorearm.ParseResourceID(cluster.ID.String()+"/nodePools/np"))))), true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(utils.ContextWithLogger(t.Context(), testr.New(t)))
				defer cancel()
				clusterNotifier, billingNotifier := &managedRGNotifier{}, &managedRGNotifier{}
				cluster := newTestCluster(t, testClusterUID, coreapi.ProvisioningStateSucceeded, nil)
				other := cluster.DeepCopy()
				other.ID = metadataapi.Must(azcorearm.ParseResourceID(cluster.ID.String() + "-other"))
				other.ResourceID = other.ID
				other.Name = other.ID.Name
				resources, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, other})
				require.NoError(t, err)
				informers := &managedRGInformers{
					clusterInformer: clusterNotifier,
					clusterLister:   &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster, other}},
				}
				syncer := &managedRGRecordingSyncer{keys: make(chan controllerutils.HCPClusterKey, 10)}
				controller := controllerutils.NewClusterWatchingController(ReconcileBillingManagedResourceGroupControllerName, resources, informers, nil, time.Hour, syncer)
				controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
				queue, ok := controller.(billingResourceEnqueuer)
				require.True(t, ok, "cluster controller must support resource-ID enqueueing")
				err = watchBillingManagedResourceGroup(queue, billingNotifier)
				require.NoError(t, err)
				require.Equal(t, time.Hour, *clusterNotifier.options.ResyncPeriod)
				require.Equal(t, time.Hour, *billingNotifier.options.ResyncPeriod)
				doc := newTestBillingRecord(t, testClusterUID, cluster.ID)
				tc.notify(clusterNotifier, billingNotifier, cluster, doc)
				go controller.Run(ctx, 1)
				synctest.Wait()
				time.Sleep(time.Second)
				synctest.Wait()
				cancel()
				synctest.Wait()
				close(syncer.keys)
				var gotNames []string
				for key := range syncer.keys {
					require.Equal(t, testSubscriptionID, key.SubscriptionID)
					require.Equal(t, testResourceGroupName, key.ResourceGroupName)
					gotNames = append(gotNames, key.HCPClusterName)
				}
				if diff := cmp.Diff(tc.wantNames, gotNames); diff != "" {
					t.Fatalf("queued clusters (-want +got):\n%s", diff)
				}
			})
		})
	}
}

func TestManagedRGWatchRegistrationErrors(t *testing.T) {
	failure := errors.New("watch registration failed")
	for _, tc := range []struct {
		name       string
		billingErr error
	}{
		{name: "registered"},
		{name: "billing", billingErr: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := instantiateReconcileBillingManagedResourceGroupController(controllerconfig.ControllerContext{
				BackendInformers: &managedRGInformers{clusterInformer: &managedRGNotifier{}, billingInformer: &managedRGNotifier{err: tc.billingErr}},
			})
			require.ErrorIs(t, err, tc.billingErr)
		})
	}
}

func TestManagedRGControllerStatus(t *testing.T) {
	created := mustParseTime("2026-10-21T12:00:00Z")
	for _, tc := range []struct {
		name         string
		configured   string
		wantError    string
		wantDegraded metav1.ConditionStatus
	}{
		{name: "repair succeeds", configured: "managed-rg", wantDegraded: metav1.ConditionFalse},
		{name: "missing configuration", wantError: "cluster has no configured managed resource group", wantDegraded: metav1.ConditionTrue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
			cluster := newTestCluster(t, testClusterUID, coreapi.ProvisioningStateSucceeded, nil)
			cluster.CustomerProperties.Platform.ManagedResourceGroup = tc.configured
			cluster.ServiceProviderProperties.BillingDocumentCosmosID = testClusterUID
			resources, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster})
			require.NoError(t, err)
			doc := newTestBillingRecord(t, testClusterUID, cluster.ID)
			doc.CreationTime = created
			doc.ManagedResourceGroup = "stale-rg"
			billingDB := billingcosmosstoragetesting.NewMockBillingDBClient()
			require.NoError(t, billingDB.BillingRecords(testSubscriptionID).Create(ctx, doc), "storing the test billing record")
			clusterLister := &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}}
			billingLister := &corelistertesting.SliceBillingLister{BillingRecords: []*billingapi.BillingRecord{doc}}
			controller, err := instantiateReconcileBillingManagedResourceGroupController(controllerconfig.ControllerContext{
				ResourcesDBClient: resources,
				BillingDBClient:   billingDB,
				BackendInformers: &managedRGInformers{
					clusterInformer: &managedRGNotifier{},
					billingInformer: &managedRGNotifier{},
					clusterLister:   clusterLister,
					billingLister:   billingLister,
				},
			})
			require.NoError(t, err)
			syncErr := controller.(controllerutils.Controller).SyncOnce(ctx, newTestClusterKey())
			if len(tc.wantError) != 0 {
				require.ErrorContains(t, syncErr, tc.wantError)
			} else {
				require.NoError(t, syncErr)
			}
			status, err := resources.HCPClusters(testSubscriptionID, testResourceGroupName).Controllers(testClusterName).Get(ctx, ReconcileBillingManagedResourceGroupControllerName)
			require.NoError(t, err)
			condition := meta.FindStatusCondition(status.Status.Conditions, "Degraded")
			require.NotNil(t, condition)
			if diff := cmp.Diff(tc.wantDegraded, condition.Status); len(diff) != 0 {
				t.Fatalf("degraded status (-want +got):\n%s", diff)
			}
			if len(tc.wantError) != 0 {
				require.Contains(t, condition.Message, tc.wantError)
			}
			repairedCluster := cluster.DeepCopy()
			repairedCluster.CustomerProperties.Platform.ManagedResourceGroup = "managed-rg"
			clusterLister.Clusters = []*coreapi.Cluster{repairedCluster}
			persisted, err := billingDB.BillingRecords(testSubscriptionID).Get(ctx, doc.ResourceID.Name)
			require.NoError(t, err)
			billingLister.BillingRecords = []*billingapi.BillingRecord{persisted}
			require.NoError(t, controller.(controllerutils.Controller).SyncOnce(ctx, newTestClusterKey()))
			recoveredStatus, err := resources.HCPClusters(testSubscriptionID, testResourceGroupName).Controllers(testClusterName).Get(ctx, ReconcileBillingManagedResourceGroupControllerName)
			require.NoError(t, err)
			recoveredCondition := meta.FindStatusCondition(recoveredStatus.Status.Conditions, "Degraded")
			require.NotNil(t, recoveredCondition)
			if diff := cmp.Diff(metav1.ConditionFalse, recoveredCondition.Status); len(diff) != 0 {
				t.Fatalf("recovered status (-want +got):\n%s", diff)
			}
		})
	}
}
