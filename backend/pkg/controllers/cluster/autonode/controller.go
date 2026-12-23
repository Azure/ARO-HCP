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

// Package autonode enables AutoNode on clusters that requested it at creation.
// The controller applies HostedCluster configuration and an optional HCP image
// annotation through separate desires. It purges both during cluster deletion.
package autonode

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	hsv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/azure"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const AutoNodeEnablerControllerName = "AutoNodeEnabler"

type autoNodeSyncer struct {
	clusterLister                       corelisters.ClusterLister
	serviceProviderClusterLister        corelisters.ServiceProviderClusterLister
	readDesireLister                    kubeapplierlisters.ReadDesireLister
	applyDesireLister                   kubeapplierlisters.ApplyDesireLister
	kubeApplierDBClients                kubeappliercosmosstorage.KubeApplierDBClients
	hostedClusterNamespaceEnvIdentifier string
	imageOverrides                      ImageOverrides
}

var _ controllerutils.ClusterSyncer = (*autoNodeSyncer)(nil)

func NewAutoNodeEnablerController(
	cosmosClient corecosmosstorage.ResourcesDBClient,
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
	hostedClusterNamespaceEnvIdentifier string,
	imageOverrides ImageOverrides,
) controllerutils.Controller {
	_, clusterLister := informers.Clusters()
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	_, readDesireLister := kubeApplierInformers.ReadDesires()
	_, applyDesireLister := kubeApplierInformers.ApplyDesires()

	syncer := &autoNodeSyncer{
		clusterLister:                       clusterLister,
		serviceProviderClusterLister:        serviceProviderClusterLister,
		readDesireLister:                    readDesireLister,
		applyDesireLister:                   applyDesireLister,
		kubeApplierDBClients:                kubeApplierDBClients,
		hostedClusterNamespaceEnvIdentifier: hostedClusterNamespaceEnvIdentifier,
		imageOverrides:                      imageOverrides,
	}

	controller := controllerutils.NewClusterWatchingController(
		AutoNodeEnablerControllerName,
		cosmosClient,
		informers,
		kubeApplierInformers,
		5*time.Minute,
		syncer,
	)

	// No explicit ApplyDesire watch is needed here: NewClusterWatchingController
	// already queues cluster-scoped ApplyDesire changes (maxDepth 1), and the
	// 5-minute resync above covers the periodic requeue.

	return controller
}

func (s *autoNodeSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	logger := utils.LoggerFromContext(ctx)

	existingCluster, err := s.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cached Cluster: %w", err))
	}

	serviceProviderCluster, err := s.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.Info("waiting for AutoNode input", "reason", "ServiceProviderCluster not found")
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cached ServiceProviderCluster: %w", err))
	}

	// Clean up first because fields required below may already be gone during
	// deletion. A leftover ApplyDesire would block cluster deletion.
	if needsDeletionWork(*existingCluster, *serviceProviderCluster) {
		return s.syncDeletion(ctx, key, serviceProviderCluster)
	}
	if needed, reason := needsWork(existingCluster, serviceProviderCluster); !needed {
		if reason != "" {
			logger.Info("waiting for AutoNode input", "reason", reason)
		}
		return nil
	}
	mcResourceID := serviceProviderCluster.Status.ManagementClusterResourceID
	csClusterID := existingCluster.ServiceProviderProperties.ClusterServiceID.ID()
	csClusterDomainPrefix := existingCluster.CustomerProperties.DNS.BaseDomainPrefix

	// Wait until the HostedCluster has been observed. A nil result means it is
	// not ready yet, whether the ReadDesire is absent or still unobserved.
	hostedCluster, _, err := kubeapplierhelpers.GetCachedHostedClusterForCluster(
		ctx, s.readDesireLister, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName,
	)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cached HostedCluster: %w", err))
	}
	if hostedCluster == nil {
		logger.Info("waiting for AutoNode input", "reason", "ReadDesire has no HostedCluster observation")
		return nil
	}

	kubeApplierClient, err := s.kubeApplierDBClients.For(ctx, mcResourceID)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get kube-applier client for management cluster %s: %w", mcResourceID, err))
	}
	if kubeApplierClient == nil {
		return utils.TrackError(fmt.Errorf("no kube-applier client for management cluster %s; the fleet informer may still be syncing", mcResourceID))
	}
	applyDesireCRUD, err := kubeApplierClient.ApplyDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("get ApplyDesire CRUD: %w", err))
	}

	// Admission accepts AutoNode enablement only at cluster creation.
	// This controller applies the stored mode after ARM creation.
	// HyperShift reconciles spec.autoNode idempotently, so a late apply is safe.
	if clientID, ok, reason := autoNodeKarpenterClientID(existingCluster, serviceProviderCluster); ok {
		target := controllerutils.HostedClusterTarget(s.hostedClusterNamespaceEnvIdentifier, csClusterID, csClusterDomainPrefix)
		desire, err := buildAutoNodeApplyDesire(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, mcResourceID, target, clientID, s.imageOverrides)
		if err != nil {
			return utils.TrackError(fmt.Errorf("build HostedCluster AutoNode desire: %w", err))
		}
		wrote, err := kubeapplierhelpers.EnsureApplyDesireWithOutcome(ctx, applyDesireCRUD, s.applyDesireLister, desire)
		if err != nil {
			return utils.TrackError(fmt.Errorf("ensure HostedCluster AutoNode desire: %w", err))
		}
		if wrote {
			// One confirmed mutation per pass. The ApplyDesire informer
			// requeues this controller, and the next pass starts from the
			// written state.
			return nil
		}
	} else {
		// logr exposes only Info and Error; an expected wait must not log as
		// an error, so this is Info with the cause attached.
		logger.Info("AutoNode enabled but the Karpenter Azure client ID is not resolved yet; waiting", "reason", reason)
	}

	target := kubeapplierapi.ResourceReference{
		Group: "hypershift.openshift.io", Version: "v1beta1",
		Resource: "hostedcontrolplanes", Namespace: serviceProviderCluster.Status.ControlPlaneNamespace, Name: hostedCluster.Name,
	}
	if len(s.imageOverrides.KarpenterProviderAzureImage) == 0 {
		return s.cleanupKarpenterOperandImageOverride(ctx, key, mcResourceID, target, applyDesireCRUD)
	}
	// The operand desire must never create a HostedControlPlane. Apply it
	// only after the control plane exists: the HostedCluster reports
	// Available. A known control-plane namespace and HostedCluster name is
	// not an observed HostedControlPlane, and the CRD schema must not be
	// the safety net that rejects a metadata-only object.
	if available := meta.FindStatusCondition(hostedCluster.Status.Conditions, string(hsv1beta1.HostedClusterAvailable)); available == nil || available.Status != metav1.ConditionTrue {
		logger.Info("waiting to apply Karpenter operand image", "reason", "HostedCluster does not report Available")
		return nil
	}
	if len(target.Namespace) == 0 || len(target.Name) == 0 {
		logger.Info("waiting to apply Karpenter operand image", "reason", "incomplete HostedControlPlane target", "namespace", target.Namespace, "name", target.Name)
		return nil
	}
	desire, err := buildAutoNodeOperandImageApplyDesire(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName,
		mcResourceID, target, s.imageOverrides.KarpenterProviderAzureImage)
	if err != nil {
		return utils.TrackError(fmt.Errorf("build HCP operand image desire: %w", err))
	}
	if err := kubeapplierhelpers.EnsureApplyDesire(ctx, applyDesireCRUD, s.applyDesireLister, desire); err != nil {
		return utils.TrackError(fmt.Errorf("ensure HCP operand image desire: %w", err))
	}
	return nil
}

// cleanupKarpenterOperandImageOverride withdraws our HCP annotation when the override is empty.
// It replaces only the validated snapshot so cleanup never creates a desire or changes another target.
// Remove this temporary override when OCP releases the final Karpenter images on the official channel.
func (s *autoNodeSyncer) cleanupKarpenterOperandImageOverride(
	ctx context.Context,
	key controllerutils.HCPClusterKey,
	mcResourceID *azcorearm.ResourceID,
	target kubeapplierapi.ResourceReference,
	applyDesireCRUD cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire],
) error {
	snapshot, err := s.applyDesireLister.GetForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, autoNodeOperandImageApplyDesireName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("get HCP operand image desire: %w", err))
	}
	if !controllerutil.ResourceIDsEqual(snapshot.Spec.ManagementCluster, mcResourceID) {
		return utils.TrackError(fmt.Errorf("HCP operand image desire belongs to management cluster %v, expected %s", snapshot.Spec.ManagementCluster, mcResourceID))
	}
	if snapshot.Tags[kubeapplierapi.TagControllerName] != AutoNodeEnablerControllerName {
		return utils.TrackError(fmt.Errorf("HCP operand image desire has an unexpected controller owner"))
	}
	if (target.Namespace != "" && snapshot.Spec.TargetItem.Namespace != target.Namespace) ||
		(target.Name != "" && snapshot.Spec.TargetItem.Name != target.Name) {
		return utils.TrackError(fmt.Errorf("HCP operand image desire has an unexpected target"))
	}
	// Keep the stored target when status fields are no longer available.
	desire, err := buildAutoNodeOperandImageApplyDesire(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName,
		mcResourceID, snapshot.Spec.TargetItem, "")
	if err != nil {
		return utils.TrackError(fmt.Errorf("build HCP operand image withdrawal desire: %w", err))
	}
	if err := kubeapplierhelpers.ReplaceApplyDesireFromSnapshot(ctx, applyDesireCRUD, snapshot, desire); err != nil {
		return utils.TrackError(fmt.Errorf("replace HCP operand image desire for withdrawal: %w", err))
	}
	return nil
}

// needsWork checks normal reconciliation after deletion cleanup. Only missing inputs have a wait reason.
func needsWork(cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) (bool, string) {
	switch {
	case cluster.ServiceProviderProperties.DeletionTimestamp != nil || !cluster.IsAutoNodeEnabled():
		return false, ""
	case serviceProviderCluster.Status.ManagementClusterResourceID == nil:
		return false, "ServiceProviderCluster has no management cluster resource ID"
	case cluster.ServiceProviderProperties.ClusterServiceID == nil:
		return false, "Cluster has no ClusterServiceID"
	case cluster.CustomerProperties.DNS.BaseDomainPrefix == "":
		return false, "Cluster has no BaseDomainPrefix"
	default:
		return true, ""
	}
}

// needsDeletionWork reports whether an AutoNode ApplyDesire may need cleanup.
func needsDeletionWork(existingCluster coreapi.Cluster, serviceProviderCluster coreapi.ServiceProviderCluster) bool {
	if existingCluster.ServiceProviderProperties.DeletionTimestamp == nil {
		return false
	}
	if !existingCluster.IsAutoNodeEnabled() {
		return false
	}
	return serviceProviderCluster.Status.ManagementClusterResourceID != nil
}

// syncDeletion purges both desires without deleting their foreign-owned targets.
func (s *autoNodeSyncer) syncDeletion(ctx context.Context, key controllerutils.HCPClusterKey, serviceProviderCluster *coreapi.ServiceProviderCluster) error {
	kubeApplierClient, err := s.kubeApplierDBClients.For(ctx, serviceProviderCluster.Status.ManagementClusterResourceID)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get kube-applier client for management cluster %s: %w", serviceProviderCluster.Status.ManagementClusterResourceID, err))
	}
	if kubeApplierClient == nil {
		return utils.TrackError(fmt.Errorf("no kube-applier client for management cluster %s; the fleet informer may still be syncing", serviceProviderCluster.Status.ManagementClusterResourceID))
	}
	applyDesireCRUD, err := kubeApplierClient.ApplyDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("get ApplyDesire CRUD: %w", err))
	}

	var errs []error
	for _, name := range []string{autoNodeApplyDesireName, autoNodeOperandImageApplyDesireName} {
		// Check the lister first. An absent desire needs no delete and no
		// log, so a repeated resync does not retry a completed cleanup.
		if _, err := s.applyDesireLister.GetForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, name); err != nil {
			if cosmosstorageutils.IsNotFoundError(err) {
				continue
			}
			errs = append(errs, utils.TrackError(fmt.Errorf("get ApplyDesire %s from lister: %w", name, err)))
			continue
		}
		if err := kubeapplierhelpers.PurgeApplyDesire(ctx, name, applyDesireCRUD); err != nil {
			errs = append(errs, utils.TrackError(fmt.Errorf("purge ApplyDesire %s: %w", name, err)))
			continue
		}
		utils.LoggerFromContext(ctx).Info("ensured AutoNode desire is absent for deleting cluster", "desire", name)
	}
	return utils.TrackError(errors.Join(errs...))
}

// autoNodeKarpenterClientID returns the resolved Azure client ID for the
// cluster's AutoNode identity. The bool is false while the identity is
// missing, unresolved, or in an error state; reason then names the cause so
// the wait is diagnosable from the controller log.
func autoNodeKarpenterClientID(cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) (string, bool, string) {
	identityResourceID, found := cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators[string(azure.ClusterOperatorIdentifierAutoNode)]
	if !found || identityResourceID == nil {
		return "", false, "the cluster has no AutoNode data-plane operator identity"
	}
	key := strings.ToLower(identityResourceID.String())
	identity, found := serviceProviderCluster.Status.DataPlaneOperatorsManagedIdentities.Identities[key]
	switch {
	case !found || identity == nil:
		return "", false, fmt.Sprintf("identity %s has not been observed on the service-provider cluster yet", key)
	case identity.RetrievalError != nil:
		return "", false, fmt.Sprintf("identity %s failed to retrieve: %s", key, *identity.RetrievalError)
	case identity.ClientID == nil || len(*identity.ClientID) == 0:
		return "", false, fmt.Sprintf("identity %s has no client ID yet", key)
	}
	return *identity.ClientID, true, ""
}
