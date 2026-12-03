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

package stuckclustercleanup

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	cleanup "github.com/Azure/ARO-HCP/internal/stuckclustercleanup"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	hyperShiftFinalizer = "hypershift.openshift.io/finalizer"
	componentFinalizer  = "hypershift.openshift.io/component-finalizer"
	capiFinalizer       = "cluster.cluster.x-k8s.io"
)

var (
	namespaces          = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	hostedClusters      = schema.GroupVersionResource{Group: "hypershift.openshift.io", Version: "v1beta1", Resource: "hostedclusters"}
	hostedControlPlanes = schema.GroupVersionResource{Group: "hypershift.openshift.io", Version: "v1beta1", Resource: "hostedcontrolplanes"}
	nodePools           = schema.GroupVersionResource{Group: "hypershift.openshift.io", Version: "v1beta1", Resource: "nodepools"}
	deployments         = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	capiClusters        = schema.GroupVersionResource{Group: "cluster.x-k8s.io", Version: "v1beta1", Resource: "clusters"}
	workerResources     = []schema.GroupVersionResource{
		{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta1", Resource: "azuremachines"},
		{Group: "cluster.x-k8s.io", Version: "v1beta1", Resource: "machines"},
		{Group: "cluster.x-k8s.io", Version: "v1beta1", Resource: "machinesets"},
		{Group: "cluster.x-k8s.io", Version: "v1beta1", Resource: "machinedeployments"},
	}
)

func (c *Controller) cleanup(ctx context.Context, spec cleanup.Spec, expiresAt time.Time) (progress, error) {
	// A directly created request must still identify the same namespace pair.
	relationship, err := fleetapihelpers.RelateHostedClusterNamespace(spec.HostedClusterNamespace, spec.HostedClusterName, "")
	if err != nil || relationship.ControlPlaneNamespace != spec.ControlPlaneNamespace {
		return progress{reason: "InvalidTarget", message: "The request does not identify a HostedCluster and its control-plane namespace."}, nil
	}
	hostNS, check, err := c.observeNamespace(ctx, spec.HostedClusterNamespace, spec.NamespaceUID)
	if len(check.reason) > 0 || err != nil {
		return check, utils.TrackError(err)
	}
	controlNS, check, err := c.observeNamespace(ctx, spec.ControlPlaneNamespace, spec.ControlPlaneNamespaceUID)
	if len(check.reason) > 0 || err != nil {
		return check, utils.TrackError(err)
	}
	if hostNS == nil && controlNS == nil {
		return progress{reason: "NamespacesDeleted", message: "Both target namespaces are absent.", done: true}, nil
	}
	now := time.Now()
	if !now.Before(expiresAt) || expiresAt.After(now.Add(cleanup.AuthorizationLifetime)) {
		return progress{reason: "AwaitingAuthorization", message: "Waiting for current cleanup authorization."}, nil
	}
	ctx, cancel := context.WithDeadline(ctx, expiresAt)
	defer cancel()

	var hostedCluster *unstructured.Unstructured
	if hostNS != nil {
		objects, err := c.list(ctx, hostedClusters, spec.HostedClusterNamespace)
		if err != nil {
			return progress{}, utils.TrackError(err)
		}
		if len(objects) > 0 {
			hostedCluster = &objects[0]
			if len(objects) != 1 || hostedCluster.GetName() != spec.HostedClusterName || string(hostedCluster.GetUID()) != spec.HostedClusterUID || len(spec.HostedClusterUID) == 0 {
				return progress{reason: "IdentityMismatch", message: "Unexpected HostedCluster identity in the target namespace."}, nil
			}
			if hostedCluster.GetDeletionTimestamp() == nil {
				return progress{reason: "ResourceNotDeleting", message: fmt.Sprintf("HostedCluster %q is not deleting.", hostedCluster.GetName())}, nil
			}
		}
		pools, err := c.list(ctx, nodePools, spec.HostedClusterNamespace)
		if err != nil {
			return progress{}, utils.TrackError(err)
		}
		if len(pools) > 0 {
			return progress{reason: "NodePoolsRemain", message: fmt.Sprintf("NodePool %q still exists in the HostedCluster namespace.", pools[0].GetName())}, nil
		}
	}

	if controlNS != nil {
		result, err := c.cleanupControlPlane(ctx, spec)
		if len(result.reason) > 0 || err != nil {
			return result, utils.TrackError(err)
		}
		return namespaceProgress(controlNS, "WaitingForControlPlaneNamespace"), nil
	}
	if hostedCluster != nil {
		return c.finishResource(ctx, hostedClusters, hostedCluster, hyperShiftFinalizer)
	}
	// The Kubernetes namespace controller owns finalization and discovers
	// remaining content, including resources this executor does not modify.
	return namespaceProgress(hostNS, "WaitingForNamespaces"), nil
}

func (c *Controller) cleanupControlPlane(ctx context.Context, spec cleanup.Spec) (progress, error) {
	for _, resource := range workerResources {
		objects, err := c.list(ctx, resource, spec.ControlPlaneNamespace)
		if err != nil {
			return progress{}, utils.TrackError(err)
		}
		if len(objects) > 0 {
			return progress{reason: "WorkerResourcesRemain", message: fmt.Sprintf("%s %q still exists in the control-plane namespace.", resource.Resource, objects[0].GetName())}, nil
		}
	}

	// Inventory the two control-plane identities before making a change.
	clusters, err := c.list(ctx, capiClusters, spec.ControlPlaneNamespace)
	if err != nil {
		return progress{}, utils.TrackError(err)
	}
	planes, err := c.list(ctx, hostedControlPlanes, spec.ControlPlaneNamespace)
	if err != nil {
		return progress{}, utils.TrackError(err)
	}
	if len(planes) > 1 || (len(planes) == 1 && planes[0].GetName() != spec.HostedClusterName) {
		return progress{reason: "IdentityMismatch", message: "Unexpected HostedControlPlane identity in the control-plane namespace."}, nil
	}
	if len(clusters) > 0 {
		refName, _, err := unstructured.NestedString(clusters[0].Object, "spec", "controlPlaneRef", "name")
		if err != nil {
			return progress{}, utils.TrackError(err)
		}
		refKind, _, err := unstructured.NestedString(clusters[0].Object, "spec", "controlPlaneRef", "kind")
		if err != nil {
			return progress{}, utils.TrackError(err)
		}
		if len(clusters) != 1 || refName != spec.HostedClusterName || refKind != "HostedControlPlane" {
			return progress{reason: "IdentityMismatch", message: "Unexpected CAPI Cluster identity in the control-plane namespace."}, nil
		}
	}

	items, err := c.list(ctx, deployments, spec.ControlPlaneNamespace)
	if err != nil {
		return progress{}, utils.TrackError(err)
	}
	for i := range items {
		if slices.Contains(items[i].GetFinalizers(), componentFinalizer) || items[i].GetDeletionTimestamp() != nil {
			return c.finishResource(ctx, deployments, &items[i], componentFinalizer)
		}
	}
	if len(clusters) > 0 {
		return c.finishResource(ctx, capiClusters, &clusters[0], capiFinalizer)
	}
	if len(planes) > 0 {
		return c.finishResource(ctx, hostedControlPlanes, &planes[0], hyperShiftFinalizer)
	}
	return progress{}, nil
}

func (c *Controller) observeNamespace(ctx context.Context, name, uid string) (*unstructured.Unstructured, progress, error) {
	obj, err := c.client.Resource(namespaces).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, progress{}, nil
	}
	if err != nil {
		return nil, progress{}, utils.TrackError(fmt.Errorf("read namespace %q: %w", name, err))
	}
	if len(uid) == 0 || string(obj.GetUID()) != uid {
		return nil, progress{reason: "IdentityMismatch", message: fmt.Sprintf("Namespace %q does not match the pinned UID.", name)}, nil
	}
	if obj.GetDeletionTimestamp() == nil {
		return nil, progress{reason: "ResourceNotDeleting", message: fmt.Sprintf("Namespace %q is not deleting.", name)}, nil
	}
	return obj, progress{}, nil
}

func (c *Controller) list(ctx context.Context, resource schema.GroupVersionResource, namespace string) ([]unstructured.Unstructured, error) {
	list, err := c.client.Resource(resource).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("list %s in %q: %w", resource.Resource, namespace, err))
	}
	return list.Items, nil
}

func (c *Controller) finishResource(ctx context.Context, resource schema.GroupVersionResource, obj *unstructured.Unstructured, finalizer string) (progress, error) {
	name := fmt.Sprintf("%s %s/%s", resource.Resource, obj.GetNamespace(), obj.GetName())
	deletingAt := obj.GetDeletionTimestamp()
	finalizers := obj.GetFinalizers()
	switch {
	case deletingAt == nil:
		return progress{reason: "ResourceNotDeleting", message: fmt.Sprintf("Waiting for %s to enter deletion.", name)}, nil
	case len(finalizers) == 0:
		return progress{reason: "WaitingForResourceDeletion", message: fmt.Sprintf("Waiting for %s to disappear.", name)}, nil
	case !slices.Contains(finalizers, finalizer):
		return progress{reason: "UnsupportedResourceFinalizers", message: fmt.Sprintf("%s is waiting on finalizers outside the cleanup scope: %v.", name, finalizers)}, nil
	}
	if len(obj.GetUID()) == 0 || len(obj.GetResourceVersion()) == 0 {
		return progress{}, utils.TrackError(fmt.Errorf("missing UID or resourceVersion for %s", name))
	}

	// UID and resourceVersion guard the live observation against replacement or
	// concurrent updates. The request's deadline bounds the mutation.
	remaining := make([]string, 0, len(finalizers)-1)
	for _, value := range finalizers {
		if value != finalizer {
			remaining = append(remaining, value)
		}
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"uid": obj.GetUID(), "resourceVersion": obj.GetResourceVersion(), "finalizers": remaining,
	}})
	if err != nil {
		return progress{}, utils.TrackError(err)
	}
	if err := ctx.Err(); err != nil {
		return progress{}, utils.TrackError(err)
	}
	if _, err := c.client.Resource(resource).Namespace(obj.GetNamespace()).Patch(ctx, obj.GetName(), types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return progress{reason: "WaitingForResourceDeletion", message: fmt.Sprintf("Rechecking deletion of %s.", name)}, nil
		}
		return progress{}, utils.TrackError(fmt.Errorf("remove finalizer from %s: %w", name, err))
	}
	utils.LoggerFromContext(ctx).Info("Removed cleanup finalizer", "resource", resource.Resource,
		"namespace", obj.GetNamespace(), "name", obj.GetName(), "uid", obj.GetUID(),
		"finalizer", finalizer, "deletionTimestamp", deletingAt.Time, "deletingFor", time.Since(deletingAt.Time).String())
	if len(remaining) > 0 {
		return progress{reason: "UnsupportedResourceFinalizers", message: fmt.Sprintf("Removed the expected finalizer from %s. Finalizers outside the cleanup scope remain: %v.", name, remaining)}, nil
	}
	return progress{reason: "WaitingForResourceDeletion", message: fmt.Sprintf("Removed the expected finalizer from %s. Waiting for it to disappear.", name)}, nil
}

func namespaceProgress(obj *unstructured.Unstructured, waitingReason string) progress {
	result := progress{reason: waitingReason, message: fmt.Sprintf("Waiting for namespace %s, deleting since %s.", obj.GetName(), obj.GetDeletionTimestamp().UTC().Format(time.RFC3339))}
	blockers := slices.Clone(obj.GetFinalizers())
	specFinalizers, _, _ := unstructured.NestedStringSlice(obj.Object, "spec", "finalizers")
	for _, value := range specFinalizers {
		if value != "kubernetes" {
			blockers = append(blockers, value)
		}
	}
	if len(blockers) > 0 {
		result.reason = "UnsupportedNamespaceBlockers"
		result.message += fmt.Sprintf(" Namespace finalizers outside the cleanup scope: %v.", blockers)
	}
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, raw := range conditions {
		condition, ok := raw.(map[string]any)
		if !ok || condition["status"] != string(metav1.ConditionTrue) {
			continue
		}
		switch condition["type"] {
		case "NamespaceFinalizersRemaining", "NamespaceDeletionDiscoveryFailure", "NamespaceDeletionContentFailure", "NamespaceDeletionGroupVersionParsingFailure":
			result.reason = "UnsupportedNamespaceBlockers"
		}
		result.message += fmt.Sprintf(" %v: %v.", condition["type"], condition["message"])
	}
	return result
}
