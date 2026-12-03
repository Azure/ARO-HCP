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
package autonode

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	hyperv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// seedStatusTestCluster creates the HCP cluster plus its ServiceProviderCluster
// in the mock DB, mirroring what CreateServiceProviderCluster would have done
// by the time this syncer first runs. The cluster requests AutoNode: this
// syncer only mirrors clusters that did.
func seedStatusTestCluster(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, opts ...func(*coreapi.Cluster)) {
	t.Helper()

	cluster := newTestCluster(append([]func(*coreapi.Cluster){withExperimentalAutoNode}, opts...)...)
	_, err := db.HCPClusters(testSub, testRG).Create(ctx, cluster, nil)
	require.NoError(t, err)

	_, err = corecosmosstorage.GetOrCreateServiceProviderCluster(ctx, db, testClusterResourceID())
	require.NoError(t, err)
}

// newAutoNodeReadDesire builds a ReadDesire carrying a marshaled HostedCluster
// whose status.autoNode is the given value.
func newAutoNodeReadDesire(t *testing.T, autoNode hyperv1beta1.AutoNodeStatus) *kubeapplierapi.ReadDesire {
	t.Helper()

	hc := &hyperv1beta1.HostedCluster{}
	hc.APIVersion = "hypershift.openshift.io/v1beta1"
	hc.Kind = "HostedCluster"
	hc.SetName(testClusterName)
	hc.Status.AutoNode = autoNode
	raw, err := json.Marshal(hc)
	require.NoError(t, err)

	rdResourceIDStr := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
		testSub, testRG, testClusterName, kubeapplierhelpers.ReadDesireNameReadonlyHostedCluster,
	)
	return &kubeapplierapi.ReadDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   metadataapi.Must(azcorearm.ParseResourceID(rdResourceIDStr)),
			PartitionKey: strings.ToLower(testMgmtClusterResourceID().String()),
		},
		Status: kubeapplierapi.ReadDesireStatus{
			KubeContent: &kruntime.RawExtension{Raw: raw},
		},
	}
}

// newAutoNodeReadDesireWithCondition builds a ReadDesire carrying a marshaled
// HostedCluster whose status.autoNode and AutoNodeEnabled condition are the
// given values, for pinning the "enabled but zero nodes" vs "not enabled"
// distinction that the condition (not the node counts) resolves.
func newAutoNodeReadDesireWithCondition(t *testing.T, autoNode hyperv1beta1.AutoNodeStatus, condition metav1.Condition) *kubeapplierapi.ReadDesire {
	t.Helper()

	hc := &hyperv1beta1.HostedCluster{}
	hc.APIVersion = "hypershift.openshift.io/v1beta1"
	hc.Kind = "HostedCluster"
	hc.SetName(testClusterName)
	hc.Status.AutoNode = autoNode
	hc.Status.Conditions = []metav1.Condition{condition}
	raw, err := json.Marshal(hc)
	require.NoError(t, err)

	rdResourceIDStr := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
		testSub, testRG, testClusterName, kubeapplierhelpers.ReadDesireNameReadonlyHostedCluster,
	)
	return &kubeapplierapi.ReadDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   metadataapi.Must(azcorearm.ParseResourceID(rdResourceIDStr)),
			PartitionKey: strings.ToLower(testMgmtClusterResourceID().String()),
		},
		Status: kubeapplierapi.ReadDesireStatus{
			KubeContent: &kruntime.RawExtension{Raw: raw},
		},
	}
}

// newEmptyHostedClusterReadDesire builds a ReadDesire with no kubeContent. With
// successful set, it records a successful read that found no HostedCluster (a
// confirmed absence); without it, the cache has not observed the object yet.
func newEmptyHostedClusterReadDesire(successful bool) *kubeapplierapi.ReadDesire {
	rdResourceIDStr := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
		testSub, testRG, testClusterName, kubeapplierhelpers.ReadDesireNameReadonlyHostedCluster,
	)
	readDesire := &kubeapplierapi.ReadDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   metadataapi.Must(azcorearm.ParseResourceID(rdResourceIDStr)),
			PartitionKey: strings.ToLower(testMgmtClusterResourceID().String()),
		},
	}
	if successful {
		readDesire.Status.Conditions = []metav1.Condition{{
			Type:   kubeapplierapi.ConditionTypeSuccessful,
			Status: metav1.ConditionTrue,
			Reason: kubeapplierapi.ConditionReasonNoErrors,
		}}
	}
	return readDesire
}

// seedStatusTestClusterWithStoredAutoNode seeds the cluster and stores a
// previously mirrored AutoNode status on its ServiceProviderCluster.
func seedStatusTestClusterWithStoredAutoNode(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, opts ...func(*coreapi.Cluster)) {
	t.Helper()

	seedStatusTestCluster(t, ctx, db, opts...)
	spcCRUD := db.ServiceProviderClusters(testSub, testRG, testClusterName)
	existing, err := spcCRUD.Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	replacement := existing.DeepCopy()
	replacement.Status.AutoNode = &coreapi.ServiceProviderClusterAutoNodeStatus{
		NodeCount: ptr.To(int32(7)),
		Condition: &coreapi.ServiceProviderClusterAutoNodeCondition{
			Status: string(metav1.ConditionTrue),
			Reason: "AsExpected",
		},
	}
	_, err = spcCRUD.Replace(ctx, replacement, nil)
	require.NoError(t, err)
}

// newAutoNodeApplyDesire builds the named AutoNodeEnabler ApplyDesire
// document carrying the given status conditions, for pinning how
// AutoNodeStatus surfaces a stuck/rejected delivery.
func newAutoNodeApplyDesire(name string, conditions ...metav1.Condition) *kubeapplierapi.ApplyDesire {
	adResourceIDStr := kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(
		testSub, testRG, testClusterName, name,
	)
	return &kubeapplierapi.ApplyDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   metadataapi.Must(azcorearm.ParseResourceID(adResourceIDStr)),
			PartitionKey: strings.ToLower(testMgmtClusterResourceID().String()),
		},
		Status: kubeapplierapi.ApplyDesireStatus{
			Conditions: conditions,
		},
	}
}

func newStatusTestSyncer(
	db *corecosmosstoragetesting.MockResourcesDBClient,
	desires []*kubeapplierapi.ReadDesire,
	applyDesires ...*kubeapplierapi.ApplyDesire,
) *autoNodeStatusSyncer {
	return &autoNodeStatusSyncer{
		resourcesDBClient:            db,
		clusterLister:                &corelistertesting.DBClusterLister{ResourcesDBClient: db},
		readDesireLister:             &kubeapplierlistertesting.SliceReadDesireLister{Desires: desires},
		applyDesireLister:            &kubeapplierlistertesting.SliceApplyDesireLister{Desires: applyDesires},
		serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: db},
	}
}

func getStoredAutoNode(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) *coreapi.ServiceProviderClusterAutoNodeStatus {
	t.Helper()
	spc, err := db.ServiceProviderClusters(testSub, testRG, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	return spc.Status.AutoNode
}

func TestAutoNodeStatusSyncer_SyncOnce(t *testing.T) {
	tests := []struct {
		name         string
		seed         func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, opts ...func(*coreapi.Cluster))
		desires      func(t *testing.T) []*kubeapplierapi.ReadDesire
		applyDesires func(t *testing.T) []*kubeapplierapi.ApplyDesire
		expected     *coreapi.ServiceProviderClusterAutoNodeStatus
	}{
		{
			name: "cluster not found is a no-op",
			seed: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ ...func(*coreapi.Cluster)) {
			},
		},
		{
			name: "cluster being deleted is a no-op",
			seed: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ ...func(*coreapi.Cluster)) {
				seedStatusTestCluster(t, ctx, db, func(c *coreapi.Cluster) {
					c.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				})
			},
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{NodeCount: ptr.To(int32(3))})}
			},
			expected: nil,
		},
		{
			name: "no ReadDesire yet is a no-op",
			seed: seedStatusTestCluster,
			// GetCachedHostedClusterForCluster returns (nil, nil); we wait for
			// kube-applier to observe the HostedCluster.
			expected: nil,
		},
		{
			name: "AutoNode counts are mirrored",
			seed: seedStatusTestCluster,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{
					NodeCount:      ptr.To(int32(3)),
					NodeClaimCount: ptr.To(int32(5)),
					VCPUs:          ptr.To(int32(24)),
				})}
			},
			expected: &coreapi.ServiceProviderClusterAutoNodeStatus{
				NodeCount:      ptr.To(int32(3)),
				NodeClaimCount: ptr.To(int32(5)),
				VCPUs:          ptr.To(int32(24)),
			},
		},
		{
			name: "zero counts are mirrored, not treated as absent",
			seed: seedStatusTestCluster,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{
					NodeCount:      ptr.To(int32(0)),
					NodeClaimCount: ptr.To(int32(0)),
					VCPUs:          ptr.To(int32(0)),
				})}
			},
			expected: &coreapi.ServiceProviderClusterAutoNodeStatus{
				NodeCount:      ptr.To(int32(0)),
				NodeClaimCount: ptr.To(int32(0)),
				VCPUs:          ptr.To(int32(0)),
			},
		},
		{
			name: "partially reported AutoNode is mirrored as-is",
			seed: seedStatusTestCluster,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{
					NodeClaimCount: ptr.To(int32(2)),
				})}
			},
			expected: &coreapi.ServiceProviderClusterAutoNodeStatus{NodeClaimCount: ptr.To(int32(2))},
		},
		{
			name: "empty status.autoNode maps to nil",
			seed: seedStatusTestCluster,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{})}
			},
			expected: nil,
		},
		{
			name: "AutoNodeEnabled condition True but zero nodes: distinguishable from not-enabled",
			seed: seedStatusTestCluster,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				// metav1.Time unmarshals into the local time zone, so the
				// expectation is built from the same conversion.
				transitionTime := metav1.Time{Time: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).Local()}
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesireWithCondition(t,
					hyperv1beta1.AutoNodeStatus{},
					metav1.Condition{
						Type:               string(hyperv1beta1.AutoNodeEnabled),
						Status:             metav1.ConditionTrue,
						Reason:             "AsExpected",
						LastTransitionTime: transitionTime,
					},
				)}
			},
			expected: func() *coreapi.ServiceProviderClusterAutoNodeStatus {
				transitionTime := metav1.Time{Time: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).Local()}
				return &coreapi.ServiceProviderClusterAutoNodeStatus{
					Condition: &coreapi.ServiceProviderClusterAutoNodeCondition{
						Status:             string(metav1.ConditionTrue),
						Reason:             "AsExpected",
						LastTransitionTime: transitionTime,
					},
				}
			}(),
		},
		{
			name: "AutoNodeEnabled condition False/AutoNodeNotConfigured: distinguishable from never-observed",
			seed: seedStatusTestCluster,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesireWithCondition(t,
					hyperv1beta1.AutoNodeStatus{},
					metav1.Condition{
						Type:    string(hyperv1beta1.AutoNodeEnabled),
						Status:  metav1.ConditionFalse,
						Reason:  hyperv1beta1.AutoNodeNotConfiguredReason,
						Message: "AutoNode is not configured",
					},
				)}
			},
			expected: &coreapi.ServiceProviderClusterAutoNodeStatus{
				Condition: &coreapi.ServiceProviderClusterAutoNodeCondition{
					Status:  string(metav1.ConditionFalse),
					Reason:  hyperv1beta1.AutoNodeNotConfiguredReason,
					Message: "AutoNode is not configured",
				},
			},
		},
		{
			name: "cluster that did not request AutoNode never writes a mirror",
			seed: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ ...func(*coreapi.Cluster)) {
				seedStatusTestCluster(t, ctx, db, func(c *coreapi.Cluster) {
					c.ServiceProviderProperties.ExperimentalFeatures.AutoNode = ""
				})
			},
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				// HyperShift reports False/AutoNodeNotConfigured for a
				// cluster without AutoNode. The gate must keep that state
				// off every ServiceProviderCluster.
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesireWithCondition(t,
					hyperv1beta1.AutoNodeStatus{},
					metav1.Condition{
						Type:   string(hyperv1beta1.AutoNodeEnabled),
						Status: metav1.ConditionFalse,
						Reason: hyperv1beta1.AutoNodeNotConfiguredReason,
					},
				)}
			},
			expected: nil,
		},
		{
			name: "cluster that did not request AutoNode clears a previously stored mirror",
			seed: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ ...func(*coreapi.Cluster)) {
				seedStatusTestClusterWithStoredAutoNode(t, ctx, db, func(c *coreapi.Cluster) {
					c.ServiceProviderProperties.ExperimentalFeatures.AutoNode = ""
				})
			},
			expected: nil,
		},
		{
			name: "disabling AutoNode clears a previously mirrored value",
			seed: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ ...func(*coreapi.Cluster)) {
				seedStatusTestCluster(t, ctx, db)
				spcCRUD := db.ServiceProviderClusters(testSub, testRG, testClusterName)
				existing, err := spcCRUD.Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.NoError(t, err)
				replacement := existing.DeepCopy()
				replacement.Status.AutoNode = &coreapi.ServiceProviderClusterAutoNodeStatus{NodeCount: ptr.To(int32(7))}
				_, err = spcCRUD.Replace(ctx, replacement, nil)
				require.NoError(t, err)
			},
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				// The hypershift-operator zeroes status.autoNode on disable.
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{})}
			},
			expected: nil,
		},
		{
			name: "rejected ApplyDesire is surfaced even though the HostedCluster mirror is otherwise nil",
			seed: seedStatusTestCluster,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				// HostedCluster observed and reconciled, but AutoNode was
				// never actually delivered to it (no AutoNodeEnabled
				// condition, no counts) - exactly what you'd see if the SSA
				// itself was rejected before ever reaching the object.
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{})}
			},
			applyDesires: func(t *testing.T) []*kubeapplierapi.ApplyDesire {
				return []*kubeapplierapi.ApplyDesire{newAutoNodeApplyDesire(autoNodeApplyDesireName, metav1.Condition{
					Type:    kubeapplierapi.ConditionTypeSuccessfullyApplied,
					Status:  metav1.ConditionFalse,
					Reason:  kubeapplierapi.ConditionReasonKubeAPIError,
					Message: "HostedCluster.spec.autoNode.provisionerConfig.karpenter.platform: Unsupported value: \"Azure\"",
				})}
			},
			expected: &coreapi.ServiceProviderClusterAutoNodeStatus{
				DeliveryCondition: &coreapi.ServiceProviderClusterAutoNodeCondition{
					Status:  string(metav1.ConditionFalse),
					Reason:  kubeapplierapi.ConditionReasonKubeAPIError,
					Message: "HostedCluster.spec.autoNode.provisionerConfig.karpenter.platform: Unsupported value: \"Azure\"",
				},
			},
		},
		{
			name: "successfully applied ApplyDesire does not populate DeliveryCondition",
			seed: seedStatusTestCluster,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{
					NodeCount: ptr.To(int32(1)),
				})}
			},
			applyDesires: func(t *testing.T) []*kubeapplierapi.ApplyDesire {
				return []*kubeapplierapi.ApplyDesire{newAutoNodeApplyDesire(autoNodeApplyDesireName, metav1.Condition{
					Type:   kubeapplierapi.ConditionTypeSuccessfullyApplied,
					Status: metav1.ConditionTrue,
					Reason: kubeapplierapi.ConditionReasonNoErrors,
				})}
			},
			expected: &coreapi.ServiceProviderClusterAutoNodeStatus{
				NodeCount: ptr.To(int32(1)),
			},
		},
		{
			name: "operand image ApplyDesire failure is surfaced with the desire name when the primary succeeded",
			seed: seedStatusTestCluster,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{})}
			},
			applyDesires: func(t *testing.T) []*kubeapplierapi.ApplyDesire {
				return []*kubeapplierapi.ApplyDesire{
					newAutoNodeApplyDesire(autoNodeApplyDesireName, metav1.Condition{
						Type:   kubeapplierapi.ConditionTypeSuccessfullyApplied,
						Status: metav1.ConditionTrue,
						Reason: kubeapplierapi.ConditionReasonNoErrors,
					}),
					newAutoNodeApplyDesire(autoNodeOperandImageApplyDesireName, metav1.Condition{
						Type:               kubeapplierapi.ConditionTypeSuccessfullyApplied,
						Status:             metav1.ConditionFalse,
						Reason:             kubeapplierapi.ConditionReasonKubeAPIError,
						Message:            "HostedControlPlane annotation rejected",
						LastTransitionTime: metav1.Date(2026, 1, 2, 3, 4, 5, 0, time.Local),
					}),
				}
			},
			expected: &coreapi.ServiceProviderClusterAutoNodeStatus{
				DeliveryCondition: &coreapi.ServiceProviderClusterAutoNodeCondition{
					Status:             string(metav1.ConditionFalse),
					Reason:             kubeapplierapi.ConditionReasonKubeAPIError,
					Message:            autoNodeOperandImageApplyDesireName + ": HostedControlPlane annotation rejected",
					LastTransitionTime: metav1.Date(2026, 1, 2, 3, 4, 5, 0, time.Local),
				},
			},
		},
		{
			name: "operand image ApplyDesire legacy Successful failure is surfaced",
			seed: seedStatusTestCluster,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{})}
			},
			applyDesires: func(t *testing.T) []*kubeapplierapi.ApplyDesire {
				return []*kubeapplierapi.ApplyDesire{newAutoNodeApplyDesire(autoNodeOperandImageApplyDesireName, metav1.Condition{
					Type:    kubeapplierapi.ConditionTypeSuccessful,
					Status:  metav1.ConditionFalse,
					Reason:  kubeapplierapi.ConditionReasonKubeAPIError,
					Message: "legacy failure",
				})}
			},
			expected: &coreapi.ServiceProviderClusterAutoNodeStatus{
				DeliveryCondition: &coreapi.ServiceProviderClusterAutoNodeCondition{
					Status:  string(metav1.ConditionFalse),
					Reason:  kubeapplierapi.ConditionReasonKubeAPIError,
					Message: autoNodeOperandImageApplyDesireName + ": legacy failure",
				},
			},
		},
		{
			name: "primary ApplyDesire failure wins verbatim when both desires failed",
			seed: seedStatusTestCluster,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{})}
			},
			applyDesires: func(t *testing.T) []*kubeapplierapi.ApplyDesire {
				return []*kubeapplierapi.ApplyDesire{
					newAutoNodeApplyDesire(autoNodeOperandImageApplyDesireName, metav1.Condition{
						Type:    kubeapplierapi.ConditionTypeSuccessfullyApplied,
						Status:  metav1.ConditionFalse,
						Reason:  kubeapplierapi.ConditionReasonKubeAPIError,
						Message: "operand rejected",
					}),
					newAutoNodeApplyDesire(autoNodeApplyDesireName, metav1.Condition{
						Type:    kubeapplierapi.ConditionTypeSuccessfullyApplied,
						Status:  metav1.ConditionUnknown,
						Reason:  kubeapplierapi.ConditionReasonKubeAPIError,
						Message: "primary rejected",
					}),
				}
			},
			expected: &coreapi.ServiceProviderClusterAutoNodeStatus{
				DeliveryCondition: &coreapi.ServiceProviderClusterAutoNodeCondition{
					Status:  string(metav1.ConditionUnknown),
					Reason:  kubeapplierapi.ConditionReasonKubeAPIError,
					Message: "primary rejected",
				},
			},
		},
		{
			name: "absent operand image ApplyDesire with a healthy primary reports no DeliveryCondition",
			seed: seedStatusTestCluster,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{
					NodeCount: ptr.To(int32(2)),
				})}
			},
			applyDesires: func(t *testing.T) []*kubeapplierapi.ApplyDesire {
				return []*kubeapplierapi.ApplyDesire{newAutoNodeApplyDesire(autoNodeApplyDesireName, metav1.Condition{
					Type:   kubeapplierapi.ConditionTypeSuccessfullyApplied,
					Status: metav1.ConditionTrue,
					Reason: kubeapplierapi.ConditionReasonNoErrors,
				})}
			},
			expected: &coreapi.ServiceProviderClusterAutoNodeStatus{
				NodeCount: ptr.To(int32(2)),
			},
		},
		{
			name: "confirmed absent HostedCluster clears a previously mirrored value",
			seed: seedStatusTestClusterWithStoredAutoNode,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newEmptyHostedClusterReadDesire(true)}
			},
			expected: nil,
		},
		{
			name: "confirmed absent HostedCluster with a failed ApplyDesire keeps only the DeliveryCondition",
			seed: seedStatusTestClusterWithStoredAutoNode,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newEmptyHostedClusterReadDesire(true)}
			},
			applyDesires: func(t *testing.T) []*kubeapplierapi.ApplyDesire {
				return []*kubeapplierapi.ApplyDesire{newAutoNodeApplyDesire(autoNodeApplyDesireName, metav1.Condition{
					Type:    kubeapplierapi.ConditionTypeSuccessfullyApplied,
					Status:  metav1.ConditionFalse,
					Reason:  kubeapplierapi.ConditionReasonKubeAPIError,
					Message: "apply rejected",
				})}
			},
			expected: &coreapi.ServiceProviderClusterAutoNodeStatus{
				DeliveryCondition: &coreapi.ServiceProviderClusterAutoNodeCondition{
					Status:  string(metav1.ConditionFalse),
					Reason:  kubeapplierapi.ConditionReasonKubeAPIError,
					Message: "apply rejected",
				},
			},
		},
		{
			name: "cold cache without a successful read does not replace the stored value",
			seed: seedStatusTestClusterWithStoredAutoNode,
			desires: func(t *testing.T) []*kubeapplierapi.ReadDesire {
				return []*kubeapplierapi.ReadDesire{newEmptyHostedClusterReadDesire(false)}
			},
			expected: &coreapi.ServiceProviderClusterAutoNodeStatus{
				NodeCount: ptr.To(int32(7)),
				Condition: &coreapi.ServiceProviderClusterAutoNodeCondition{
					Status: string(metav1.ConditionTrue),
					Reason: "AsExpected",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
			db := corecosmosstoragetesting.NewMockResourcesDBClient()
			tt.seed(t, ctx, db)

			var desires []*kubeapplierapi.ReadDesire
			if tt.desires != nil {
				desires = tt.desires(t)
			}
			var applyDesires []*kubeapplierapi.ApplyDesire
			if tt.applyDesires != nil {
				applyDesires = tt.applyDesires(t)
			}

			require.NoError(t, newStatusTestSyncer(db, desires, applyDesires...).SyncOnce(ctx, testKey()))

			if _, err := db.HCPClusters(testSub, testRG).Get(ctx, testClusterName); err != nil {
				// Nothing was seeded; there is no ServiceProviderCluster to assert on.
				return
			}
			assert.Equal(t, tt.expected, getStoredAutoNode(t, ctx, db))
		})
	}
}

// TestAutoNodeStatusSyncer_OperandDeliveryRecovery checks that a stored
// operand image delivery failure is cleared after that desire recovers.
func TestAutoNodeStatusSyncer_OperandDeliveryRecovery(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	db := corecosmosstoragetesting.NewMockResourcesDBClient()
	seedStatusTestCluster(t, ctx, db)

	desires := []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{
		NodeCount: ptr.To(int32(1)),
	})}
	primary := newAutoNodeApplyDesire(autoNodeApplyDesireName, metav1.Condition{
		Type:   kubeapplierapi.ConditionTypeSuccessfullyApplied,
		Status: metav1.ConditionTrue,
		Reason: kubeapplierapi.ConditionReasonNoErrors,
	})
	failedOperand := newAutoNodeApplyDesire(autoNodeOperandImageApplyDesireName, metav1.Condition{
		Type:    kubeapplierapi.ConditionTypeSuccessfullyApplied,
		Status:  metav1.ConditionFalse,
		Reason:  kubeapplierapi.ConditionReasonKubeAPIError,
		Message: "operand rejected",
	})
	require.NoError(t, newStatusTestSyncer(db, desires, primary, failedOperand).SyncOnce(ctx, testKey()))
	stored := getStoredAutoNode(t, ctx, db)
	require.NotNil(t, stored)
	require.NotNil(t, stored.DeliveryCondition, "operand image delivery failure was not surfaced")
	assert.Equal(t, autoNodeOperandImageApplyDesireName+": operand rejected", stored.DeliveryCondition.Message)

	recoveredOperand := newAutoNodeApplyDesire(autoNodeOperandImageApplyDesireName, metav1.Condition{
		Type:   kubeapplierapi.ConditionTypeSuccessfullyApplied,
		Status: metav1.ConditionTrue,
		Reason: kubeapplierapi.ConditionReasonNoErrors,
	})
	require.NoError(t, newStatusTestSyncer(db, desires, primary, recoveredOperand).SyncOnce(ctx, testKey()))
	assert.Equal(t, &coreapi.ServiceProviderClusterAutoNodeStatus{NodeCount: ptr.To(int32(1))}, getStoredAutoNode(t, ctx, db))
}

// TestAutoNodeStatusSyncer_NoReplaceWhenUnchanged guards the compare in
// SyncOnce. Karpenter node counts churn on every scale event and this syncer
// runs on a 5 minute resync, so without the compare every steady-state cycle
// would issue a Cosmos Replace whose only effect is a new _etag.
func TestAutoNodeStatusSyncer_NoReplaceWhenUnchanged(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	db := corecosmosstoragetesting.NewMockResourcesDBClient()
	seedStatusTestCluster(t, ctx, db)

	desires := []*kubeapplierapi.ReadDesire{newAutoNodeReadDesire(t, hyperv1beta1.AutoNodeStatus{
		NodeCount:      ptr.To(int32(3)),
		NodeClaimCount: ptr.To(int32(3)),
		VCPUs:          ptr.To(int32(24)),
	})}
	syncer := newStatusTestSyncer(db, desires)

	require.NoError(t, syncer.SyncOnce(ctx, testKey()))

	spcCRUD := db.ServiceProviderClusters(testSub, testRG, testClusterName)
	afterFirst, err := spcCRUD.Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)

	require.NoError(t, syncer.SyncOnce(ctx, testKey()))

	afterSecond, err := spcCRUD.Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	assert.Equal(t, afterFirst.CosmosETag, afterSecond.CosmosETag,
		"ServiceProviderCluster.CosmosETag changed despite an identical AutoNode status; the syncer wrote unnecessarily")
}
