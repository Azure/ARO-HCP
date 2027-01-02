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

package orphanednamespacecleanup

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	coreinformers "k8s.io/client-go/informers/core/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	OrphanedNamespaceCleanupControllerName = "orphaned-namespace-cleanup"
	minimumDeletionAge                     = 7 * 24 * time.Hour
	blockedRecheckInterval                 = 10 * time.Minute
	progressRecheckInterval                = 30 * time.Second
	managedByLabel                         = "app.kubernetes.io/managed-by"
	clustersServiceManager                 = "aro-hcp-clusters-service"
)

var (
	capiGroupVersion     = schema.GroupVersion{Group: "cluster.x-k8s.io", Version: "v1beta1"}
	azureMachineResource = schema.GroupVersion{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta1"}.WithResource("azuremachines")

	// Wait for each resource kind to disappear before proceeding.
	cleanupSteps = []cleanupStep{
		{resource: capiGroupVersion.WithResource("machines"), finalizer: "machine.cluster.x-k8s.io"},
		{resource: capiGroupVersion.WithResource("machinesets"), finalizer: "cluster.x-k8s.io/machineset"},
		{resource: capiGroupVersion.WithResource("machinedeployments"), finalizer: "cluster.x-k8s.io/machinedeployment"},
		{resource: appsv1.SchemeGroupVersion.WithResource("deployments"), finalizer: "hypershift.openshift.io/component-finalizer"},
		{resource: capiGroupVersion.WithResource("clusters"), finalizer: "cluster.cluster.x-k8s.io"},
		{resource: hypershiftv1beta1.GroupVersion.WithResource("hostedcontrolplanes"), finalizer: "hypershift.openshift.io/finalizer"},
	}
)

type cleanupStep struct {
	resource  schema.GroupVersionResource
	finalizer string
}

type Controller struct {
	name          string
	namespaces    corelisters.NamespaceLister
	dynamicClient dynamic.Interface
	clock         clock.PassiveClock
	hasSynced     cache.InformerSynced
	queue         workqueue.TypedRateLimitingInterface[string]
}

func NewController(
	dynamicClient dynamic.Interface,
	namespaces coreinformers.NamespaceInformer,
) (*Controller, error) {
	c := &Controller{
		name:          OrphanedNamespaceCleanupControllerName,
		namespaces:    namespaces.Lister(),
		dynamicClient: dynamicClient,
		clock:         clock.RealClock{},
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: OrphanedNamespaceCleanupControllerName},
		),
	}
	registration, err := namespaces.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.enqueue,
		UpdateFunc: func(_, obj any) { c.enqueue(obj) },
	})
	if err != nil {
		c.queue.ShutDown()
		return nil, utils.TrackError(fmt.Errorf("register namespace handler: %w", err))
	}
	c.hasSynced = registration.HasSynced
	return c, nil
}

func (c *Controller) enqueue(obj any) {
	namespace, ok := obj.(*corev1.Namespace)
	if ok {
		c.queue.Add(namespace.Name)
	}
}

func (c *Controller) Run(ctx context.Context, workers int) error {
	defer c.queue.ShutDown()
	ctx = utils.ContextWithControllerName(ctx, c.name)
	logger := utils.LoggerFromContext(ctx).WithValues(utils.LogValues{}.AddControllerName(c.name)...)
	ctx = utils.ContextWithLogger(ctx, logger)
	if !cache.WaitForCacheSync(ctx.Done(), c.hasSynced) {
		return utils.TrackError(fmt.Errorf("wait for namespace handler to sync: %w", ctx.Err()))
	}
	logger.Info("Starting orphaned namespace cleanup", "minimumDeletionAge", minimumDeletionAge)
	for range workers {
		go wait.UntilWithContext(ctx, c.runWorker, time.Second)
	}
	<-ctx.Done()
	return nil
}

func (c *Controller) runWorker(ctx context.Context) {
	for c.processNext(ctx) {
	}
}

func (c *Controller) processNext(ctx context.Context) bool {
	namespace, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(namespace)

	logger := utils.AddLoggerValues(utils.LoggerFromContext(ctx), namespace).WithValues("namespace", namespace)
	ctx = utils.ContextWithLogger(ctx, logger)
	requeueAfter, err := c.reconcile(ctx, namespace)
	if err != nil {
		logger.Error(err, "Finalizer cleanup failed, retrying")
		c.queue.AddRateLimited(namespace)
		return true
	}
	c.queue.Forget(namespace)
	if requeueAfter > 0 {
		c.queue.AddAfter(namespace, requeueAfter)
	}
	return true
}

func (c *Controller) reconcile(ctx context.Context, namespace string) (time.Duration, error) {
	obj, err := c.namespaces.Get(namespace)
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, utils.TrackError(fmt.Errorf("get control-plane namespace %q: %w", namespace, err))
	}
	// Clusters Service labels the control-plane namespace with the hosted
	// cluster ID. Require its management label to scope writes to ARO HCP.
	if obj.Labels[managedByLabel] != clustersServiceManager ||
		len(obj.Labels[hypershiftv1beta1.HostedClusterLabel]) == 0 ||
		obj.DeletionTimestamp.IsZero() {
		return 0, nil
	}
	deletionAge := c.clock.Since(obj.DeletionTimestamp.Time)
	if deletionAge < minimumDeletionAge {
		return minimumDeletionAge - deletionAge, nil
	}

	logger := utils.LoggerFromContext(ctx).WithValues("namespaceDeletionAge", deletionAge)
	ctx = utils.ContextWithLogger(ctx, logger)

	requeueAfter, err := c.waitForAzureMachines(ctx, namespace)
	if requeueAfter > 0 || err != nil {
		return requeueAfter, err
	}

	for _, step := range cleanupSteps {
		requeueAfter, err := c.reconcileStep(ctx, namespace, step)
		if requeueAfter > 0 || err != nil {
			return requeueAfter, err
		}
	}
	return 0, nil
}

// AzureMachine presence is a read-only prerequisite. If CAPZ is unavailable,
// the controller waits for operator recovery as described in Scenario 5 of the
// stuck cluster deletion runbook before it touches Machine finalizers.
func (c *Controller) waitForAzureMachines(ctx context.Context, namespace string) (time.Duration, error) {
	list, err := c.dynamicClient.Resource(azureMachineResource).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, utils.TrackError(fmt.Errorf("list %s in %q: %w", azureMachineResource.GroupResource(), namespace, err))
	}
	if len(list.Items) == 0 {
		return 0, nil
	}

	for i := range list.Items {
		obj := &list.Items[i]
		c.resourceLogger(ctx, azureMachineResource, obj).Info("Waiting for AzureMachine to disappear", "remainingFinalizers", obj.GetFinalizers())
	}
	return blockedRecheckInterval, nil
}

func (c *Controller) reconcileStep(ctx context.Context, namespace string, step cleanupStep) (time.Duration, error) {
	resourceClient := c.dynamicClient.Resource(step.resource).Namespace(namespace)
	list, err := resourceClient.List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, utils.TrackError(fmt.Errorf("list %s in %q: %w", step.resource.GroupResource(), namespace, err))
	}
	if len(list.Items) == 0 {
		return 0, nil
	}

	nextRequeueAfter := blockedRecheckInterval
	for i := range list.Items {
		requeueAfter, err := c.reconcileResource(ctx, resourceClient, &list.Items[i], step)
		if err != nil {
			return 0, err
		}
		nextRequeueAfter = min(nextRequeueAfter, requeueAfter)
	}
	// Even if every patch succeeded, observe this kind absent before allowing
	// the next step. An unrelated finalizer can keep an object around.
	return nextRequeueAfter, nil
}

func (c *Controller) resourceLogger(ctx context.Context, resource schema.GroupVersionResource, obj *unstructured.Unstructured) logr.Logger {
	logger := utils.LoggerFromContext(ctx).WithValues(
		"resource", resource.GroupResource().String(),
		"name", obj.GetName(),
		"uid", obj.GetUID(),
	)
	deletionTimestamp := obj.GetDeletionTimestamp()
	if !deletionTimestamp.IsZero() {
		logger = logger.WithValues("deletionAge", c.clock.Since(deletionTimestamp.Time))
	}
	return logger
}

func (c *Controller) reconcileResource(ctx context.Context, resourceClient dynamic.ResourceInterface, obj *unstructured.Unstructured, step cleanupStep) (time.Duration, error) {
	logger := c.resourceLogger(ctx, step.resource, obj)
	deletionTimestamp := obj.GetDeletionTimestamp()
	switch {
	case deletionTimestamp.IsZero():
		logger.Info("Waiting for control-plane resource deletion to start")
		return blockedRecheckInterval, nil
	case !slices.Contains(obj.GetFinalizers(), step.finalizer):
		logger.Info("Waiting for control-plane resource to disappear", "remainingFinalizers", obj.GetFinalizers())
		return blockedRecheckInterval, nil
	}

	if remaining := minimumDeletionAge - c.clock.Since(deletionTimestamp.Time); remaining > 0 {
		logger.Info("Waiting for control-plane resource to reach minimum deletion age", "remaining", remaining)
		return remaining, nil
	}

	finalizers := slices.DeleteFunc(obj.GetFinalizers(), func(value string) bool { return value == step.finalizer })
	// SSA merges finalizers as a set and preserves entries owned by other
	// managers. Test UID and resourceVersion before replacing the list.
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": obj.GetUID()},
		{"op": "test", "path": "/metadata/resourceVersion", "value": obj.GetResourceVersion()},
		{"op": "replace", "path": "/metadata/finalizers", "value": finalizers},
	})
	if err != nil {
		return 0, utils.TrackError(fmt.Errorf("marshal %s %q finalizer patch: %w", step.resource.GroupResource(), obj.GetName(), err))
	}
	if _, err := resourceClient.Patch(ctx, obj.GetName(), types.JSONPatchType, patch, metav1.PatchOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return progressRecheckInterval, nil
		}
		return 0, utils.TrackError(fmt.Errorf("patch %s %q finalizers: %w", step.resource.GroupResource(), obj.GetName(), err))
	}
	logger.Info("Removed finalizer from stuck control-plane resource", "finalizer", step.finalizer, "remainingFinalizers", finalizers)
	return progressRecheckInterval, nil
}
