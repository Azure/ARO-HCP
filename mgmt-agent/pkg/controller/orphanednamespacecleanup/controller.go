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
	"regexp"
	"slices"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	OrphanedNamespaceCleanupControllerName = "orphaned-namespace-cleanup"
	DefaultDeletionAge                     = 7 * 24 * time.Hour
	hypershiftFinalizer                    = "hypershift.openshift.io/finalizer"
)

var (
	namespaceResource     = corev1.SchemeGroupVersion.WithResource("namespaces")
	hostedClusterResource = hypershiftv1beta1.GroupVersion.WithResource("hostedclusters")
	controlPlaneResource  = hypershiftv1beta1.GroupVersion.WithResource("hostedcontrolplanes")

	// The cluster ID is a 32-character base32 KSUID. A control-plane namespace
	// appends the HostedCluster name to the HostedCluster namespace.
	clusterNamespace = regexp.MustCompile(`^ocm-arohcp[a-z0-9]*-[0-9a-v]{32}(-[a-z0-9]([-a-z0-9]*[a-z0-9])?)?$`)
)

type cleanupKey struct {
	resource  schema.GroupVersionResource
	namespace string
	name      string
}

func (key cleanupKey) AddLoggerValues(logger logr.Logger) logr.Logger {
	return logger.WithValues("resource", key.resource.Resource, "namespace", key.namespace, "name", key.name)
}

type Controller struct {
	name          string
	kubeClient    kubernetes.Interface
	dynamicClient dynamic.Interface
	deletionAge   time.Duration
	clock         clock.PassiveClock
	hasSynced     []cache.InformerSynced
	queue         workqueue.TypedRateLimitingInterface[cleanupKey]
}

func NewController(
	kubeClient kubernetes.Interface,
	dynamicClient dynamic.Interface,
	namespaces, hostedClusters, controlPlanes cache.SharedIndexInformer,
	deletionAge time.Duration,
) (*Controller, error) {
	if deletionAge <= 0 {
		return nil, utils.TrackError(fmt.Errorf("deletion age must be positive"))
	}
	c := &Controller{
		name:          OrphanedNamespaceCleanupControllerName,
		kubeClient:    kubeClient,
		dynamicClient: dynamicClient,
		deletionAge:   deletionAge,
		clock:         clock.RealClock{},
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[cleanupKey](),
			workqueue.TypedRateLimitingQueueConfig[cleanupKey]{Name: OrphanedNamespaceCleanupControllerName},
		),
	}
	for _, source := range []struct {
		informer cache.SharedIndexInformer
		resource schema.GroupVersionResource
	}{
		{namespaces, namespaceResource},
		{hostedClusters, hostedClusterResource},
		{controlPlanes, controlPlaneResource},
	} {
		enqueue := func(obj any) {
			c.enqueue(source.resource, obj)
		}
		registration, err := source.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    enqueue,
			UpdateFunc: func(_, obj any) { enqueue(obj) },
		})
		if err != nil {
			c.queue.ShutDown()
			return nil, utils.TrackError(fmt.Errorf("register %s handler: %w", source.resource.Resource, err))
		}
		c.hasSynced = append(c.hasSynced, registration.HasSynced)
	}
	return c, nil
}

func inScope(key cleanupKey) bool {
	if key.resource == namespaceResource {
		return clusterNamespace.MatchString(key.name)
	}
	match := clusterNamespace.FindStringSubmatch(key.namespace)
	if match == nil {
		return false
	}
	return (key.resource == hostedClusterResource && len(match[1]) == 0) ||
		(key.resource == controlPlaneResource && len(match[1]) != 0)
}

func (c *Controller) enqueue(resource schema.GroupVersionResource, obj any) {
	metadata, err := meta.Accessor(obj)
	if err != nil || metadata.GetDeletionTimestamp().IsZero() {
		return
	}
	key := cleanupKey{resource: resource, namespace: metadata.GetNamespace(), name: metadata.GetName()}
	if inScope(key) {
		c.queue.Add(key)
	}
}

func (c *Controller) Run(ctx context.Context, workers int) error {
	defer c.queue.ShutDown()
	ctx = utils.ContextWithControllerName(ctx, c.name)
	logger := utils.LoggerFromContext(ctx).WithValues(utils.LogValues{}.AddControllerName(c.name)...)
	ctx = utils.ContextWithLogger(ctx, logger)
	if !cache.WaitForCacheSync(ctx.Done(), c.hasSynced...) {
		return utils.TrackError(fmt.Errorf("wait for cleanup event handlers to sync: %w", ctx.Err()))
	}
	logger.Info("Starting orphaned namespace cleanup", "deletionAge", c.deletionAge)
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
	key, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(key)

	logger := utils.AddLoggerValues(utils.LoggerFromContext(ctx), key)
	ctx = utils.ContextWithLogger(ctx, logger)
	requeueAfter, err := c.reconcile(ctx, key)
	if err != nil && !apierrors.IsNotFound(err) {
		logger.Error(err, "Finalizer cleanup failed, retrying")
		c.queue.AddRateLimited(key)
		return true
	}
	c.queue.Forget(key)
	if requeueAfter > 0 {
		c.queue.AddAfter(key, requeueAfter)
	}
	return true
}

func (c *Controller) reconcile(ctx context.Context, key cleanupKey) (time.Duration, error) {
	if !inScope(key) {
		return 0, nil
	}
	if key.resource == namespaceResource {
		return c.finalizeNamespace(ctx, key.name)
	}

	resource := c.dynamicClient.Resource(key.resource).Namespace(key.namespace)
	obj, err := resource.Get(ctx, key.name, metav1.GetOptions{})
	if err != nil {
		return 0, utils.TrackError(fmt.Errorf("get cleanup target: %w", err))
	}
	deletionTimestamp := obj.GetDeletionTimestamp()
	finalizers := obj.GetFinalizers()
	if deletionTimestamp.IsZero() || !slices.Contains(finalizers, hypershiftFinalizer) {
		return 0, nil
	}
	if remaining := c.deletionAge - c.clock.Since(deletionTimestamp.Time); remaining > 0 {
		return remaining, nil
	}

	finalizers = slices.DeleteFunc(finalizers, func(value string) bool { return value == hypershiftFinalizer })
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"uid":             obj.GetUID(),
			"resourceVersion": obj.GetResourceVersion(),
			"finalizers":      finalizers,
		},
	})
	if err != nil {
		return 0, utils.TrackError(fmt.Errorf("marshal finalizer patch: %w", err))
	}
	if _, err := resource.Patch(ctx, key.name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return 0, utils.TrackError(fmt.Errorf("patch finalizers: %w", err))
	}
	utils.LoggerFromContext(ctx).Info("Removed finalizer", "finalizer", hypershiftFinalizer)
	return 0, nil
}

func (c *Controller) finalizeNamespace(ctx context.Context, name string) (time.Duration, error) {
	namespaces := c.kubeClient.CoreV1().Namespaces()
	namespace, err := namespaces.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return 0, utils.TrackError(fmt.Errorf("get namespace: %w", err))
	}
	if namespace.DeletionTimestamp.IsZero() || !slices.Contains(namespace.Spec.Finalizers, corev1.FinalizerKubernetes) {
		return 0, nil
	}
	if remaining := c.deletionAge - c.clock.Since(namespace.DeletionTimestamp.Time); remaining > 0 {
		return remaining, nil
	}

	// Finalize uses the UID and resourceVersion from the current API read.
	namespace.Spec.Finalizers = slices.DeleteFunc(namespace.Spec.Finalizers, func(value corev1.FinalizerName) bool {
		return value == corev1.FinalizerKubernetes
	})
	if _, err := namespaces.Finalize(ctx, namespace, metav1.UpdateOptions{}); err != nil {
		return 0, utils.TrackError(fmt.Errorf("finalize namespace: %w", err))
	}
	utils.LoggerFromContext(ctx).Info("Removed namespace finalizer", "finalizer", corev1.FinalizerKubernetes)
	return 0, nil
}
