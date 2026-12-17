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

package clusterresources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	ocmv1 "open-cluster-management.io/api/work/v1"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilsclock "k8s.io/utils/clock"
	"k8s.io/utils/lru"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	arohcpv1alpha1 "github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1"
	"github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/restmapper"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	ClusterResourcesControllerName = "ClusterResources"

	// Fetches may make synchronous upstream calls; round 5x the observed
	// p99.9 of 3500ms up to 20s.
	clusterResourcesFetchTimeout = 20 * time.Second

	// resourcesCacheTTL is how long a non-empty GetClusterResources response is
	// reused. Cluster Service writes these manifests at provision and on node
	// pool or cluster updates, so a few seconds of staleness is acceptable.
	// SyncOnce itself is not gated: ApplyDesire cleanup still runs on every pass.
	resourcesCacheTTL = 10 * time.Second

	// resourcesCacheCapacity bounds memory for cached manifests. Evicting an
	// entry only causes another GET.
	resourcesCacheCapacity = 10000

	// defaultKubeClientQPS pins the cluster-autoscaler --kube-client-qps flag
	// Under heavy scaling load, the current hypershift default limits of 5 QPS can cause client-side throttling
	// that extends autoscaler evaluation cycles beyond the health-check threshold and stalls autoscaling.
	// Update this value deliberately when adopting a new hypershift default.
	// As part of this change, the defaultKubeClientQPS value was also updated to 200. https://github.com/openshift/hypershift/pull/10006
	defaultKubeClientQPS int64 = 200

	// defaultKubeClientBurst pins the cluster-autoscaler --kube-client-burst flag
	// Under heavy scaling load, the current hypershift default limits of 10 burst can cause client-side throttling
	// that extends autoscaler evaluation cycles beyond the health-check threshold and stalls autoscaling.
	// Update this value deliberately when adopting a new hypershift default.
	// As part of this change, the defaultKubeClientBurst value was also updated to 300. https://github.com/openshift/hypershift/pull/10006
	defaultKubeClientBurst int64 = 300
)

// cachedClusterResources is one successful GetClusterResources response.
// resources is shared with later syncs and must not be mutated.
type cachedClusterResources struct {
	fetchedAt time.Time
	resources *arohcpv1alpha1.ClusterResources
}

// clusterResourcesController polls the Cluster Service SDK endpoint for cluster resources information
type clusterResourcesController struct {
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	nodePoolLister               corelisters.NodePoolLister
	clustersServiceClient        ocm.ClusterServiceClientSpec
	kubeApplierDBClients         kubeappliercosmosstorage.KubeApplierDBClients
	applyDesireLister            kubeapplierlisters.ApplyDesireLister
	readDesireLister             kubeapplierlisters.ReadDesireLister

	resourcesCache *lru.Cache
	clock          utilsclock.PassiveClock
}

var _ controllerutils.ClusterSyncer = (*clusterResourcesController)(nil)

func NewClusterResourcesController(
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
	clustersServiceClient ocm.ClusterServiceClientSpec,
) controllerutils.Controller {
	_, clusterLister := informers.Clusters()
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	_, nodePoolLister := informers.NodePools()
	_, applyDesireLister := kubeApplierInformers.ApplyDesires()
	_, readDesireLister := kubeApplierInformers.ReadDesires()

	syncer := &clusterResourcesController{
		clusterLister:                clusterLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		nodePoolLister:               nodePoolLister,
		clustersServiceClient:        clustersServiceClient,
		kubeApplierDBClients:         kubeApplierDBClients,
		applyDesireLister:            applyDesireLister,
		readDesireLister:             readDesireLister,
		resourcesCache:               lru.New(resourcesCacheCapacity),
		clock:                        utilsclock.RealClock{},
	}

	controller := controllerutils.NewClusterWatchingController(
		ClusterResourcesControllerName,
		resourcesDBClient,
		informers,
		nil,
		30*time.Second, // Poll every 30 seconds.
		syncer,
	)
	// Cleanup must include every remaining child, including legacy desire names.
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddInterestingResource(coreapi.NodePoolResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.ClusterScopedApplyDesireResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.NodePoolScopedApplyDesireResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.ClusterScopedReadDesireResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.NodePoolScopedReadDesireResourceType, "*")
	nodePoolInformer, _ := informers.NodePools()
	// Desire changes are observed on the primary-resource resync for now:
	// live reconciliation fetches the full Cluster Service resource set, so
	// subscribing to high-frequency desire status updates would amplify calls.
	if err := controller.QueueForChildInformers(0, nodePoolInformer); err != nil {
		panic(err)
	}

	return controller
}

// NeedsWork reports whether the controller has work to do for the given cluster.
// It requires the cluster to be placed on a management cluster. Beyond that:
// - Clusters being deleted need ApplyDesire cleanup
// - Clusters with a ClusterServiceID need resource syncing
func (c *clusterResourcesController) NeedsWork(cluster *coreapi.Cluster, managementCluster *azcorearm.ResourceID) bool {
	if managementCluster == nil {
		return false
	}

	if cluster.ServiceProviderProperties.DeletionTimestamp != nil {
		return true
	}

	if cluster.ServiceProviderProperties.ClusterServiceID == nil {
		return false
	}

	return true
}

// SyncOnce polls the cluster resources endpoint and updates any relevant state.
// When the cluster is being deleted, it cleans up all ApplyDesires it owns
// instead of polling for resources.
func (c *clusterResourcesController) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	cluster, err := c.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cluster from cache: %w", err))
	}

	spc, err := c.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ServiceProviderCluster from cache: %w", err))
	}
	managementCluster := spc.Status.ManagementClusterResourceID

	if !c.NeedsWork(cluster, managementCluster) {
		return nil
	}

	if cluster.ServiceProviderProperties.DeletionTimestamp != nil {
		return c.deleteAllOwnedApplyDesires(ctx, key, managementCluster)
	}

	clusterServiceID := *cluster.ServiceProviderProperties.ClusterServiceID

	if err := c.fetchAndProcessClusterResources(ctx, key, managementCluster, clusterServiceID, spc); err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cluster resources: %w", err))
	}

	return nil
}

// fetchAndProcessClusterResources calls the Cluster Service SDK to get cluster resources information
// and processes the resources. A cached response is reused for resourcesCacheTTL; processing still runs.
func (c *clusterResourcesController) fetchAndProcessClusterResources(ctx context.Context,
	key controllerutils.HCPClusterKey, managementCluster *azcorearm.ResourceID, clusterServiceID metadataapi.InternalID, spc *coreapi.ServiceProviderCluster) error {
	resources, err := c.getClusterResources(ctx, clusterServiceID)
	if err != nil {
		return utils.TrackError(err)
	}

	if resources != nil {
		if err := c.processClusterResources(ctx, key, managementCluster, resources, clusterServiceID.ID(), spc); err != nil {
			return utils.TrackError(fmt.Errorf("failed to process cluster resources: %w", err))
		}
	}

	return nil
}

// getClusterResources returns the Cluster Service resource set, reusing a
// successful response until resourcesCacheTTL has elapsed. Errors are not
// cached, so the next sync calls Cluster Service again.
func (c *clusterResourcesController) getClusterResources(ctx context.Context, id metadataapi.InternalID) (*arohcpv1alpha1.ClusterResources, error) {
	if entry, ok := c.resourcesCache.Get(id.String()); ok {
		cached := entry.(cachedClusterResources)
		if c.clock.Since(cached.fetchedAt) < resourcesCacheTTL {
			return cached.resources, nil
		}
	}

	csCtx, cancel := context.WithTimeout(ctx, clusterResourcesFetchTimeout)
	defer cancel()

	resources, err := c.clustersServiceClient.GetClusterResources(csCtx, id)
	if err != nil {
		return resources, err
	}
	c.resourcesCache.Add(id.String(), cachedClusterResources{
		fetchedAt: c.clock.Now(),
		resources: resources,
	})
	return resources, nil
}

// processClusterResources converts each resource to ApplyDesire documents
func (c *clusterResourcesController) processClusterResources(ctx context.Context, key controllerutils.HCPClusterKey,
	managementCluster *azcorearm.ResourceID, resources *arohcpv1alpha1.ClusterResources, clusterServiceID string, spc *coreapi.ServiceProviderCluster) error {
	logger := utils.LoggerFromContext(ctx)

	kubeApplierDBClient, err := c.kubeApplierDBClients.For(ctx, managementCluster)
	if err != nil {
		return err
	}
	if kubeApplierDBClient == nil {
		return nil
	}
	applyDesireCRUD, err := kubeApplierDBClient.ApplyDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get kube-applier CRUD: %w", err))
	}

	tags := map[string]string{
		kubeapplierapi.TagControllerName: ClusterResourcesControllerName,
	}

	resourceMap := resources.Resources()
	desiredResourceIDs := make(map[string]bool, len(resourceMap))
	var errs []error
	for resourceKey, resourceValue := range resourceMap {
		var unstructuredObj unstructured.Unstructured
		if err := json.Unmarshal([]byte(resourceValue), &unstructuredObj); err != nil {
			errs = append(errs, utils.TrackError(fmt.Errorf("failed to unmarshal resource %s: %w", resourceKey, err)))
			continue
		}

		gvr, err := restmapper.ResourceFor(unstructuredObj.GroupVersionKind())
		if err != nil {
			errs = append(errs, utils.TrackError(fmt.Errorf("failed to resolve resource %s: %w", resourceKey, err)))
			continue
		}

		classified, err := classifyClusterResource(&unstructuredObj)
		if err != nil {
			errs = append(errs, utils.TrackError(err))
			continue
		}

		// The dedicated certificate controller owns these desires, including
		// adoption of existing ClusterResources documents.
		if managedByKubeAPIServerServingCertificate(classified.desireName) {
			continue
		}

		// The external-auth controllers apply these. Stale cluster-scoped
		// documents are removed by deleteStaleApplyDesires without deleting
		// the Kubernetes objects.
		if managedByExternalAuthK8sResources(classified.desireName) {
			continue
		}

		// HyperShift now manages the ingress certificate directly, so stop writing ACM-path ingress certificate wiring desires; stale owned desires are removed by deleteStaleApplyDesires.
		if legacyACMBasedIngressCertificateWiringDesireName(classified.desireName) {
			continue
		}

		target := kubeapplierapi.ResourceReference{
			Group:     gvr.Group,
			Version:   gvr.Version,
			Resource:  gvr.Resource,
			Name:      unstructuredObj.GetName(),
			Namespace: unstructuredObj.GetNamespace(),
		}

		var desire *kubeapplierapi.ApplyDesire
		var crud cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire]

		switch {
		case len(classified.nodePoolName) != 0:
			np, npErr := c.nodePoolLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, classified.nodePoolName)
			if npErr != nil && !cosmosstorageutils.IsNotFoundError(npErr) {
				errs = append(errs, utils.TrackError(fmt.Errorf("failed to get nodepool %s: %w", classified.nodePoolName, npErr)))
				// Cluster Service still wants this NodePool. The lookup failed,
				// so we cannot produce a correct ApplyDesire yet. Mark it as
				// desired so deleteStaleApplyDesires does not reap the existing
				// ApplyDesire, but skip the update.
				desiredResourceIDs[kubeapplierapihelpers.ToNodePoolScopedApplyDesireResourceIDString(
					key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, classified.nodePoolName, classified.desireName,
				)] = true
				continue
			}
			// A missing or deleting NodePool is left out of desiredResourceIDs so
			// deleteStaleApplyDesires reaps it. This is the single-node-pool path
			// only; when the whole cluster is deleting, SyncOnce never gets here
			// and nodePoolRemovalStep does the same job from the teardown chain.
			//
			// While Cluster Service still owns the NodePool it is also still
			// reporting it here, and its ManifestWork keeps the CR materialized
			// through the work-agent, so the CR can be re-applied a couple of times
			// after kube-applier deletes it. That churn is bounded: it stops once
			// Cluster Service removes the ManifestWork, and it cannot stall the
			// delete pipeline, because NodePoolClusterServiceDeleteDispatch issues
			// the Cluster Service delete without waiting on these desires. The churn
			// disappears entirely once the backend owns NodePool deletion directly.
			//  TODO: remove this comment once ACM and Maestro are removed.
			if np == nil || np.ServiceProviderProperties.DeletionTimestamp != nil {
				continue
			}

			// Cluster Service still wants this NodePool. A later failure means we
			// cannot produce a correct ApplyDesire yet. Mark it as desired so
			// deleteStaleApplyDesires does not reap the existing ApplyDesire,
			// but skip the update.
			desiredResourceIDs[kubeapplierapihelpers.ToNodePoolScopedApplyDesireResourceIDString(
				key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, classified.nodePoolName, classified.desireName,
			)] = true

			crud, err = kubeApplierDBClient.ApplyDesiresForNodePool(
				key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, classified.nodePoolName,
			)
			if err != nil {
				errs = append(errs, utils.TrackError(fmt.Errorf("failed to get node pool kube-applier CRUD for %s: %w", classified.nodePoolName, err)))
				continue
			}

			desire, err = buildNodePoolResourceApplyDesire(
				key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName,
				classified.nodePoolName, classified.desireName,
				managementCluster, target, &unstructuredObj, tags,
			)
		default:
			// Cluster Service still wants this resource. A later failure means we
			// cannot produce a correct ApplyDesire yet. Mark it as desired so
			// deleteStaleApplyDesires does not reap the existing ApplyDesire,
			// but skip the update.
			desiredResourceIDs[kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(
				key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, classified.desireName,
			)] = true
			crud = applyDesireCRUD

			if classified.desireName == DesireNameBoundServiceAccountSigningKeySecretSync {
				// A failed rewrite leaves rotation as broken as it already is.
				// Apply the Cluster Service manifest unmodified. Skipping the
				// ApplyDesire would let kube-applier delete the SecretSync, and
				// the signing key Secret would be garbage collected with it.
				if err := ensureBoundServiceAccountSigningKeySecretSync(&unstructuredObj); err != nil {
					logger.Error(err, "failed to correct bound SA signing key SecretSync targetKey, applying Cluster Service manifest unmodified",
						"resource", resourceKey)
				}
			}

			// Ensure backend-managed settings on HostedCluster before creating ApplyDesire.
			if classified.desireName == DesireNameHostedCluster {
				if err := ensureHostedClusterAnnotations(&unstructuredObj); err != nil {
					errs = append(errs, utils.TrackError(fmt.Errorf("failed to reconcile HostedCluster annotations for %s: %w", resourceKey, err)))
					continue
				}
				if err := unstructured.SetNestedField(unstructuredObj.Object, controllerutils.ServiceProviderDefaultIngressWildcardServingCertName,
					"spec", "operatorConfiguration", "ingressOperator", "defaultCertificate", "name"); err != nil {
					errs = append(errs, utils.TrackError(fmt.Errorf("failed to set HostedCluster ingress certificate: %w", err)))
					continue
				}
				if err := ensureHostedClusterAutoscaling(&unstructuredObj); err != nil {
					errs = append(errs, utils.TrackError(fmt.Errorf("failed to set HostedCluster autoscaling for %s: %w", resourceKey, err)))
					continue
				}
				ready, err := c.overlayDesiredHostedClusterVersion(ctx, &unstructuredObj, spc)
				if err != nil {
					errs = append(errs, utils.TrackError(fmt.Errorf("failed to overlay desired HostedCluster version for %s: %w", resourceKey, err)))
					continue
				}
				if !ready {
					logger.Info("HostedCluster not ready for overlay because of missing ServiceProviderCluster DesiredHostedCluster prerequisites, skipping HostedCluster ApplyDesire createOrUpdate")
					continue
				}
				ready, err = overlayDesiredHostedClusterAuthentication(ctx, &unstructuredObj, spc)
				if err != nil {
					errs = append(errs, utils.TrackError(fmt.Errorf("failed to overlay desired HostedCluster external auth for %s: %w", resourceKey, err)))
					continue
				}
				if !ready {
					logger.Info("HostedCluster not ready for overlay because of missing ServiceProviderCluster DesiredHostedCluster authentication, skipping HostedCluster ApplyDesire createOrUpdate")
					continue
				}
				// JSON encoding of an unset username prefix is null. The overlay
				// rewrites oidcProviders, and a Clusters Service manifest that is
				// left in place still carries the same null, so strip it once here.
				if err := removeNullUsernamePrefixes(&unstructuredObj); err != nil {
					errs = append(errs, utils.TrackError(fmt.Errorf("failed to normalize HostedCluster authentication for %s: %w", resourceKey, err)))
					continue
				}
			}

			desire, err = buildClusterResourceApplyDesire(
				key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName,
				classified.desireName, managementCluster, target, &unstructuredObj, tags,
			)
		}

		if err != nil {
			errs = append(errs, err)
			continue
		}

		desiredResourceIDs[strings.ToLower(desire.ResourceID.String())] = true

		if err := kubeapplierhelpers.EnsureApplyDesire(ctx, crud, c.applyDesireLister, desire); err != nil {
			errs = append(errs, err)
			continue
		}

		// Ensure ReadDesire exists for resources that go through
		// ensureMatchingApplyDesiresRemoved during deletion, so operators can
		// observe their state and debug deletion issues (e.g., stuck finalizers).
		if shouldCreateReadDesireFor(classified.desireName) {
			var readDesire *kubeapplierapi.ReadDesire
			var readErr error
			var readCRUD cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire]

			if len(classified.nodePoolName) != 0 {
				readCRUD, readErr = kubeApplierDBClient.ReadDesiresForNodePool(
					key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, classified.nodePoolName,
				)
				if readErr != nil {
					errs = append(errs, utils.TrackError(fmt.Errorf("failed to get node pool ReadDesire CRUD for %s: %w", classified.nodePoolName, readErr)))
					continue
				}

				readDesire, readErr = buildNodePoolResourceReadDesire(
					key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName,
					classified.nodePoolName, classified.desireName,
					managementCluster, target, tags,
				)
			} else {
				readCRUD, readErr = kubeApplierDBClient.ReadDesiresForCluster(
					key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName,
				)
				if readErr != nil {
					errs = append(errs, utils.TrackError(fmt.Errorf("failed to get cluster ReadDesire CRUD: %w", readErr)))
					continue
				}

				readDesire, readErr = buildClusterResourceReadDesire(
					key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName,
					classified.desireName, managementCluster, target, tags,
				)
			}

			if readErr != nil {
				errs = append(errs, readErr)
				continue
			}

			if err := kubeapplierhelpers.EnsureReadDesire(ctx, readCRUD, c.readDesireLister, readDesire); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if err := c.deleteStaleApplyDesires(ctx, key, managementCluster, desiredResourceIDs); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

// overlayDesiredHostedClusterVersion unconditionally overlays the HostedCluster
// version fields from SPC.Spec.DesiredHostedCluster. It returns ready=false
// when DesiredHostedCluster has not yet been populated or when it's been populated but
// the expected release image is not set. This is because we shouldn't apply whatever CS tells us until we can
// apply the overlay correctly, for which we require the release image to be set.
func (c *clusterResourcesController) overlayDesiredHostedClusterVersion(ctx context.Context, hostedCluster *unstructured.Unstructured, spc *coreapi.ServiceProviderCluster) (bool, error) {
	logger := utils.LoggerFromContext(ctx)
	desiredHostedCluster := spc.Spec.DesiredHostedCluster
	if desiredHostedCluster == nil {
		logger.Info("ServiceProviderCluster DesiredHostedCluster is nil, skipping HostedCluster overlay")
		return false, nil
	}
	if len(desiredHostedCluster.Spec.Release.Image) == 0 {
		logger.Info("ServiceProviderCluster DesiredHostedCluster release image is empty, skipping HostedCluster overlay")
		return false, nil
	}

	if spc.Spec.ControlPlaneVersion.DesiredVersion == nil {
		logger.Info("ServiceProviderCluster DesiredVersion is nil, skipping HostedCluster overlay")
		return false, nil
	}

	if err := unstructured.SetNestedField(hostedCluster.Object, desiredHostedCluster.Spec.Release.Image, "spec", "release", "image"); err != nil {
		return false, utils.TrackError(fmt.Errorf("setting spec.release.image: %w", err))
	}
	// Older desired releases have no stored channel. Keep the base manifest's
	// channel until the release writer supplies one. Nightly has no channel.
	if len(desiredHostedCluster.Spec.Channel) > 0 {
		if err := unstructured.SetNestedField(hostedCluster.Object, desiredHostedCluster.Spec.Channel, "spec", "channel"); err != nil {
			return false, utils.TrackError(fmt.Errorf("setting spec.channel: %w", err))
		}
	}

	annotations := hostedCluster.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}

	if desiredHostedCluster.Spec.ControlPlaneRelease != nil && len(desiredHostedCluster.Spec.ControlPlaneRelease.Image) != 0 {
		if err := unstructured.SetNestedField(hostedCluster.Object, desiredHostedCluster.Spec.ControlPlaneRelease.Image, "spec", "controlPlaneRelease", "image"); err != nil {
			return false, utils.TrackError(fmt.Errorf("setting spec.controlPlaneRelease.image: %w", err))
		}
		annotations[v1beta1.ForceUpgradeToAnnotation] = desiredHostedCluster.Spec.ControlPlaneRelease.Image
	} else {
		unstructured.RemoveNestedField(hostedCluster.Object, "spec", "controlPlaneRelease")
		annotations[v1beta1.ForceUpgradeToAnnotation] = desiredHostedCluster.Spec.Release.Image
	}

	hostedCluster.SetAnnotations(annotations)
	return true, nil
}

// overlayDesiredHostedClusterAuthentication copies OIDC providers from
// ServiceProviderCluster.Spec.DesiredHostedCluster onto the HostedCluster manifest.
// It returns ready=false when authentication has not yet been written. This is
// because we shouldn't apply whatever Clusters Service tells us until we can
// apply the overlay correctly, for which we require the desired authentication spec.
func overlayDesiredHostedClusterAuthentication(ctx context.Context, hostedCluster *unstructured.Unstructured, spc *coreapi.ServiceProviderCluster) (bool, error) {
	logger := utils.LoggerFromContext(ctx)
	desiredHostedCluster := spc.Spec.DesiredHostedCluster
	if desiredHostedCluster == nil || desiredHostedCluster.Spec.Configuration == nil || desiredHostedCluster.Spec.Configuration.Authentication == nil {
		logger.Info("ServiceProviderCluster DesiredHostedCluster authentication is nil, skipping HostedCluster overlay")
		return false, nil
	}
	raw, err := json.Marshal(desiredHostedCluster.Spec.Configuration.Authentication.OIDCProviders)
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("marshal desired OIDC providers: %w", err))
	}
	var encoded []any
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return false, utils.TrackError(fmt.Errorf("unmarshal desired OIDC providers: %w", err))
	}
	if encoded == nil {
		encoded = []any{}
	}
	if err := unstructured.SetNestedSlice(hostedCluster.Object, encoded, "spec", "configuration", "authentication", "oidcProviders"); err != nil {
		return false, utils.TrackError(fmt.Errorf("set HostedCluster OIDC providers: %w", err))
	}
	return true, nil
}

// ensureHostedClusterAnnotations sets backend-managed annotations on a HostedCluster.
// This allows the backend to manage annotations that are not set by Clusters Service.
func ensureHostedClusterAnnotations(hostedCluster *unstructured.Unstructured) error {
	annotations := hostedCluster.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}

	// Set the hypershift machine health check node startup timeout to 10m which controls
	// how long the machine health check will wait before auto-repairing an unhealthy node.
	// https://github.com/openshift/hypershift/blob/main/api/hypershift/v1beta1/hostedcluster_types.go#L368-L371
	annotations[v1beta1.MachineHealthCheckNodeStartupTimeoutAnnotation] = "10m"

	hostedCluster.SetAnnotations(annotations)
	return nil
}

// ensureHostedClusterAutoscaling pins spec.autoscaling.kubeClientQPS and
// spec.autoscaling.kubeClientBurst to fleet-wide defaults on the
// HostedCluster manifest. This ensures the autoscaler rate-limit flags
// are explicitly set and not subject to future Hypershift default changes.
func ensureHostedClusterAutoscaling(hostedCluster *unstructured.Unstructured) error {
	if err := unstructured.SetNestedField(hostedCluster.Object, defaultKubeClientQPS, "spec", "autoscaling", "kubeClientQPS"); err != nil {
		return fmt.Errorf("setting spec.autoscaling.kubeClientQPS: %w", err)
	}
	if err := unstructured.SetNestedField(hostedCluster.Object, defaultKubeClientBurst, "spec", "autoscaling", "kubeClientBurst"); err != nil {
		return fmt.Errorf("setting spec.autoscaling.kubeClientBurst: %w", err)
	}
	return nil
}

// legacyBoundSAOldPublicKeyTargetKey is the SecretSync targetKey Cluster Service
// writes for the previous service account public key.
const legacyBoundSAOldPublicKeyTargetKey = "old-public-key"

// ensureBoundServiceAccountSigningKeySecretSync rewrites the bound service account
// signing key SecretSync so the previous public key lands under the data key
// HyperShift reads. Cluster Service writes "old-public-key"; HyperShift reads
// v1beta1.ServiceAccountOldPublicKeySecretKey and treats it as optional, so the
// mismatch fails silently and every token signed with the previous key is rejected
// once the kube-apiserver rolls. See ARO-31251.
//
// Cluster Service persists each cluster's resource set at provisioning time, so a
// CS-side fix reaches only newly provisioned clusters. This rewrite is a no-op on an
// already-correct manifest.
//
// TODO(ARO-31251): remove once Cluster Service is fixed AND no cluster carrying the
// legacy targetKey remains.
func ensureBoundServiceAccountSigningKeySecretSync(secretSync *unstructured.Unstructured) error {
	data, found, err := unstructured.NestedSlice(secretSync.Object, "spec", "secretObject", "data")
	if err != nil {
		return fmt.Errorf("reading spec.secretObject.data: %w", err)
	}
	if !found {
		return nil
	}

	changed := false
	for _, entry := range data {
		entryMap, ok := entry.(map[string]interface{})
		if !ok {
			return fmt.Errorf("spec.secretObject.data entry is not an object")
		}
		if targetKey, ok := entryMap["targetKey"].(string); ok && targetKey == legacyBoundSAOldPublicKeyTargetKey {
			entryMap["targetKey"] = v1beta1.ServiceAccountOldPublicKeySecretKey
			changed = true
		}
	}
	if !changed {
		return nil
	}

	if err := unstructured.SetNestedSlice(secretSync.Object, data, "spec", "secretObject", "data"); err != nil {
		return fmt.Errorf("setting spec.secretObject.data: %w", err)
	}
	return nil
}

// removeNullUsernamePrefixes drops null prefix values emitted when HyperShift's
// UsernameClaimMapping is marshaled with a nil Prefix pointer. The HostedCluster
// schema requires prefix to be unset unless prefixPolicy is Prefix.
func removeNullUsernamePrefixes(hostedCluster *unstructured.Unstructured) error {
	providers, found, err := unstructured.NestedSlice(hostedCluster.Object,
		"spec", "configuration", "authentication", "oidcProviders")
	if err != nil || !found {
		return err
	}

	changed := false
	for _, provider := range providers {
		providerMap, ok := provider.(map[string]interface{})
		if !ok {
			return fmt.Errorf("OIDC provider is not an object")
		}
		username, found, err := unstructured.NestedMap(providerMap, "claimMappings", "username")
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		if prefix, exists := username["prefix"]; exists && prefix == nil {
			delete(username, "prefix")
			if err := unstructured.SetNestedMap(providerMap, username, "claimMappings", "username"); err != nil {
				return err
			}
			changed = true
		}
	}

	if changed {
		return unstructured.SetNestedSlice(hostedCluster.Object, providers,
			"spec", "configuration", "authentication", "oidcProviders")
	}
	return nil
}

type classifiedResource struct {
	desireName   string
	nodePoolName string
}

// classifyClusterResource maps a kube object from the Cluster Service
// GetClusterResources response to an intent-based desire name. Every
// recognized resource gets a stable, human-readable name; unrecognized
// resources return an error so new resource types surface immediately
// instead of getting an opaque auto-derived name.
//
// Recognized resources (group / kind → desireName):
//
//	hypershift.openshift.io    HostedCluster          → HostedCluster
//	hypershift.openshift.io    NodePool               → NodePool                 (nodePoolName set, scoped under nodepool)
//	core/v1                    Namespace              → HostedClusterNamespace | ControlPlaneNamespace
//	core/v1                    ConfigMap              → DefaultIngressConfigMap | ExternalAuthCAConfigMap (handed off)
//	core/v1                    Secret                 → OCPPullSecret | ExternalAuthClientSecret (handed off)
//	multitenancy.acn.azure.com PodNetwork             → PodNetwork
//	multitenancy.acn.azure.com PodNetworkInstance      → PodNetworkInstance
//	secret-sync.x-k8s.io      SecretSync             → {BoundServiceAccountSigningKey,DefaultIngressWildcardCert,KubeAPIServerServingCert}SecretSync
//	secrets-store.csi.x-k8s.io SecretProviderClass    → {BoundServiceAccountSigningKey,DefaultIngressWildcardCert,KubeAPIServerServingCert}SecretProviderClass
func classifyClusterResource(obj *unstructured.Unstructured) (classifiedResource, error) {
	gvk := obj.GroupVersionKind()
	name := obj.GetName()

	switch gvk.Kind {
	case "HostedCluster":
		return classifiedResource{desireName: DesireNameHostedCluster}, nil

	case "NodePool":
		// HyperShift names kube NodePool CRs as "<spec.clusterName>-<armName>".
		// Strip the prefix to recover the ARM nodepool name used in Cosmos.
		clusterName, _, _ := unstructured.NestedString(obj.Object, "spec", "clusterName")
		armName := strings.TrimPrefix(name, clusterName+"-")
		return classifiedResource{desireName: DesireNameNodePool, nodePoolName: armName}, nil

	case "Namespace":
		// CS returns two Namespaces: the HostedCluster namespace
		// (e.g. "ocm-arohcppers-2sdm6b8jke9sm3h8ukc8mbaahngnre5c") and the
		// ControlPlane namespace
		// (e.g. "ocm-arohcppers-2sdm6b8jke9sm3h8ukc8mbaahngnre5c-j7h3t4w0u1t3b4b").
		// The ControlPlane namespace carries the "hypershift.openshift.io/cluster" label.
		if _, ok := obj.GetLabels()["hypershift.openshift.io/cluster"]; ok {
			return classifiedResource{desireName: DesireNameControlPlaneNamespace}, nil
		}
		return classifiedResource{desireName: DesireNameHostedClusterNamespace}, nil

	case "ManagedCluster":
		return classifiedResource{desireName: DesireNameManagedCluster}, nil

	case "ConfigMap":
		if obj.GetLabels()["api.openshift.com/type"] == "ext-auth" {
			return classifiedResource{desireName: DesireNameExternalAuthCAConfigMap}, nil
		}
		return classifiedResource{desireName: DesireNameDefaultIngressConfigMap}, nil

	case "Secret":
		if obj.GetLabels()["api.openshift.com/type"] == "ext-auth" {
			return classifiedResource{desireName: DesireNameExternalAuthClientSecret}, nil
		}
		return classifiedResource{desireName: DesireNameOCPPullSecret}, nil

	case "PodNetwork":
		return classifiedResource{desireName: DesireNamePodNetwork}, nil

	case "PodNetworkInstance":
		return classifiedResource{desireName: DesireNamePodNetworkInstance}, nil

	case "SecretSync":
		switch {
		case strings.Contains(name, "signing-key"):
			return classifiedResource{desireName: DesireNameBoundServiceAccountSigningKeySecretSync}, nil
		case strings.Contains(name, "default-ingress"):
			return classifiedResource{desireName: DesireNameDefaultIngressWildcardCertSecretSync}, nil
		case strings.Contains(name, "kube-apiserver"):
			return classifiedResource{desireName: DesireNameKubeAPIServerServingCertSecretSync}, nil
		}

	case "SecretProviderClass":
		switch {
		case strings.Contains(name, "signing-key"):
			return classifiedResource{desireName: DesireNameBoundServiceAccountSigningKeySecretProviderClass}, nil
		case strings.Contains(name, "default-ingress"):
			return classifiedResource{desireName: DesireNameDefaultIngressWildcardCertSecretProviderClass}, nil
		case strings.Contains(name, "kube-apiserver"):
			return classifiedResource{desireName: DesireNameKubeAPIServerServingCertSecretProviderClass}, nil
		}
	}

	return classifiedResource{}, fmt.Errorf(
		"unrecognized cluster resource: group=%q version=%q kind=%q namespace=%q name=%q",
		gvk.Group, gvk.Version, gvk.Kind, obj.GetNamespace(), name,
	)
}

func buildClusterResourceApplyDesire(
	subscriptionID, resourceGroupName, clusterName, desireName string,
	managementCluster *azcorearm.ResourceID,
	target kubeapplierapi.ResourceReference,
	obj *unstructured.Unstructured,
	tags map[string]string,
) (*kubeapplierapi.ApplyDesire, error) {
	resourceIDStr := kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(
		subscriptionID, resourceGroupName, clusterName, desireName,
	)
	resourceID, err := azcorearm.ParseResourceID(resourceIDStr)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to parse ApplyDesire resource ID %q: %w", resourceIDStr, err))
	}

	rawJSON, err := json.Marshal(obj)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to marshal kube object: %w", err))
	}

	return &kubeapplierapi.ApplyDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(managementCluster.String()),
		},
		Spec: kubeapplierapi.ApplyDesireSpec{
			ManagementCluster: managementCluster,
			Type:              kubeapplierapi.ApplyDesireTypeServerSideApply,
			TargetItem:        target,
			ServerSideApply: &kubeapplierapi.ServerSideApplyConfig{
				KubeContent: &runtime.RawExtension{Raw: rawJSON},
				// Use "fieldManager": "work-agent" to avoid conflicting declarations due to
				// the eventual consistency nature of the ResourcesController.
				// This way fields that are not claimed will automatically be garbage collected.
				//  TODO: remove this once ACM and Maestro are removed.
				FieldManager: ptr.To(ocmv1.DefaultFieldManager),
			},
		},
		Tags: tags,
	}, nil
}

func buildNodePoolResourceApplyDesire(
	subscriptionID, resourceGroupName, clusterName, nodePoolName, desireName string,
	managementCluster *azcorearm.ResourceID,
	target kubeapplierapi.ResourceReference,
	obj *unstructured.Unstructured,
	tags map[string]string,
) (*kubeapplierapi.ApplyDesire, error) {
	resourceIDStr := kubeapplierapihelpers.ToNodePoolScopedApplyDesireResourceIDString(
		subscriptionID, resourceGroupName, clusterName, nodePoolName, desireName,
	)
	resourceID, err := azcorearm.ParseResourceID(resourceIDStr)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to parse ApplyDesire resource ID %q: %w", resourceIDStr, err))
	}

	rawJSON, err := json.Marshal(obj)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to marshal kube object: %w", err))
	}

	return &kubeapplierapi.ApplyDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(managementCluster.String()),
		},
		Spec: kubeapplierapi.ApplyDesireSpec{
			ManagementCluster: managementCluster,
			Type:              kubeapplierapi.ApplyDesireTypeServerSideApply,
			TargetItem:        target,
			ServerSideApply: &kubeapplierapi.ServerSideApplyConfig{
				KubeContent: &runtime.RawExtension{Raw: rawJSON},
				// Use "fieldManager": "work-agent" to avoid conflicting declarations due to
				// the eventual consistency nature of the ResourcesController.
				// This way fields that are not claimed will automatically be garbage collected.
				//  TODO: remove this once ACM and Maestro are removed.
				FieldManager: ptr.To(ocmv1.DefaultFieldManager),
			},
		},
		Tags: tags,
	}, nil
}

func buildClusterResourceReadDesire(
	subscriptionID, resourceGroupName, clusterName, desireName string,
	managementCluster *azcorearm.ResourceID,
	target kubeapplierapi.ResourceReference,
	tags map[string]string,
) (*kubeapplierapi.ReadDesire, error) {
	resourceIDStr := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
		subscriptionID, resourceGroupName, clusterName, desireName,
	)
	resourceID, err := azcorearm.ParseResourceID(resourceIDStr)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to parse ReadDesire resource ID %q: %w", resourceIDStr, err))
	}

	return &kubeapplierapi.ReadDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(managementCluster.String()),
		},
		Spec: kubeapplierapi.ReadDesireSpec{
			ManagementCluster: managementCluster,
			TargetItem:        target,
		},
		Tags: tags,
	}, nil
}

func buildNodePoolResourceReadDesire(
	subscriptionID, resourceGroupName, clusterName, nodePoolName, desireName string,
	managementCluster *azcorearm.ResourceID,
	target kubeapplierapi.ResourceReference,
	tags map[string]string,
) (*kubeapplierapi.ReadDesire, error) {
	resourceIDStr := kubeapplierapihelpers.ToNodePoolScopedReadDesireResourceIDString(
		subscriptionID, resourceGroupName, clusterName, nodePoolName, desireName,
	)
	resourceID, err := azcorearm.ParseResourceID(resourceIDStr)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to parse ReadDesire resource ID %q: %w", resourceIDStr, err))
	}

	return &kubeapplierapi.ReadDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(managementCluster.String()),
		},
		Spec: kubeapplierapi.ReadDesireSpec{
			ManagementCluster: managementCluster,
			TargetItem:        target,
		},
		Tags: tags,
	}, nil
}

// shouldCreateReadDesireFor determines if a ReadDesire should be created for a
// given desire name. ReadDesires are created for resources that go through
// ensureMatchingApplyDesiresRemoved during deletion, so operators can observe
// their state (e.g., stuck finalizers) and debug deletion issues.
// HostedCluster and NodePool ReadDesires are already created
// by CreateClusterScopedReadDesiresController and CreateNodePoolScopedReadDesiresController
// respectively, so we only create ReadDesires for resources that don't have
// dedicated controllers.
func shouldCreateReadDesireFor(DesireName string) bool {
	lowerName := strings.ToLower(DesireName)
	switch lowerName {
	case strings.ToLower(DesireNamePodNetworkInstance),
		strings.ToLower(DesireNamePodNetwork),
		strings.ToLower(DesireNameHostedClusterNamespace),
		strings.ToLower(DesireNameControlPlaneNamespace),
		strings.ToLower(DesireNameManagedCluster):
		return true
	default:
		return false
	}
}

func (c *clusterResourcesController) deleteStaleApplyDesires(
	ctx context.Context,
	key controllerutils.HCPClusterKey,
	managementCluster *azcorearm.ResourceID,
	currentDesiredResourceIDs map[string]bool,
) error {
	logger := utils.LoggerFromContext(ctx)

	existing, err := c.applyDesireLister.ListForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("list ApplyDesires for stale cleanup: %w", err))
	}

	kubeApplierDBClient, err := c.kubeApplierDBClients.For(ctx, managementCluster)
	if err != nil {
		return err
	}
	if kubeApplierDBClient == nil {
		return nil
	}

	for _, desire := range existing {
		if managedByKubeAPIServerServingCertificate(desire.ResourceID.Name) {
			continue
		}
		if desire.Tags == nil ||
			desire.Tags[kubeapplierapi.TagControllerName] != ClusterResourcesControllerName {
			continue
		}
		if currentDesiredResourceIDs[strings.ToLower(desire.ResourceID.String())] {
			continue
		}

		scope, err := kubeappliercosmosstorage.ParseDesireScope(desire.ResourceID.Parent)
		if err != nil {
			return utils.TrackError(fmt.Errorf("parse scope for ApplyDesire %s: %w", desire.ResourceID.Name, err))
		}

		applyDesireCRUD, err := kubeApplierDBClient.ApplyDesiresFor(scope)
		if err != nil {
			return utils.TrackError(fmt.Errorf("get CRUD for ApplyDesire %s: %w", desire.ResourceID.Name, err))
		}

		// The dedicated external-auth controllers create these objects under the
		// external-auth scope. Purge the leftover cluster-scoped document instead
		// of setting Type=Delete, which would remove the object the new desire owns.
		if managedByExternalAuthK8sResources(desire.ResourceID.Name) {
			if err := kubeapplierhelpers.PurgeApplyDesire(ctx, desire.ResourceID.Name, applyDesireCRUD); err != nil {
				return utils.TrackError(err)
			}
			logger.Info("purged stale cluster-scoped ApplyDesire", "desireName", desire.ResourceID.Name)
			continue
		}

		removed, err := kubeapplierhelpers.EnsureApplyDesireRemoved(ctx, desire.ResourceID.Name, applyDesireCRUD)
		if err != nil {
			return err
		}
		if removed {
			logger.Info("purged stale ApplyDesire", "desireName", desire.ResourceID.Name)

			// Also delete the corresponding ReadDesire. ReadDesires created by this
			// controller outlive their ApplyDesire when deleteStaleApplyDesires removes
			// a resource no longer returned by Cluster Service. Without this cleanup, the
			// orphaned ReadDesire would be preserved by the ownership gate during cluster
			// deletion and never get cleaned up.
			readDesireCRUD, readErr := kubeApplierDBClient.ReadDesiresFor(scope)
			if readErr != nil {
				return utils.TrackError(fmt.Errorf("get ReadDesire CRUD for stale cleanup of %s: %w", desire.ResourceID.Name, readErr))
			}
			if delErr := readDesireCRUD.Delete(ctx, desire.ResourceID.Name); delErr != nil &&
				!cosmosstorageutils.IsNotFoundError(delErr) {
				return utils.TrackError(
					fmt.Errorf("delete stale ReadDesire %s: %w", desire.ResourceID.Name, delErr))
			}
			logger.Info("purged stale ReadDesire", "desireName", desire.ResourceID.Name)
		} else {
			logger.Info("stale ApplyDesire pending deletion", "desireName", desire.ResourceID.Name)
		}
	}

	return nil
}

func legacyACMBasedIngressCertificateWiringDesireName(desireName string) bool {
	return strings.EqualFold(desireName, DesireNameManagedCluster) ||
		strings.EqualFold(desireName, DesireNameDefaultIngressConfigMap) ||
		strings.EqualFold(desireName, DesireNameDefaultIngressWildcardCertSecretSync) ||
		strings.EqualFold(desireName, DesireNameDefaultIngressWildcardCertSecretProviderClass)
}
