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

package kubeappliercosmosstorage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosclient"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosratelimit"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/utils"
)

// ManagementClusterLister is the narrow lister shape KubeApplierDBClients depends
// on to resolve a management-cluster resourceID into its Cosmos container name and
// partition-key value. The listers package's full ManagementClusterLister satisfies
// it; declaring the slimmer interface here keeps the import direction clean
// (database can stay below database/listers in the import graph).
type ManagementClusterLister interface {
	List(ctx context.Context) ([]*fleetapi.ManagementCluster, error)
}

// NewDBBackedManagementClusterLister adapts a fleetcosmosstorage.FleetDBClient's cross-partition
// ManagementClusters global lister into the slim ManagementClusterLister
// interface. Each List() call hits Cosmos directly — no informer caching —
// which is fine for low-cadence callers like the orphan-cleanup controller
// (60-minute jitter). Backend startup that doesn't yet have informers wired
// can use this without taking on the informer lifecycle.
func NewDBBackedManagementClusterLister(fleetClient fleetcosmosstorage.FleetDBClient) ManagementClusterLister {
	return &dbBackedManagementClusterLister{fleetClient: fleetClient}
}

type dbBackedManagementClusterLister struct {
	fleetClient fleetcosmosstorage.FleetDBClient
}

func (l *dbBackedManagementClusterLister) List(ctx context.Context) ([]*fleetapi.ManagementCluster, error) {
	iter, err := l.fleetClient.GlobalListers().ManagementClusters().List(ctx, nil)
	if err != nil {
		return nil, err
	}
	var out []*fleetapi.ManagementCluster
	for _, mc := range iter.Items(ctx) {
		out = append(out, mc)
	}
	if err := iter.GetError(); err != nil {
		return nil, err
	}
	return out, nil
}

// KubeApplierDBClient is the database surface for a single management cluster's
// kube-applier container. In the per-management-cluster container model, every
// container holds exactly one management cluster's *Desire documents, so callers
// never need to pass a management-cluster name into a method on this interface.
// Callers that span multiple management clusters (the backend) hold a
// KubeApplierDBClients (plural) and obtain a per-MC client via For().
type KubeApplierDBClient interface {
	cosmosstorageutils.ChangeFeedClient

	// ApplyDesiresForCluster returns a CRUD scoped to a cluster parent.
	ApplyDesiresForCluster(subscriptionID, resourceGroupName, clusterName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error)
	// ApplyDesiresForNodePool returns a CRUD scoped to a nodepool parent.
	ApplyDesiresForNodePool(subscriptionID, resourceGroupName, clusterName, nodePoolName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error)
	// ApplyDesiresForExternalAuth returns a CRUD scoped to an external auth parent.
	ApplyDesiresForExternalAuth(subscriptionID, resourceGroupName, clusterName, externalAuthName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error)
	// ApplyDesiresForSystemAdminCredentialRequest returns a CRUD scoped to a SystemAdminCredentialRequest parent.
	ApplyDesiresForSystemAdminCredentialRequest(subscriptionID, resourceGroupName, clusterName, credentialRequestName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error)
	// ApplyDesiresForSystemAdminCredentialRevocation returns a CRUD scoped to a SystemAdminCredentialRevocation parent.
	ApplyDesiresForSystemAdminCredentialRevocation(subscriptionID, resourceGroupName, clusterName, revocationName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error)
	// ReadDesiresForCluster returns a CRUD scoped to a cluster parent.
	ReadDesiresForCluster(subscriptionID, resourceGroupName, clusterName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error)
	// ReadDesiresForNodePool returns a CRUD scoped to a nodepool parent.
	ReadDesiresForNodePool(subscriptionID, resourceGroupName, clusterName, nodePoolName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error)
	// ReadDesiresForExternalAuth returns a CRUD scoped to an external auth parent.
	ReadDesiresForExternalAuth(subscriptionID, resourceGroupName, clusterName, externalAuthName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error)
	// ReadDesiresForSystemAdminCredentialRequest returns a CRUD scoped to a SystemAdminCredentialRequest parent.
	ReadDesiresForSystemAdminCredentialRequest(subscriptionID, resourceGroupName, clusterName, credentialRequestName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error)
	// ReadDesiresForSystemAdminCredentialRevocation returns a CRUD scoped to a SystemAdminCredentialRevocation parent.
	ReadDesiresForSystemAdminCredentialRevocation(subscriptionID, resourceGroupName, clusterName, revocationName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error)
	// ApplyDesiresForManagementCluster returns a CRUD scoped to a management cluster parent.
	ApplyDesiresForManagementCluster(stampIdentifier string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error)
	// ReadDesiresForManagementCluster returns a CRUD scoped to a management cluster parent.
	ReadDesiresForManagementCluster(stampIdentifier string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error)

	// ApplyDesiresFor returns an ApplyDesire CRUD scoped to the given parent.
	ApplyDesiresFor(parent DesireScope) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error)
	// ReadDesiresFor returns a ReadDesire CRUD scoped to the given parent.
	ReadDesiresFor(parent DesireScope) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error)

	// Listers lists every *Desire of each kind in this container — i.e. across the
	// one management cluster's worth of data. Replaces the old GlobalListers /
	// PartitionListers split, which existed only because all management clusters
	// previously shared one container.
	Listers() KubeApplierListers

	// UntypedCRUD walks this container by resourceID prefix, returning
	// cosmosstorageutils.TypedDocument rows for cross-cutting cleanup. Deletion goes through
	// DeleteByCosmosID using the partitionKey from the listed row.
	UntypedCRUD(parentResourceID azcorearm.ResourceID) (cosmosstorageutils.UntypedResourceCRUD, error)
}

// KubeApplierListers exposes per-container listers for each *Desire kind. The
// underlying container holds one management cluster's documents, so a List call
// returns every desire of that kind for that management cluster.
type KubeApplierListers interface {
	ApplyDesires() cosmosstorageutils.GlobalLister[kubeapplierapi.ApplyDesire]
	ReadDesires() cosmosstorageutils.GlobalLister[kubeapplierapi.ReadDesire]
}

// KubeApplierApplyDesireCRUD is the narrow per-type peer interface that the
// apply_desire controller takes as its database dependency. The controllers key
// off a parent resource ID, so the single parent-agnostic accessor is all they
// call; the enumerated per-level accessors live on KubeApplierDBClient for the
// field-driven callers. KubeApplierDBClient satisfies this; tests can also
// provide a one-method fake.
type KubeApplierApplyDesireCRUD interface {
	ApplyDesiresFor(parent DesireScope) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error)
}

// KubeApplierReadDesireCRUD is the ReadDesire peer of KubeApplierApplyDesireCRUD.
type KubeApplierReadDesireCRUD interface {
	ReadDesiresFor(parent DesireScope) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error)
}

// kubeApplierCosmosDBClient implements KubeApplierDBClient against a Cosmos
// container that holds one management cluster's data. managementClusterResourceID
// identifies the management cluster whose data lives in this container; its
// lowercased string form is the partition key used for every write/query
// against the container, and documents must carry a matching Spec.ManagementCluster.
type kubeApplierCosmosDBClient struct {
	kubeApplier                 *azcosmos.ContainerClient
	managementClusterResourceID *azcorearm.ResourceID
}

var _ KubeApplierDBClient = &kubeApplierCosmosDBClient{}

// NewKubeApplierDBClient creates a client for one management cluster's container
// with its own Cosmos pipeline bound to bucket.
func NewKubeApplierDBClient(url, databaseName, containerName string, managementClusterResourceID *azcorearm.ResourceID, options cosmosclient.Options, bucket *cosmosratelimit.TokenBucket) (KubeApplierDBClient, error) {
	database, err := cosmosclient.NewCosmosDatabaseClient(url, databaseName, options, bucket)
	if err != nil {
		return nil, err
	}
	container, err := database.NewContainer(containerName)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	return &kubeApplierCosmosDBClient{kubeApplier: container, managementClusterResourceID: managementClusterResourceID}, nil
}

func (c *kubeApplierCosmosDBClient) ApplyDesiresForCluster(subscriptionID, resourceGroupName, clusterName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error) {
	parent, err := ClusterScope(subscriptionID, resourceGroupName, clusterName)
	if err != nil {
		return nil, err
	}
	return c.ApplyDesiresFor(parent)
}

func (c *kubeApplierCosmosDBClient) ApplyDesiresForNodePool(subscriptionID, resourceGroupName, clusterName, nodePoolName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error) {
	parent, err := NodePoolScope(subscriptionID, resourceGroupName, clusterName, nodePoolName)
	if err != nil {
		return nil, err
	}
	return c.ApplyDesiresFor(parent)
}

func (c *kubeApplierCosmosDBClient) ApplyDesiresForExternalAuth(subscriptionID, resourceGroupName, clusterName, externalAuthName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error) {
	parent, err := ExternalAuthScope(subscriptionID, resourceGroupName, clusterName, externalAuthName)
	if err != nil {
		return nil, err
	}
	return c.ApplyDesiresFor(parent)
}

func (c *kubeApplierCosmosDBClient) ApplyDesiresForSystemAdminCredentialRequest(subscriptionID, resourceGroupName, clusterName, credentialRequestName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error) {
	parent, err := CredentialRequestScope(subscriptionID, resourceGroupName, clusterName, credentialRequestName)
	if err != nil {
		return nil, err
	}
	return c.ApplyDesiresFor(parent)
}

func (c *kubeApplierCosmosDBClient) ApplyDesiresForSystemAdminCredentialRevocation(subscriptionID, resourceGroupName, clusterName, revocationName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error) {
	parent, err := CredentialRevocationScope(subscriptionID, resourceGroupName, clusterName, revocationName)
	if err != nil {
		return nil, err
	}
	return c.ApplyDesiresFor(parent)
}

func (c *kubeApplierCosmosDBClient) ReadDesiresForCluster(subscriptionID, resourceGroupName, clusterName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error) {
	parent, err := ClusterScope(subscriptionID, resourceGroupName, clusterName)
	if err != nil {
		return nil, err
	}
	return c.ReadDesiresFor(parent)
}

func (c *kubeApplierCosmosDBClient) ReadDesiresForNodePool(subscriptionID, resourceGroupName, clusterName, nodePoolName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error) {
	parent, err := NodePoolScope(subscriptionID, resourceGroupName, clusterName, nodePoolName)
	if err != nil {
		return nil, err
	}
	return c.ReadDesiresFor(parent)
}

func (c *kubeApplierCosmosDBClient) ReadDesiresForExternalAuth(subscriptionID, resourceGroupName, clusterName, externalAuthName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error) {
	parent, err := ExternalAuthScope(subscriptionID, resourceGroupName, clusterName, externalAuthName)
	if err != nil {
		return nil, err
	}
	return c.ReadDesiresFor(parent)
}

func (c *kubeApplierCosmosDBClient) ReadDesiresForSystemAdminCredentialRequest(subscriptionID, resourceGroupName, clusterName, credentialRequestName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error) {
	parent, err := CredentialRequestScope(subscriptionID, resourceGroupName, clusterName, credentialRequestName)
	if err != nil {
		return nil, err
	}
	return c.ReadDesiresFor(parent)
}

func (c *kubeApplierCosmosDBClient) ReadDesiresForSystemAdminCredentialRevocation(subscriptionID, resourceGroupName, clusterName, revocationName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error) {
	parent, err := CredentialRevocationScope(subscriptionID, resourceGroupName, clusterName, revocationName)
	if err != nil {
		return nil, err
	}
	return c.ReadDesiresFor(parent)
}

func (c *kubeApplierCosmosDBClient) ApplyDesiresForManagementCluster(stampIdentifier string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error) {
	parent, err := ManagementClusterScope(stampIdentifier)
	if err != nil {
		return nil, err
	}
	return c.ApplyDesiresFor(parent)
}

func (c *kubeApplierCosmosDBClient) ReadDesiresForManagementCluster(stampIdentifier string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error) {
	parent, err := ManagementClusterScope(stampIdentifier)
	if err != nil {
		return nil, err
	}
	return c.ReadDesiresFor(parent)
}

// ApplyDesiresFor returns an ApplyDesire CRUD scoped to the given parent.
func (c *kubeApplierCosmosDBClient) ApplyDesiresFor(parent DesireScope) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error) {
	if parent.resourceID == nil {
		return nil, errors.New("desire scope is not initialized")
	}
	return cosmosstorageutils.NewCosmosResourceCRUDWithStrategies[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire, cosmosstorageutils.GenericDocument[kubeapplierapi.ApplyDesire]](
		c.kubeApplier, parent.resourceID, kubeapplierapi.ApplyDesireResourceTypeForParent(parent.resourceID),
		cosmosstorageutils.KubeApplierPartitionKeyDeriver{ManagementClusterResourceID: c.managementClusterResourceID}, parent.ResourceIDBuilder(),
	), nil
}

// ReadDesiresFor returns a ReadDesire CRUD scoped to the given parent.
func (c *kubeApplierCosmosDBClient) ReadDesiresFor(parent DesireScope) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire], error) {
	if parent.resourceID == nil {
		return nil, errors.New("desire scope is not initialized")
	}
	return cosmosstorageutils.NewCosmosResourceCRUDWithStrategies[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire, cosmosstorageutils.GenericDocument[kubeapplierapi.ReadDesire]](
		c.kubeApplier, parent.resourceID, kubeapplierapi.ReadDesireResourceTypeForParent(parent.resourceID),
		cosmosstorageutils.KubeApplierPartitionKeyDeriver{ManagementClusterResourceID: c.managementClusterResourceID}, parent.ResourceIDBuilder(),
	), nil
}

func (c *kubeApplierCosmosDBClient) Listers() KubeApplierListers {
	return &cosmosKubeApplierListers{
		kubeApplier: c.kubeApplier,
	}
}

func (c *kubeApplierCosmosDBClient) UntypedCRUD(parentResourceID azcorearm.ResourceID) (cosmosstorageutils.UntypedResourceCRUD, error) {
	return cosmosstorageutils.NewUntypedCRUDWithPartitionKey(c.kubeApplier, parentResourceID, cosmosstorageutils.KubeApplierPartitionKeyDeriver{ManagementClusterResourceID: c.managementClusterResourceID}), nil
}

func (c *kubeApplierCosmosDBClient) ReadChangeFeed(ctx context.Context, options *azcosmos.ChangeFeedOptions) (azcosmos.ChangeFeedResponse, error) {
	return c.kubeApplier.ReadChangeFeed(ctx, options)
}

func (c *kubeApplierCosmosDBClient) ReadFeedRanges(ctx context.Context, options *azcosmos.FeedRangesOptions) ([]azcosmos.FeedRange, error) {
	resourcesFeedRanges, err := c.kubeApplier.ReadFeedRanges(ctx, options)
	if err != nil {
		return nil, utils.TrackError(err)
	}

	return resourcesFeedRanges, nil
}

// cosmosKubeApplierListers implements KubeApplierListers against a single per-MC
// Cosmos container. Queries go cross-partition (empty partition key) — each
// container holds exactly one management cluster's data on a single partition,
// so cross-partition reads the same single partition without us having to plumb
// the partition string through.
type cosmosKubeApplierListers struct {
	kubeApplier *azcosmos.ContainerClient
}

var _ KubeApplierListers = &cosmosKubeApplierListers{}

func (g *cosmosKubeApplierListers) ApplyDesires() cosmosstorageutils.GlobalLister[kubeapplierapi.ApplyDesire] {
	return &cosmosstorageutils.CosmosGlobalLister[kubeapplierapi.ApplyDesire, cosmosstorageutils.GenericDocument[kubeapplierapi.ApplyDesire]]{
		ContainerClient: g.kubeApplier,
		ResourceTypes: []azcorearm.ResourceType{
			kubeapplierapi.ClusterScopedApplyDesireResourceType,
			kubeapplierapi.NodePoolScopedApplyDesireResourceType,
			kubeapplierapi.ExternalAuthScopedApplyDesireResourceType,
			kubeapplierapi.SystemAdminCredentialRequestScopedApplyDesireResourceType,
			kubeapplierapi.SystemAdminCredentialRevocationScopedApplyDesireResourceType,
			kubeapplierapi.ManagementClusterScopedApplyDesireResourceType,
		},
	}
}

func (g *cosmosKubeApplierListers) ReadDesires() cosmosstorageutils.GlobalLister[kubeapplierapi.ReadDesire] {
	return &cosmosstorageutils.CosmosGlobalLister[kubeapplierapi.ReadDesire, cosmosstorageutils.GenericDocument[kubeapplierapi.ReadDesire]]{
		ContainerClient: g.kubeApplier,
		ResourceTypes: []azcorearm.ResourceType{
			kubeapplierapi.ClusterScopedReadDesireResourceType,
			kubeapplierapi.NodePoolScopedReadDesireResourceType,
			kubeapplierapi.ExternalAuthScopedReadDesireResourceType,
			kubeapplierapi.SystemAdminCredentialRequestScopedReadDesireResourceType,
			kubeapplierapi.SystemAdminCredentialRevocationScopedReadDesireResourceType,
			kubeapplierapi.ManagementClusterScopedReadDesireResourceType,
		},
	}
}

// KubeApplierDBClients is a thread-safe registry of KubeApplierDBClient keyed by
// management-cluster resourceID. Each entry corresponds to one Cosmos container,
// resolved at lookup time from the configured ManagementClusterLister. Per-MC
// clients are constructed lazily on first For() access and cached.
type KubeApplierDBClients interface {
	// For returns the client for the given management cluster, constructing it
	// on demand. It walks the configured ManagementClusterLister to find the
	// management cluster whose ResourceID matches; the container name comes
	// from the management cluster's Status.KubeApplierCosmosContainerName.
	// Returns nil, nil for a nil ID or no matching management cluster.
	// Lookup and construction failures return an error.
	For(ctx context.Context, managementClusterResourceID *azcorearm.ResourceID) (KubeApplierDBClient, error)
}

// kubeApplierDBClients is the cosmos-backed implementation of KubeApplierDBClients.
type kubeApplierDBClients struct {
	url                string
	databaseName       string
	options            cosmosclient.Options
	bucketForContainer func(string, int32) (*cosmosratelimit.TokenBucket, error)

	// The lister resolves uncached clients; successful clients are process-lifetime snapshots.
	mcLister ManagementClusterLister

	mu      sync.Mutex
	clients map[string]KubeApplierDBClient // key = lowercased(rid.String())
}

var _ KubeApplierDBClients = &kubeApplierDBClients{}

// NewKubeApplierDBClients constructs a thread-safe registry whose contents are
// resolved against the provided ManagementClusterLister. Each ManagementCluster's
// Status.KubeApplierCosmosContainerName names the Cosmos container; the
// management cluster ResourceID is used as the per-container partition key.
// Per-MC KubeApplierDBClient instances are built lazily and
// cached on first access via For(). bucketForContainer must retain the same
// budget for repeated lookups of a container, and may assign independent budgets
// to different containers. The actual container client requires a TokenBucket.
func NewKubeApplierDBClients(url, databaseName string, options cosmosclient.Options, bucketForContainer func(string, int32) (*cosmosratelimit.TokenBucket, error), mcLister ManagementClusterLister) KubeApplierDBClients {
	if bucketForContainer == nil {
		panic("kube-applier storage clients require a token bucket provider")
	}
	return &kubeApplierDBClients{
		url: url, databaseName: databaseName, options: options, bucketForContainer: bucketForContainer,
		mcLister: mcLister,
		clients:  map[string]KubeApplierDBClient{},
	}
}

func (c *kubeApplierDBClients) For(ctx context.Context, managementClusterResourceID *azcorearm.ResourceID) (KubeApplierDBClient, error) {
	if managementClusterResourceID == nil {
		return nil, nil
	}
	key := strings.ToLower(managementClusterResourceID.String())

	c.mu.Lock()
	defer c.mu.Unlock()

	if existing, ok := c.clients[key]; ok {
		return existing, nil
	}

	logger := utils.LoggerFromContext(ctx).WithValues(
		"managementClusterResourceID", managementClusterResourceID.String())

	mc, err := c.findManagementClusterLocked(ctx, managementClusterResourceID)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to resolve management cluster %q: %w", managementClusterResourceID, err))
	}
	if mc == nil {
		// Lister hasn't observed this management cluster yet (e.g. fleet
		// informer lag). Transient; the caller retriggers.
		logger.V(1).Info("no management cluster found for resourceID; cannot build kube-applier client")
		return nil, nil
	}
	containerName := mc.Status.KubeApplierCosmosContainerName
	if len(containerName) == 0 {
		// The MC document exists but is missing its container name. This is not
		// expected in steady state and silently prevents every per-cluster
		// ReadDesire from being written (see ARO-27510); surface it loudly.
		err := fmt.Errorf("management cluster %q KubeApplierCosmosContainerName is empty", managementClusterResourceID)
		logger.Error(err, "kube-applier client cannot be built and per-cluster ReadDesires will not be written")
		return nil, utils.TrackError(err)
	}
	bucket, err := c.bucketForContainer(containerName, mc.Status.KubeApplierCosmosContainerMaxScale)
	if err != nil {
		logger.Error(err, "failed to resolve kube-applier Cosmos RU budget", "containerName", containerName)
		return nil, utils.TrackError(fmt.Errorf("failed to resolve Cosmos RU budget for management cluster %q container %q: %w", managementClusterResourceID, containerName, err))
	}
	client, err := NewKubeApplierDBClient(c.url, c.databaseName, containerName, managementClusterResourceID, c.options, bucket)
	if err != nil {
		logger.Error(err, "failed to construct kube-applier DB client; treating as unavailable", "containerName", containerName)
		return nil, utils.TrackError(fmt.Errorf("failed to construct kube-applier client for management cluster %q container %q: %w", managementClusterResourceID, containerName, err))
	}
	c.clients[key] = client
	return client, nil
}

// findManagementClusterLocked walks the lister looking for the management cluster
// whose ResourceID matches the caller's. Linear iteration is intentional: the
// fleet is small (low hundreds of MCs at the worst case) and walking the list
// keeps us tolerant of any resourceID-format mismatch between the caller's input
// and the canonical form from the lister.
func (c *kubeApplierDBClients) findManagementClusterLocked(ctx context.Context, rid *azcorearm.ResourceID) (*fleetapi.ManagementCluster, error) {
	mcs, err := c.mcLister.List(ctx)
	if err != nil {
		return nil, err
	}
	target := strings.ToLower(rid.String())
	for _, mc := range mcs {
		if mc.ResourceID == nil {
			continue
		}
		if strings.ToLower(mc.ResourceID.String()) == target {
			return mc, nil
		}
	}
	return nil, nil
}
