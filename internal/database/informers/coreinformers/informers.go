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

package coreinformers

import (
	"context"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	utilsclock "k8s.io/utils/clock"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/informerutils"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	// These durations indicate the maximum time it will take for us to notice a new instance of a particular type.
	// Remember that these will not fire in order, so it's entirely possible to get an operation for subscription we have no observed.
	SubscriptionRelistDuration                    = 30 * time.Minute
	ClusterRelistDuration                         = 30 * time.Minute
	NodePoolRelistDuration                        = 30 * time.Minute
	ExternalAuthRelistDuration                    = 30 * time.Minute
	ServiceProviderClusterRelistDuration          = 30 * time.Minute
	ServiceProviderNodePoolRelistDuration         = 30 * time.Minute
	ServiceProviderExternalAuthRelistDuration     = 30 * time.Minute
	ControllerRelistDuration                      = 30 * time.Minute
	AllOperationsRelistDuration                   = 30 * time.Minute
	ActiveOperationsRelistDuration                = 30 * time.Minute
	ManagementClusterContentRelistDuration        = 30 * time.Second
	SystemAdminCredentialRequestRelistDuration    = 30 * time.Minute
	SystemAdminCredentialRevocationRelistDuration = 30 * time.Minute
	BillingRelistDuration                         = 30 * time.Second
)

// NewSubscriptionInformer creates an unstarted SharedIndexInformer for subscriptions
// using the default relist duration.
func NewSubscriptionInformer(lister cosmosstorageutils.GlobalLister[coreapi.Subscription], cosmosClient cosmosstorageutils.ChangeFeedClient) cache.SharedIndexInformer {
	return NewSubscriptionInformerWithRelistDuration(lister, cosmosClient, SubscriptionRelistDuration)
}

// NewSubscriptionInformerWithRelistDuration creates an unstarted SharedIndexInformer for subscriptions
// with a configurable relist duration.
func NewSubscriptionInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.Subscription], cosmosClient cosmosstorageutils.ChangeFeedClient, relistDuration time.Duration) cache.SharedIndexInformer {
	lw := informerutils.NewChangeFeedListWatcher[coreapi.Subscription, *coreapi.Subscription, cosmosstorageutils.GenericDocument[coreapi.Subscription]](
		[]azcorearm.ResourceType{azcorearm.NewResourceType("Microsoft.Resources", "subscriptions")},
		utilsclock.RealClock{},
		lister,
		cosmosClient,
		relistDuration,
		"resources",
	)

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw.ToListWatch(), InformerName: "Subscriptions"},
		&coreapi.Subscription{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod:      1 * time.Hour, // this is only a default.  Shorter resyncs can be added when registering handlers.
			ObjectDescription: "Subscription",
		},
	)
}

// NewBillingInformer creates an unstarted SharedIndexInformer for billing records
// with a subscription index using the default relist duration.
func NewBillingInformer(lister cosmosstorageutils.GlobalLister[billingapi.BillingRecord]) cache.SharedIndexInformer {
	return NewBillingInformerWithRelistDuration(lister, BillingRelistDuration)
}

// NewBillingInformerWithRelistDuration creates an unstarted SharedIndexInformer for billing records
// with a subscription index and a configurable relist duration.
func NewBillingInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[billingapi.BillingRecord], relistDuration time.Duration) cache.SharedIndexInformer {
	lw := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
			logger := utils.LoggerFromContext(ctx)
			logger.Info("listing billing documents")
			defer logger.Info("finished listing billing documents")

			iter, err := lister.List(ctx, nil)
			if err != nil {
				return nil, err
			}

			list := &billingapi.BillingRecordList{}
			list.ResourceVersion = "0"
			for _, record := range iter.Items(ctx) {
				// Billing snapshots show the document in its stored layout and are
				// tagged with the billed cluster's resource ID, as before the switch
				// to records.
				logger := informerutils.CosmosSnapshotLogger(ctx, "billing", record, record.ClusterResourceID)
				if snapshot, err := billingcosmosstorage.BillingRecordSnapshot(record); err != nil {
					logger.Error(err, "failed to serialize billing record for snapshot")
				} else {
					logger.Info(fmt.Sprintf("dumping billing document for resourceID %v", record.ClusterResourceID),
						"snapshotType", "cosmos", "content", snapshot,
					)
				}
				list.Items = append(list.Items, *record)
			}
			if err := iter.GetError(); err != nil {
				return nil, err
			}

			return list, nil
		},
		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			return informerutils.NewExpiringWatcher(ctx, relistDuration), nil
		},
	}

	return cache.NewSharedIndexInformerWithOptions(
		// The informer name labels Cosmos request metrics, so it keeps its original value.
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw, InformerName: "BillingDocs"},
		&billingapi.BillingRecord{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: 1 * time.Hour, // this is only a default.  Shorter resyncs can be added when registering handlers.
			Indexers: cache.Indexers{
				corelisters.BySubscription: billingRecordSubscriptionIndexFunc,
			},
			ObjectDescription: "BillingRecord",
		},
	)
}

// NewClusterInformer creates an unstarted SharedIndexInformer for clusters
// with subscription and resource group indexes using the default relist duration.
func NewClusterInformer(lister cosmosstorageutils.GlobalLister[coreapi.Cluster], cosmosClient cosmosstorageutils.ChangeFeedClient) cache.SharedIndexInformer {
	return NewClusterInformerWithRelistDuration(lister, cosmosClient, ClusterRelistDuration)
}

// NewClusterInformerWithRelistDuration creates an unstarted SharedIndexInformer for clusters
// with subscription and resource group indexes and a configurable relist duration.
func NewClusterInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.Cluster], cosmosClient cosmosstorageutils.ChangeFeedClient, relistDuration time.Duration) cache.SharedIndexInformer {
	lw := informerutils.NewChangeFeedListWatcher[coreapi.Cluster, *coreapi.Cluster, cosmosstorageutils.GenericDocument[coreapi.Cluster]](
		[]azcorearm.ResourceType{coreapi.ClusterResourceType},
		utilsclock.RealClock{},
		lister,
		cosmosClient,
		relistDuration,
		"resources",
	)

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw.ToListWatch(), InformerName: "Clusters"},
		&coreapi.Cluster{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: 1 * time.Hour, // this is only a default.  Shorter resyncs can be added when registering handlers.
			Indexers: cache.Indexers{
				corelisters.BySubscription:  clusterSubscriptionIndexFunc,
				corelisters.ByResourceGroup: resourceGroupIndexFunc,
			},
			ObjectDescription: "Cluster",
		},
	)
}

// NewNodePoolInformer creates an unstarted SharedIndexInformer for node pools
// with resource group and cluster indexes using the default relist duration.
func NewNodePoolInformer(lister cosmosstorageutils.GlobalLister[coreapi.NodePool], cosmosClient cosmosstorageutils.ChangeFeedClient) cache.SharedIndexInformer {
	return NewNodePoolInformerWithRelistDuration(lister, cosmosClient, NodePoolRelistDuration)
}

// NewNodePoolInformerWithRelistDuration creates an unstarted SharedIndexInformer for node pools
// with resource group and cluster indexes and a configurable relist duration.
func NewNodePoolInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.NodePool], cosmosClient cosmosstorageutils.ChangeFeedClient, relistDuration time.Duration) cache.SharedIndexInformer {
	lw := informerutils.NewChangeFeedListWatcher[coreapi.NodePool, *coreapi.NodePool, cosmosstorageutils.GenericDocument[coreapi.NodePool]](
		[]azcorearm.ResourceType{coreapi.NodePoolResourceType},
		utilsclock.RealClock{},
		lister,
		cosmosClient,
		relistDuration,
		"resources",
	)

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw.ToListWatch(), InformerName: "NodePools"},
		&coreapi.NodePool{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: 1 * time.Hour, // this is only a default.  Shorter resyncs can be added when registering handlers.
			Indexers: cache.Indexers{
				corelisters.ByResourceGroup: resourceGroupIndexFunc,
				corelisters.ByCluster:       clusterResourceIDIndexFunc,
			},
			ObjectDescription: "NodePool",
		},
	)
}

// NewExternalAuthInformer creates an unstarted SharedIndexInformer for external auths
// with resource group and cluster indexes using the default relist duration.
func NewExternalAuthInformer(lister cosmosstorageutils.GlobalLister[coreapi.ExternalAuth], cosmosClient cosmosstorageutils.ChangeFeedClient) cache.SharedIndexInformer {
	return NewExternalAuthInformerWithRelistDuration(lister, cosmosClient, ExternalAuthRelistDuration)
}

// NewExternalAuthInformerWithRelistDuration creates an unstarted SharedIndexInformer for external auths
// with resource group and cluster indexes and a configurable relist duration.
func NewExternalAuthInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.ExternalAuth], cosmosClient cosmosstorageutils.ChangeFeedClient, relistDuration time.Duration) cache.SharedIndexInformer {
	lw := informerutils.NewChangeFeedListWatcher[coreapi.ExternalAuth, *coreapi.ExternalAuth, cosmosstorageutils.GenericDocument[coreapi.ExternalAuth]](
		[]azcorearm.ResourceType{coreapi.ExternalAuthResourceType},
		utilsclock.RealClock{},
		lister,
		cosmosClient,
		relistDuration,
		"resources",
	)

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw.ToListWatch(), InformerName: "ExternalAuths"},
		&coreapi.ExternalAuth{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: 1 * time.Hour, // this is only a default.  Shorter resyncs can be added when registering handlers.
			Indexers: cache.Indexers{
				corelisters.ByResourceGroup: resourceGroupIndexFunc,
				corelisters.ByCluster:       clusterResourceIDIndexFunc,
			},
			ObjectDescription: "ExternalAuth",
		},
	)
}

// NewServiceProviderClusterInformer creates an unstarted SharedIndexInformer for service provider clusters
// with a cluster index using the default relist duration.
func NewServiceProviderClusterInformer(lister cosmosstorageutils.GlobalLister[coreapi.ServiceProviderCluster], cosmosClient cosmosstorageutils.ChangeFeedClient) cache.SharedIndexInformer {
	return NewServiceProviderClusterInformerWithRelistDuration(lister, cosmosClient, ServiceProviderClusterRelistDuration)
}

// NewServiceProviderClusterInformerWithRelistDuration creates an unstarted SharedIndexInformer for service provider clusters
// with a cluster index and a configurable relist duration.
func NewServiceProviderClusterInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.ServiceProviderCluster], cosmosClient cosmosstorageutils.ChangeFeedClient, relistDuration time.Duration) cache.SharedIndexInformer {
	lw := informerutils.NewChangeFeedListWatcher[coreapi.ServiceProviderCluster, *coreapi.ServiceProviderCluster, cosmosstorageutils.GenericDocument[coreapi.ServiceProviderCluster]](
		[]azcorearm.ResourceType{coreapi.ServiceProviderClusterResourceType},
		utilsclock.RealClock{},
		lister,
		cosmosClient,
		relistDuration,
		"resources",
	)

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw.ToListWatch(), InformerName: "ServiceProviderClusters"},
		&coreapi.ServiceProviderCluster{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: 1 * time.Hour, // this is only a default.  Shorter resyncs can be added when registering handlers.
			Indexers: cache.Indexers{
				corelisters.ByCluster: clusterResourceIDIndexFunc,
			},
			ObjectDescription: "ServiceProviderCluster",
		},
	)
}

// NewManagementClusterContentInformer creates an unstarted SharedIndexInformer for management cluster contents
// with cluster and node pool indexes using the default relist duration.
func NewManagementClusterContentInformer(lister cosmosstorageutils.GlobalLister[coreapi.ManagementClusterContent]) cache.SharedIndexInformer {
	return NewManagementClusterContentInformerWithRelistDuration(lister, ManagementClusterContentRelistDuration)
}

// NewManagementClusterContentInformerWithRelistDuration creates an unstarted SharedIndexInformer for management cluster contents
// with cluster and node pool indexes and a configurable relist duration.
func NewManagementClusterContentInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.ManagementClusterContent], relistDuration time.Duration) cache.SharedIndexInformer {
	lw := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
			logger := utils.LoggerFromContext(ctx)
			logger.Info("listing management cluster contents")
			defer logger.Info("finished listing management cluster contents")

			iter, err := lister.List(ctx, nil)
			if err != nil {
				return nil, err
			}

			list := &coreapi.ManagementClusterContentList{}
			list.ResourceVersion = "0"
			for _, mcc := range iter.Items(ctx) {
				informerutils.LogCosmosListItem(ctx, "resources", mcc)
				list.Items = append(list.Items, *mcc)
			}
			if err := iter.GetError(); err != nil {
				return nil, err
			}

			return list, nil
		},
		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			return informerutils.NewExpiringWatcher(ctx, relistDuration), nil
		},
	}

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw, InformerName: "ManagementClusterContents"},
		&coreapi.ManagementClusterContent{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: 1 * time.Hour, // this is only a default.  Shorter resyncs can be added when registering handlers.
			Indexers: cache.Indexers{
				corelisters.ByCluster:  clusterResourceIDIndexFunc,
				corelisters.ByNodePool: nodePoolResourceIDIndexFunc,
			},
			ObjectDescription: "ManagementClusterContent",
		},
	)
}

// NewServiceProviderNodePoolInformer creates an unstarted SharedIndexInformer for service provider node pools
// with a node pool index using the default relist duration.
func NewServiceProviderNodePoolInformer(lister cosmosstorageutils.GlobalLister[coreapi.ServiceProviderNodePool], cosmosClient cosmosstorageutils.ChangeFeedClient) cache.SharedIndexInformer {
	return NewServiceProviderNodePoolInformerWithRelistDuration(lister, cosmosClient, ServiceProviderNodePoolRelistDuration)
}

// NewServiceProviderNodePoolInformerWithRelistDuration creates an unstarted SharedIndexInformer for service provider node pools
// with a node pool index and a configurable relist duration.
func NewServiceProviderNodePoolInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.ServiceProviderNodePool], cosmosClient cosmosstorageutils.ChangeFeedClient, relistDuration time.Duration) cache.SharedIndexInformer {
	lw := informerutils.NewChangeFeedListWatcher[coreapi.ServiceProviderNodePool, *coreapi.ServiceProviderNodePool, cosmosstorageutils.GenericDocument[coreapi.ServiceProviderNodePool]](
		[]azcorearm.ResourceType{coreapi.ServiceProviderNodePoolResourceType},
		utilsclock.RealClock{},
		lister,
		cosmosClient,
		relistDuration,
		"resources",
	)

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw.ToListWatch(), InformerName: "ServiceProviderNodePools"},
		&coreapi.ServiceProviderNodePool{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: 1 * time.Hour, // this is only a default.  Shorter resyncs can be added when registering handlers.
			Indexers: cache.Indexers{
				corelisters.ByNodePool: nodePoolResourceIDIndexFunc,
			},
			ObjectDescription: "ServiceProviderNodePool",
		},
	)
}

// NewServiceProviderExternalAuthInformer creates an unstarted SharedIndexInformer for service provider external auths
// with an external auth index using the default relist duration.
func NewServiceProviderExternalAuthInformer(lister cosmosstorageutils.GlobalLister[coreapi.ServiceProviderExternalAuth], cosmosClient cosmosstorageutils.ChangeFeedClient) cache.SharedIndexInformer {
	return NewServiceProviderExternalAuthInformerWithRelistDuration(lister, cosmosClient, ServiceProviderExternalAuthRelistDuration)
}

// NewServiceProviderExternalAuthInformerWithRelistDuration creates an unstarted SharedIndexInformer for service provider external auths
// with an external auth index and a configurable relist duration.
func NewServiceProviderExternalAuthInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.ServiceProviderExternalAuth], cosmosClient cosmosstorageutils.ChangeFeedClient, relistDuration time.Duration) cache.SharedIndexInformer {
	lw := informerutils.NewChangeFeedListWatcher[coreapi.ServiceProviderExternalAuth, *coreapi.ServiceProviderExternalAuth, cosmosstorageutils.GenericDocument[coreapi.ServiceProviderExternalAuth]](
		[]azcorearm.ResourceType{coreapi.ServiceProviderExternalAuthResourceType},
		utilsclock.RealClock{},
		lister,
		cosmosClient,
		relistDuration,
		"resources",
	)

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw.ToListWatch(), InformerName: "ServiceProviderExternalAuths"},
		&coreapi.ServiceProviderExternalAuth{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: 1 * time.Hour,
			Indexers: cache.Indexers{
				corelisters.ByExternalAuth: externalAuthResourceIDIndexFunc,
			},
			ObjectDescription: "ServiceProviderExternalAuth",
		},
	)
}

// NewSystemAdminCredentialRequestInformer creates an unstarted SharedIndexInformer for
// SystemAdminCredentialRequests with a cluster index using the default relist duration.
func NewSystemAdminCredentialRequestInformer(lister cosmosstorageutils.GlobalLister[coreapi.SystemAdminCredentialRequest], cosmosClient cosmosstorageutils.ChangeFeedClient) cache.SharedIndexInformer {
	return NewSystemAdminCredentialRequestInformerWithRelistDuration(lister, cosmosClient, SystemAdminCredentialRequestRelistDuration)
}

// NewSystemAdminCredentialRequestInformerWithRelistDuration creates an unstarted SharedIndexInformer
// for SystemAdminCredentialRequests with a cluster index and a configurable relist duration.
func NewSystemAdminCredentialRequestInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.SystemAdminCredentialRequest], cosmosClient cosmosstorageutils.ChangeFeedClient, relistDuration time.Duration) cache.SharedIndexInformer {
	lw := informerutils.NewChangeFeedListWatcher[coreapi.SystemAdminCredentialRequest, *coreapi.SystemAdminCredentialRequest, cosmosstorageutils.GenericDocument[coreapi.SystemAdminCredentialRequest]](
		[]azcorearm.ResourceType{coreapi.SystemAdminCredentialRequestResourceType},
		utilsclock.RealClock{},
		lister,
		cosmosClient,
		relistDuration,
		"resources",
	)

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw.ToListWatch(), InformerName: "SystemAdminCredentialRequests"},
		&coreapi.SystemAdminCredentialRequest{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: 1 * time.Hour, // this is only a default.  Shorter resyncs can be added when registering handlers.
			Indexers: cache.Indexers{
				corelisters.ByCluster: clusterResourceIDIndexFunc,
			},
			ObjectDescription: "SystemAdminCredentialRequest",
		},
	)
}

// NewSystemAdminCredentialRevocationInformer creates an unstarted SharedIndexInformer for
// SystemAdminCredentialRevocations with a cluster index using the default relist duration.
func NewSystemAdminCredentialRevocationInformer(lister cosmosstorageutils.GlobalLister[coreapi.SystemAdminCredentialRevocation], cosmosClient cosmosstorageutils.ChangeFeedClient) cache.SharedIndexInformer {
	return NewSystemAdminCredentialRevocationInformerWithRelistDuration(lister, cosmosClient, SystemAdminCredentialRevocationRelistDuration)
}

// NewSystemAdminCredentialRevocationInformerWithRelistDuration creates an unstarted SharedIndexInformer
// for SystemAdminCredentialRevocations with a cluster index and a configurable relist duration.
func NewSystemAdminCredentialRevocationInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.SystemAdminCredentialRevocation], cosmosClient cosmosstorageutils.ChangeFeedClient, relistDuration time.Duration) cache.SharedIndexInformer {
	lw := informerutils.NewChangeFeedListWatcher[coreapi.SystemAdminCredentialRevocation, *coreapi.SystemAdminCredentialRevocation, cosmosstorageutils.GenericDocument[coreapi.SystemAdminCredentialRevocation]](
		[]azcorearm.ResourceType{coreapi.SystemAdminCredentialRevocationResourceType},
		utilsclock.RealClock{},
		lister,
		cosmosClient,
		relistDuration,
		"resources",
	)

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw.ToListWatch(), InformerName: "SystemAdminCredentialRevocations"},
		&coreapi.SystemAdminCredentialRevocation{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: 1 * time.Hour, // this is only a default.  Shorter resyncs can be added when registering handlers.
			Indexers: cache.Indexers{
				corelisters.ByCluster: clusterResourceIDIndexFunc,
			},
			ObjectDescription: "SystemAdminCredentialRevocation",
		},
	)
}

// NewControllerInformer creates an unstarted SharedIndexInformer for controllers
// using the default relist duration.
func NewControllerInformer(lister cosmosstorageutils.GlobalLister[coreapi.Controller], cosmosClient cosmosstorageutils.ChangeFeedClient) cache.SharedIndexInformer {
	return NewControllerInformerWithRelistDuration(lister, cosmosClient, ControllerRelistDuration)
}

// NewControllerInformerWithRelistDuration creates an unstarted SharedIndexInformer for controllers
// with a configurable relist duration. Controllers live under three different
// ARM resource types (cluster-scoped, nodepool-scoped, externalauth-scoped) so
// the change feed filter accepts all three.
func NewControllerInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.Controller], cosmosClient cosmosstorageutils.ChangeFeedClient, relistDuration time.Duration) cache.SharedIndexInformer {
	lw := informerutils.NewChangeFeedListWatcher[coreapi.Controller, *coreapi.Controller, cosmosstorageutils.GenericDocument[coreapi.Controller]](
		[]azcorearm.ResourceType{
			coreapi.ClusterControllerResourceType,
			coreapi.NodePoolControllerResourceType,
			coreapi.ExternalAuthControllerResourceType,
			coreapi.SystemAdminCredentialRequestControllerResourceType,
			coreapi.SystemAdminCredentialRevocationControllerResourceType,
		},
		utilsclock.RealClock{},
		lister,
		cosmosClient,
		relistDuration,
		"resources",
	)

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw.ToListWatch(), InformerName: "Controllers"},
		&coreapi.Controller{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: 1 * time.Hour,
			Indexers: cache.Indexers{
				corelisters.ByResourceGroup: resourceGroupIndexFunc,
				corelisters.ByCluster:       clusterResourceIDIndexFunc,
				corelisters.ByNodePool:      nodePoolResourceIDIndexFunc,
				corelisters.ByExternalAuth:  externalAuthResourceIDIndexFunc,
			},
			ObjectDescription: "Controller",
		},
	)
}

// NewOperationInformer creates an unstarted SharedIndexInformer for all
// operations (including terminal) using the default relist duration. This is
// used by the metrics controller so that completed operations remain visible
// in Prometheus until the 7-day Cosmos TTL removes them.
func NewOperationInformer(lister cosmosstorageutils.GlobalLister[coreapi.Operation], cosmosClient cosmosstorageutils.ChangeFeedClient) cache.SharedIndexInformer {
	return NewOperationInformerWithRelistDuration(lister, cosmosClient, AllOperationsRelistDuration)
}

// NewOperationInformerWithRelistDuration creates an unstarted SharedIndexInformer
// for all operations (including terminal) with a configurable relist duration.
func NewOperationInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.Operation], cosmosClient cosmosstorageutils.ChangeFeedClient, relistDuration time.Duration) cache.SharedIndexInformer {
	lw := informerutils.NewChangeFeedListWatcher[coreapi.Operation, *coreapi.Operation, cosmosstorageutils.GenericDocument[coreapi.Operation]](
		[]azcorearm.ResourceType{coreapi.OperationStatusResourceType},
		utilsclock.RealClock{},
		lister,
		cosmosClient,
		relistDuration,
		"resources",
	)

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw.ToListWatch(), InformerName: "AllOperations"},
		&coreapi.Operation{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod:      1 * time.Hour,
			ObjectDescription: "Operation",
		},
	)
}

// NewActiveOperationInformer creates an unstarted SharedIndexInformer for
// active (non-terminal) operations with resource group and cluster indexes
// using the default relist duration.
func NewActiveOperationInformer(lister cosmosstorageutils.GlobalLister[coreapi.Operation], cosmosClient cosmosstorageutils.ChangeFeedClient) cache.SharedIndexInformer {
	return NewActiveOperationInformerWithRelistDuration(lister, cosmosClient, ActiveOperationsRelistDuration)
}

// NewActiveOperationInformerWithRelistDuration creates an unstarted SharedIndexInformer for
// active (non-terminal) operations with resource group and cluster indexes
// and a configurable relist duration.
func NewActiveOperationInformerWithRelistDuration(lister cosmosstorageutils.GlobalLister[coreapi.Operation], cosmosClient cosmosstorageutils.ChangeFeedClient, relistDuration time.Duration) cache.SharedIndexInformer {
	lw := informerutils.NewChangeFeedListWatcher[coreapi.Operation, *coreapi.Operation, cosmosstorageutils.GenericDocument[coreapi.Operation]](
		[]azcorearm.ResourceType{coreapi.OperationStatusResourceType},
		utilsclock.RealClock{},
		lister,
		cosmosClient,
		relistDuration,
		"resources",
	).WithShouldDeliverItemFn(func(obj *coreapi.Operation) bool {
		return !obj.Status.IsTerminal()
	})

	return cache.NewSharedIndexInformerWithOptions(
		&informerutils.ListWatchWithoutWatchListSemantics{ListWatch: lw.ToListWatch(), InformerName: "ActiveOperations"},
		&coreapi.Operation{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: 1 * time.Hour, // this is only a default.  Shorter resyncs can be added when registering handlers.
			Indexers: cache.Indexers{
				corelisters.ByResourceGroup: activeOperationResourceGroupIndexFunc,
				corelisters.ByCluster:       activeOperationClusterIndexFunc,
				corelisters.ByNodePool:      activeOperationNodePoolIndexFunc,
				corelisters.ByExternalAuth:  activeOperationExternalAuthIndexFunc,
			},
			ObjectDescription: "ActiveOperation",
		},
	)
}

func clusterSubscriptionIndexFunc(obj interface{}) ([]string, error) {
	cluster, ok := obj.(*coreapi.Cluster)
	if !ok {
		return nil, utils.TrackError(fmt.Errorf("unexpected type %T, expected *coreapi.Cluster", obj))
	}
	if cluster.GetResourceID() == nil {
		return nil, utils.TrackError(fmt.Errorf("obj is missing resourceID: %T %v", obj, obj))
	}
	return []string{strings.ToLower(cluster.GetResourceID().SubscriptionID)}, nil
}

func resourceGroupIndexFunc(obj interface{}) ([]string, error) {
	switch castObj := obj.(type) {
	case coreapi.CosmosMetadataAccessor:
		if castObj.GetResourceID() == nil {
			return nil, utils.TrackError(fmt.Errorf("obj is missing resourceID: %T %v", obj, obj))
		}
		return []string{coreapihelpers.ToResourceGroupResourceIDString(castObj.GetResourceID().SubscriptionID, castObj.GetResourceID().ResourceGroupName)}, nil
	case coreapi.CosmosPersistable:
		if castObj.GetCosmosData() == nil || castObj.GetCosmosData().ResourceID == nil {
			return nil, utils.TrackError(fmt.Errorf("obj is missing resourceID: %T %v", obj, obj))
		}
		return []string{coreapihelpers.ToResourceGroupResourceIDString(castObj.GetCosmosData().ResourceID.SubscriptionID, castObj.GetCosmosData().ResourceID.ResourceGroupName)}, nil
	default:
		return nil, utils.TrackError(fmt.Errorf("unexpected type %T, expected coreapi.CosmosMetadataAccessor or coreapi.CosmosPersistable", obj))
	}
}

// selfOrDirectParentResourceID returns the lowercased resource ID string of
// either resourceID itself (when its type matches) or its direct Parent (when
// the parent's type matches). It is non-recursive on purpose: indexing by
// "self-or-direct-parent" gives ListFor<Cluster|NodePool|ExternalAuth> the
// "direct child only" semantics we want, so e.g. a Controller hanging off a
// NodePool is indexed under that NodePool but NOT under the grandparent
// Cluster. If a future caller needs a deeper-ancestor lookup, add a separate
// helper for that case rather than reintroducing recursion here.
func selfOrDirectParentResourceID(resourceType azcorearm.ResourceType, resourceID *azcorearm.ResourceID) ([]string, error) {
	if resourceID == nil {
		return nil, nil
	}
	if metadataapi.ResourceTypeEqual(resourceID.ResourceType, resourceType) {
		return []string{strings.ToLower(resourceID.String())}, nil
	}
	if resourceID.Parent == nil {
		return nil, nil
	}
	if metadataapi.ResourceTypeEqual(resourceID.Parent.ResourceType, resourceType) {
		return []string{strings.ToLower(resourceID.Parent.String())}, nil
	}
	return nil, nil
}

func clusterResourceIDIndexFunc(obj interface{}) ([]string, error) {
	switch castObj := obj.(type) {
	case coreapi.CosmosMetadataAccessor:
		return clusterResourceIDFromResourceID(castObj.GetResourceID())
	case coreapi.CosmosPersistable:
		return clusterResourceIDFromResourceID(castObj.GetCosmosData().ResourceID)
	default:
		return nil, utils.TrackError(fmt.Errorf("unexpected type %T, expected coreapi.CosmosMetadataAccessor or coreapi.CosmosPersistable", obj))
	}
}

func clusterResourceIDFromResourceID(resourceID *azcorearm.ResourceID) ([]string, error) {
	return selfOrDirectParentResourceID(coreapi.ClusterResourceType, resourceID)
}

func externalAuthResourceIDIndexFunc(obj interface{}) ([]string, error) {
	switch castObj := obj.(type) {
	case coreapi.CosmosMetadataAccessor:
		return externalAuthResourceIDFromResourceID(castObj.GetResourceID())
	case coreapi.CosmosPersistable:
		return externalAuthResourceIDFromResourceID(castObj.GetCosmosData().ResourceID)
	default:
		return nil, utils.TrackError(fmt.Errorf("unexpected type %T, expected coreapi.CosmosMetadataAccessor or coreapi.CosmosPersistable", obj))
	}
}

func externalAuthResourceIDFromResourceID(resourceID *azcorearm.ResourceID) ([]string, error) {
	return selfOrDirectParentResourceID(coreapi.ExternalAuthResourceType, resourceID)
}

// activeOperationResourceGroupIndexFunc indexes operations by the resource group
// of their ExternalID.
func activeOperationResourceGroupIndexFunc(obj interface{}) ([]string, error) {
	op, ok := obj.(*coreapi.Operation)
	if !ok {
		return nil, fmt.Errorf("expected *coreapi.Operation, got %T", obj)
	}
	if op.ExternalID == nil {
		return nil, nil
	}

	return []string{coreapihelpers.ToResourceGroupResourceIDString(op.ExternalID.SubscriptionID, op.ExternalID.ResourceGroupName)}, nil
}

// activeOperationClusterIndexFunc indexes operations by their associated cluster
// resource ID, derived from ExternalID. If ExternalID is a cluster resource ID,
// it is used directly. If it is a child resource (nodepool, externalauth), the
// parent cluster resource ID is used.
func activeOperationClusterIndexFunc(obj interface{}) ([]string, error) {
	op, ok := obj.(*coreapi.Operation)
	if !ok {
		return nil, fmt.Errorf("expected *coreapi.Operation, got %T", obj)
	}

	return clusterResourceIDFromResourceID(op.ExternalID)
}

// activeOperationNodePoolIndexFunc indexes operations by their associated node pool
// resource ID, derived from ExternalID. If ExternalID is a node pool resource ID,
// it is used directly. If it is a descendant of a node pool, the parent node pool
// resource ID is used.
func activeOperationNodePoolIndexFunc(obj interface{}) ([]string, error) {
	op, ok := obj.(*coreapi.Operation)
	if !ok {
		return nil, fmt.Errorf("expected *coreapi.Operation, got %T", obj)
	}

	return nodePoolResourceIDFromResourceID(op.ExternalID)
}

// activeOperationExternalAuthIndexFunc indexes operations by their associated
// external auth resource ID, derived from ExternalID. If ExternalID is an external
// auth resource ID, it is used directly. If it is a descendant of an external auth,
// the parent external auth resource ID is used.
func activeOperationExternalAuthIndexFunc(obj interface{}) ([]string, error) {
	op, ok := obj.(*coreapi.Operation)
	if !ok {
		return nil, fmt.Errorf("expected *coreapi.Operation, got %T", obj)
	}

	return externalAuthResourceIDFromResourceID(op.ExternalID)
}

// nodePoolResourceIDIndexFunc indexes objects by the node pool resource ID of their nearest
// nodePool ancestor in the ARM path (Cosmos metadata resource ID).
func nodePoolResourceIDIndexFunc(obj interface{}) ([]string, error) {
	switch castObj := obj.(type) {
	case coreapi.CosmosMetadataAccessor:
		return nodePoolResourceIDFromResourceID(castObj.GetResourceID())
	case coreapi.CosmosPersistable:
		return nodePoolResourceIDFromResourceID(castObj.GetCosmosData().ResourceID)
	default:
		return nil, utils.TrackError(fmt.Errorf("unexpected type %T, expected coreapi.CosmosMetadataAccessor or coreapi.CosmosPersistable", obj))
	}
}

func nodePoolResourceIDFromResourceID(resourceID *azcorearm.ResourceID) ([]string, error) {
	return selfOrDirectParentResourceID(coreapi.NodePoolResourceType, resourceID)
}

// billingRecordSubscriptionIndexFunc indexes billing records by their subscription ID.
func billingRecordSubscriptionIndexFunc(obj interface{}) ([]string, error) {
	record, ok := obj.(*billingapi.BillingRecord)
	if !ok {
		return nil, utils.TrackError(fmt.Errorf("unexpected type %T, expected *billingapi.BillingRecord", obj))
	}
	if record.ResourceID == nil || record.ResourceID.SubscriptionID == "" {
		return nil, nil
	}
	return []string{strings.ToLower(record.ResourceID.SubscriptionID)}, nil
}
