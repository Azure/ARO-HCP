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

package acmuninstall

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	orphanedKlusterletNamespaceControllerName = "cleanup-orphaned-klusterlet-namespace"

	klusterletNamespacePrefix = "klusterlet-"

	// csClusterUIDLength and csClusterUIDAlphabet match internal/ocm.NewCSClusterUID:
	// a 20-byte ksuid encoded with a lower-case base32 alphabet, which is 32 characters.
	csClusterUIDLength   = 32
	csClusterUIDAlphabet = "0123456789abcdefghijklmnopqrstuv"

	orphanedKlusterletWorkers         = 2
	orphanedKlusterletRecheckInterval = 30 * time.Second

	stepEnsureNoHostedClusterOrHostedControlPlane = "ensure-no-hostedcluster-or-hostedcontrolplane"
	stepDeleteOrphanedKlusterletNamespace         = "delete-orphaned-klusterlet-namespace"
	stepClearConfigurationPolicyFinalizers        = "clear-configurationpolicy-finalizers"
)

var hostedControlPlanesGVR = schema.GroupVersionResource{
	Group: "hypershift.openshift.io", Version: "v1beta1", Resource: "hostedcontrolplanes",
}

var configurationPoliciesGVR = schema.GroupVersionResource{
	Group: "policy.open-cluster-management.io", Version: "v1", Resource: "configurationpolicies",
}

// orphanedKlusterletStep is one named action run against a single klusterlet namespace.
type orphanedKlusterletStep struct {
	name string
	run  func(context.Context, *corev1.Namespace) (stepResult, error)
}

// OrphanedKlusterletNamespaceController deletes leftover klusterlet-<csClusterID>
// namespaces. csClusterID is the 32-character lower-case ksuid from
// internal/ocm.NewCSClusterUID. The HostedCluster and ManagedCluster are
// already gone when these namespaces remain.
//
// The cluster-wide namespace informer is the queue source. Only
// klusterlet-<csClusterID> namespaces are enqueued. For each dequeued
// namespace, ordered steps each perform at most the action for that step.
// A step that is not done is logged and the namespace is requeued; later steps wait:
//  1. Safety net before delete: refuse when the namespace still has a
//     HostedCluster or HostedControlPlane
//  2. Delete the namespace when it has no deletionTimestamp
//  3. Clear every finalizer on ConfigurationPolicy objects so the terminating
//     namespace can finish
type OrphanedKlusterletNamespaceController struct {
	name                        string
	kubeClient                  kubernetes.Interface
	dynamicClient               dynamic.Interface
	queue                       workqueue.TypedRateLimitingInterface[string]
	steps                       []orphanedKlusterletStep
	namespaceEventHandlerSynced cache.InformerSynced
}

func NewOrphanedKlusterletNamespaceController(kubeClient kubernetes.Interface, dynamicClient dynamic.Interface, namespaceInformer coreinformers.NamespaceInformer) (*OrphanedKlusterletNamespaceController, error) {
	if kubeClient == nil || dynamicClient == nil || namespaceInformer == nil {
		return nil, utils.TrackError(fmt.Errorf("kube client, dynamic client, and namespace informer are required"))
	}
	c := &OrphanedKlusterletNamespaceController{
		name:          orphanedKlusterletNamespaceControllerName,
		kubeClient:    kubeClient,
		dynamicClient: dynamicClient,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: orphanedKlusterletNamespaceControllerName},
		),
	}
	c.steps = []orphanedKlusterletStep{
		{name: stepEnsureNoHostedClusterOrHostedControlPlane, run: c.ensureNoHostedClusterOrHostedControlPlane},
		{name: stepDeleteOrphanedKlusterletNamespace, run: c.ensureOrphanedKlusterletNamespaceDeleted},
		{name: stepClearConfigurationPolicyFinalizers, run: c.ensureConfigurationPolicyFinalizersCleared},
	}
	registration, err := namespaceInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.enqueueNamespace,
		UpdateFunc: func(_, newObject interface{}) { c.enqueueNamespace(newObject) },
		DeleteFunc: c.enqueueNamespace,
	})
	if err != nil {
		c.queue.ShutDown()
		return nil, utils.TrackError(fmt.Errorf("add namespace event handler: %w", err))
	}
	// The informer can report synced before this handler receives the initial Adds.
	c.namespaceEventHandlerSynced = registration.HasSynced
	return c, nil
}

func (c *OrphanedKlusterletNamespaceController) enqueueNamespace(obj interface{}) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	namespace, ok := obj.(*corev1.Namespace)
	if !ok {
		return
	}
	if _, matches := csClusterIDFromKlusterletNamespace(namespace.Name); !matches {
		return
	}
	c.queue.Add(namespace.Name)
}

func (c *OrphanedKlusterletNamespaceController) Run(ctx context.Context) error {
	defer utilruntime.HandleCrash()
	defer c.queue.ShutDown()

	ctx = utils.ContextWithControllerName(ctx, c.name)
	logger := utils.LoggerFromContext(ctx).WithValues(utils.LogValues{}.AddControllerName(c.name)...)
	ctx = utils.ContextWithLogger(ctx, logger)
	logger.Info("Starting orphaned klusterlet namespace cleanup controller")
	logger.Info("Waiting for namespace event handler to sync")
	if !cache.WaitForCacheSync(ctx.Done(), c.namespaceEventHandlerSynced) {
		return utils.TrackError(fmt.Errorf("failed to wait for namespace event handler to sync"))
	}

	logger.Info("Starting workers", "count", orphanedKlusterletWorkers)
	for range orphanedKlusterletWorkers {
		go wait.UntilWithContext(ctx, c.runWorker, time.Second)
	}

	<-ctx.Done()
	logger.Info("Stopped orphaned klusterlet namespace cleanup controller")
	return nil
}

func (c *OrphanedKlusterletNamespaceController) runWorker(ctx context.Context) {
	for c.processNext(ctx) {
	}
}

func (c *OrphanedKlusterletNamespaceController) processNext(ctx context.Context) bool {
	key, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(key)

	logger := utils.AddLoggerValues(utils.LoggerFromContext(ctx), key)
	ctx = utils.ContextWithLogger(ctx, logger)

	requeueAfter, err := c.reconcile(ctx, key)
	if err != nil {
		logger.Error(err, "orphaned klusterlet namespace cleanup failed; retrying")
		c.queue.AddRateLimited(key)
		return true
	}
	c.queue.Forget(key)
	if requeueAfter > 0 {
		c.queue.AddAfter(key, requeueAfter)
	}
	return true
}

// reconcile runs the ordered steps for one dequeued klusterlet namespace.
// A step that is not done blocks later steps and requeues this namespace.
func (c *OrphanedKlusterletNamespaceController) reconcile(ctx context.Context, namespaceName string) (time.Duration, error) {
	logger := utils.LoggerFromContext(ctx)

	namespace, err := c.kubeClient.CoreV1().Namespaces().Get(ctx, namespaceName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		logger.Info("orphaned klusterlet namespace successfully deleted")
		return 0, nil
	}
	if err != nil {
		return 0, utils.TrackError(fmt.Errorf("get namespace %q: %w", namespaceName, err))
	}

	for _, step := range c.steps {
		result, err := step.run(ctx, namespace)
		if err != nil {
			return 0, utils.TrackError(fmt.Errorf("step %q: %w", step.name, err))
		}
		if result.done {
			logger.Info("orphaned klusterlet namespace cleanup step completed", "step", step.name)
			continue
		}
		pendingLogger := logger.WithValues("step", step.name, "reason", result.reason)
		pendingLogger.Info("orphaned klusterlet namespace cleanup step not done", result.values...)
		return orphanedKlusterletRecheckInterval, nil
	}
	logger.Info("orphaned klusterlet namespace successfully deleted")
	return 0, nil
}

// ensureNoHostedClusterOrHostedControlPlane is a safety net. A klusterlet
// namespace is not expected to hold a HostedCluster or HostedControlPlane
// (confirmed in Kusto), but namespace deletion is destructive, so the step
// refuses to continue if either object is present.
func (c *OrphanedKlusterletNamespaceController) ensureNoHostedClusterOrHostedControlPlane(ctx context.Context, namespace *corev1.Namespace) (stepResult, error) {
	hostedClusters, err := listNamespaced(ctx, c.dynamicClient, HostedClustersGVR, namespace.Name)
	if err != nil {
		return stepResult{}, utils.TrackError(fmt.Errorf("list HostedClusters in %q: %w", namespace.Name, err))
	}
	hostedControlPlanes, err := listNamespaced(ctx, c.dynamicClient, hostedControlPlanesGVR, namespace.Name)
	if err != nil {
		return stepResult{}, utils.TrackError(fmt.Errorf("list HostedControlPlanes in %q: %w", namespace.Name, err))
	}

	var present []string
	for i := range hostedClusters {
		present = append(present, fmt.Sprintf("HostedCluster %s/%s", hostedClusters[i].GetNamespace(), hostedClusters[i].GetName()))
	}
	for i := range hostedControlPlanes {
		present = append(present, fmt.Sprintf("HostedControlPlane %s/%s", hostedControlPlanes[i].GetNamespace(), hostedControlPlanes[i].GetName()))
	}
	if len(present) == 0 {
		return stepResult{done: true}, nil
	}
	return stepResult{}, utils.TrackError(fmt.Errorf("REFUSING TO DELETE klusterlet namespace %q because it still has %s", namespace.Name, strings.Join(present, ", ")))
}

// ensureOrphanedKlusterletNamespaceDeleted deletes the namespace when it has
// no deletionTimestamp. A namespace that is already terminating is done so the
// ConfigurationPolicy step can run.
func (c *OrphanedKlusterletNamespaceController) ensureOrphanedKlusterletNamespaceDeleted(ctx context.Context, namespace *corev1.Namespace) (stepResult, error) {
	logger := utils.LoggerFromContext(ctx)

	if !namespace.DeletionTimestamp.IsZero() {
		return stepResult{done: true}, nil
	}

	logger.Info("deleting orphaned klusterlet namespace", "namespace", namespace.Name)
	err := c.kubeClient.CoreV1().Namespaces().Delete(ctx, namespace.Name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return stepResult{done: true}, nil
	}
	if err != nil {
		return stepResult{}, utils.TrackError(fmt.Errorf("delete namespace %q: %w", namespace.Name, err))
	}
	return stepResult{done: false, reason: "deletion issued; requeue", values: []any{"namespace", namespace.Name}}, nil
}

// ensureConfigurationPolicyFinalizersCleared removes every finalizer from
// ConfigurationPolicy objects in the namespace. The step is done when the
// ConfigurationPolicy type is gone or the namespace has none left.
func (c *OrphanedKlusterletNamespaceController) ensureConfigurationPolicyFinalizersCleared(ctx context.Context, namespace *corev1.Namespace) (stepResult, error) {
	logger := utils.LoggerFromContext(ctx)

	configurationPolicies, err := c.dynamicClient.Resource(configurationPoliciesGVR).Namespace(namespace.Name).List(ctx, metav1.ListOptions{})
	if apiGone(err) {
		return stepResult{done: true}, nil
	}
	if err != nil {
		return stepResult{}, utils.TrackError(fmt.Errorf("list ConfigurationPolicies in %q: %w", namespace.Name, err))
	}
	if len(configurationPolicies.Items) == 0 {
		return stepResult{done: true}, nil
	}

	var configurationPolicyNames []string
	for i := range configurationPolicies.Items {
		configurationPolicy := &configurationPolicies.Items[i]
		if len(configurationPolicy.GetFinalizers()) == 0 {
			continue
		}
		configurationPolicyNames = append(configurationPolicyNames, configurationPolicy.GetName())
		logger.Info("removing ConfigurationPolicy finalizers", "configurationPolicy", configurationPolicy.GetName(), "finalizers", configurationPolicy.GetFinalizers())
		updatedConfigurationPolicy := configurationPolicy.DeepCopy()
		updatedConfigurationPolicy.SetFinalizers(nil)
		_, err := c.dynamicClient.Resource(configurationPoliciesGVR).Namespace(namespace.Name).Update(ctx, updatedConfigurationPolicy, metav1.UpdateOptions{})
		if apiGone(err) {
			continue
		}
		if err != nil {
			return stepResult{}, utils.TrackError(fmt.Errorf("clear ConfigurationPolicy %q finalizers: %w", configurationPolicy.GetName(), err))
		}
	}
	if len(configurationPolicyNames) > 0 {
		return stepResult{
			done:   false,
			reason: "cleared ConfigurationPolicy finalizers; verifying on next reconcile",
			values: []any{"remaining", len(configurationPolicyNames), "names", configurationPolicyNames},
		}, nil
	}
	return stepResult{done: false, reason: "namespace is terminating", values: []any{"namespace", namespace.Name}}, nil
}

// csClusterIDFromKlusterletNamespace returns the clusters-service id when name
// is klusterlet-<csClusterID>. Other klusterlet-* names are ignored.
func csClusterIDFromKlusterletNamespace(name string) (string, bool) {
	csClusterID, ok := strings.CutPrefix(name, klusterletNamespacePrefix)
	if !ok || !isCSClusterUID(csClusterID) {
		return "", false
	}
	return csClusterID, true
}

// isCSClusterUID reports whether id is the lower-case 32-character encoding of a ksuid
// produced by internal/ocm.NewCSClusterUID.
func isCSClusterUID(csClusterID string) bool {
	if len(csClusterID) != csClusterUIDLength {
		return false
	}
	for _, character := range csClusterID {
		if !strings.ContainsRune(csClusterUIDAlphabet, character) {
			return false
		}
	}
	return true
}
