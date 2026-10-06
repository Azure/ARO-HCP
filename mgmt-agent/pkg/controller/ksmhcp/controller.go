// Copyright 2025 Microsoft Corporation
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

package ksmhcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	appsac "k8s.io/client-go/applyconfigurations/apps/v1"
	coreac "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hcpinformers "github.com/openshift/hypershift/client/informers/externalversions/hypershift/v1beta1"
	hcplisters "github.com/openshift/hypershift/client/listers/hypershift/v1beta1"
)

const (
	resourceName = "kube-state-metrics-hcp"
	labelApp     = "app.kubernetes.io/name"
	fieldManager = "mgmt-agent-ksm-hcp"

	// LabelSelector filters informers to only cache resources managed by
	// this controller. It covers the base collector and the secondary
	// cluster-scoped collector.
	LabelSelector = labelApp + " in (" + resourceName + "," + secondaryResourceName + ")"

	// serviceNetworkKubeconfigSecret is the well-known secret name created by
	// HyperShift's control-plane-operator (manifests/kas.go:KASServiceKubeconfigSecret)
	// for in-cluster access to the HCP kube-apiserver. Used by 25+ HCP components.
	serviceNetworkKubeconfigSecret = "service-network-admin-kubeconfig"
	serviceNetworkKubeconfigKey    = "kubeconfig"
)

// DefaultMonitoringAPIGroup is the ServiceMonitor API group used when none is
// configured (the OSS Prometheus operator group).
const DefaultMonitoringAPIGroup = "monitoring.coreos.com"

// AMAMonitoringAPIGroup is the ServiceMonitor API group Azure Monitor (AMA)
// discovers.
const AMAMonitoringAPIGroup = "azmonitoring.coreos.com"

// otherMonitoringGroup returns the monitoring API group that is not the given
// one, used to locate and clean up the ServiceMonitor left behind after a
// monitoringApiGroup switch.
func otherMonitoringGroup(group string) string {
	if group == AMAMonitoringAPIGroup {
		return DefaultMonitoringAPIGroup
	}
	return AMAMonitoringAPIGroup
}

// ServiceMonitorGVRForGroup returns the ServiceMonitor GroupVersionResource for
// the given monitoring API group, defaulting to monitoring.coreos.com. In AMA
// mode the group is azmonitoring.coreos.com so the KSM monitor is created as the
// type AMA discovers directly, without going through the monitor translator.
func ServiceMonitorGVRForGroup(group string) schema.GroupVersionResource {
	if group == "" {
		group = DefaultMonitoringAPIGroup
	}
	return schema.GroupVersionResource{
		Group:    group,
		Version:  "v1",
		Resource: "servicemonitors",
	}
}

// KSMHCPController watches HostedControlPlane objects and ensures a
// kube-state-metrics Deployment, Service, and ServiceMonitor exists in each
// HCP namespace to scrape customer node metrics from the HCP kube-apiserver.
type KSMHCPController struct {
	kubeClientset kubernetes.Interface
	dynamicClient dynamic.Interface
	hcpLister     hcplisters.HostedControlPlaneLister
	// namespaceLister reads the control plane namespaces, which carry the
	// Azure resource ID of the owning cluster.
	namespaceLister corelisters.NamespaceLister
	hasSynced       []cache.InformerSynced
	workqueue       workqueue.TypedRateLimitingInterface[string]
	ksmImage        string
	// monitoringAPIGroup is the API group of the ServiceMonitor the controller
	// creates (monitoring.coreos.com by default, azmonitoring.coreos.com in AMA mode).
	monitoringAPIGroup string
	// loadResourceSetCatalog returns the embedded resource set catalog. It
	// is a field so tests can inject a synthetic catalog.
	loadResourceSetCatalog func() (*resourceSetCatalog, error)
}

// NewKSMHCPController creates a new KSMHCPController.
func NewKSMHCPController(
	kubeClientset kubernetes.Interface,
	dynamicClient dynamic.Interface,
	hcpInformer hcpinformers.HostedControlPlaneInformer,
	namespaceInformer coreinformers.NamespaceInformer,
	deploymentInformer cache.SharedIndexInformer,
	serviceInformer cache.SharedIndexInformer,
	configMapInformer cache.SharedIndexInformer,
	serviceMonitorInformer cache.SharedIndexInformer,
	ksmImage string,
	monitoringAPIGroup string,
) (*KSMHCPController, error) {
	if monitoringAPIGroup == "" {
		monitoringAPIGroup = DefaultMonitoringAPIGroup
	}
	c := &KSMHCPController{
		kubeClientset:      kubeClientset,
		dynamicClient:      dynamicClient,
		hcpLister:          hcpInformer.Lister(),
		namespaceLister:    namespaceInformer.Lister(),
		monitoringAPIGroup: monitoringAPIGroup,
		hasSynced: []cache.InformerSynced{
			hcpInformer.Informer().HasSynced,
			namespaceInformer.Informer().HasSynced,
			deploymentInformer.HasSynced,
			serviceInformer.HasSynced,
			configMapInformer.HasSynced,
			serviceMonitorInformer.HasSynced,
		},
		workqueue:              workqueue.NewTypedRateLimitingQueueWithConfig(workqueue.DefaultTypedControllerRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{Name: "KSMHCP"}),
		ksmImage:               ksmImage,
		loadResourceSetCatalog: defaultResourceSetCatalog,
	}

	enqueueHCP := cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			key, err := cache.MetaNamespaceKeyFunc(obj)
			if err == nil {
				c.workqueue.Add(key)
			}
		},
		UpdateFunc: func(old, new interface{}) {
			key, err := cache.MetaNamespaceKeyFunc(new)
			if err == nil {
				c.workqueue.Add(key)
			}
		},
		DeleteFunc: func(obj interface{}) {
			key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
			if err == nil {
				c.workqueue.Add(key)
			}
		},
	}

	if _, err := hcpInformer.Informer().AddEventHandler(enqueueHCP); err != nil {
		return nil, fmt.Errorf("failed to add HCP event handler: %w", err)
	}

	if _, err := namespaceInformer.Informer().AddEventHandler(c.namespaceEventHandler()); err != nil {
		return nil, fmt.Errorf("failed to add Namespace event handler: %w", err)
	}

	enqueueOwner := cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			c.enqueueForOwner(obj)
		},
		UpdateFunc: func(old, new interface{}) {
			c.enqueueForOwner(new)
		},
		DeleteFunc: func(obj interface{}) {
			tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
			if ok {
				obj = tombstone.Obj
			}
			c.enqueueForOwner(obj)
		},
	}

	if _, err := deploymentInformer.AddEventHandler(enqueueOwner); err != nil {
		return nil, fmt.Errorf("failed to add Deployment event handler: %w", err)
	}
	if _, err := serviceInformer.AddEventHandler(enqueueOwner); err != nil {
		return nil, fmt.Errorf("failed to add Service event handler: %w", err)
	}
	if _, err := configMapInformer.AddEventHandler(enqueueOwner); err != nil {
		return nil, fmt.Errorf("failed to add ConfigMap event handler: %w", err)
	}
	if _, err := serviceMonitorInformer.AddEventHandler(enqueueOwner); err != nil {
		return nil, fmt.Errorf("failed to add ServiceMonitor event handler: %w", err)
	}

	return c, nil
}

func (c *KSMHCPController) enqueueForOwner(obj interface{}) {
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return
	}
	for _, ref := range accessor.GetOwnerReferences() {
		if ref.Kind == "HostedControlPlane" && ref.APIVersion == "hypershift.openshift.io/v1beta1" {
			c.workqueue.Add(accessor.GetNamespace() + "/" + ref.Name)
			return
		}
	}
}

// namespaceEventHandler reconciles the HostedControlPlanes of a namespace when
// its Azure resource ID annotation appears or changes. HyperShift may set the
// annotation after the HostedControlPlane exists, and the identity labels must
// follow it without waiting for an unrelated HostedControlPlane event.
func (c *KSMHCPController) namespaceEventHandler() cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if resourceIDAnnotation(obj) != "" {
				c.enqueueHCPsInNamespace(obj)
			}
		},
		UpdateFunc: func(old, new interface{}) {
			if resourceIDAnnotation(old) != resourceIDAnnotation(new) {
				c.enqueueHCPsInNamespace(new)
			}
		},
	}
}

// enqueueHCPsInNamespace enqueues every HostedControlPlane in the given
// Namespace object.
func (c *KSMHCPController) enqueueHCPsInNamespace(obj interface{}) {
	namespace, ok := obj.(*corev1.Namespace)
	if !ok {
		return
	}
	hcps, err := c.hcpLister.HostedControlPlanes(namespace.Name).List(labels.Everything())
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("failed to list HostedControlPlanes in namespace %q: %w", namespace.Name, err))
		return
	}
	for _, hcp := range hcps {
		c.workqueue.Add(hcp.Namespace + "/" + hcp.Name)
	}
}

// resourceIDAnnotation returns the Azure resource ID annotation of a Namespace
// object, or an empty string for any other object.
func resourceIDAnnotation(obj interface{}) string {
	namespace, ok := obj.(*corev1.Namespace)
	if !ok {
		return ""
	}
	return namespace.Annotations[hypershiftv1beta1.ManagedAzureResourceIDAnnotation]
}

// identityFor returns the identity of the cluster that owns hcp. It reads only
// management cluster objects: the HostedControlPlane, whose spec.clusterID
// HyperShift copies from the HostedCluster, and its control plane namespace, to
// which HyperShift propagates the Azure resource ID annotation of the
// HostedCluster. A value that is not set yet stays empty, so its label is
// omitted instead of guessed. The HCP and Namespace event handlers reconcile
// again once the value is set.
func (c *KSMHCPController) identityFor(hcp *hypershiftv1beta1.HostedControlPlane) (hcpIdentity, error) {
	identity := hcpIdentity{clusterID: strings.TrimSpace(hcp.Spec.ClusterID)}

	namespace, err := c.namespaceLister.Get(hcp.Namespace)
	if apierrors.IsNotFound(err) {
		return identity, nil
	}
	if err != nil {
		return hcpIdentity{}, fmt.Errorf("failed to get namespace %q: %w", hcp.Namespace, err)
	}
	identity.resourceID = strings.TrimSpace(namespace.Annotations[hypershiftv1beta1.ManagedAzureResourceIDAnnotation])
	return identity, nil
}

// Run starts the controller workers and blocks until the context is cancelled.
func (c *KSMHCPController) Run(ctx context.Context, workers int) error {
	defer utilruntime.HandleCrash()
	defer c.workqueue.ShutDown()

	logger := klog.FromContext(ctx)
	logger.Info("Starting KSM HCP controller")

	logger.Info("Waiting for informer caches to sync")
	if ok := cache.WaitForCacheSync(ctx.Done(), c.hasSynced...); !ok {
		return fmt.Errorf("failed to wait for caches to sync")
	}

	logger.Info("Starting workers", "count", workers)
	for i := 0; i < workers; i++ {
		go wait.UntilWithContext(ctx, c.runWorker, time.Second)
	}

	logger.Info("KSM HCP controller started")
	<-ctx.Done()
	logger.Info("Shutting down KSM HCP controller")

	return nil
}

func (c *KSMHCPController) runWorker(ctx context.Context) {
	for c.processNextWorkItem(ctx) {
	}
}

func (c *KSMHCPController) processNextWorkItem(ctx context.Context) bool {
	key, shutdown := c.workqueue.Get()
	if shutdown {
		return false
	}
	defer c.workqueue.Done(key)

	err := c.syncHandler(ctx, key)
	if err == nil {
		c.workqueue.Forget(key)
		return true
	}

	utilruntime.HandleError(fmt.Errorf("error syncing HostedControlPlane %q: %w", key, err))
	c.workqueue.AddRateLimited(key)
	return true
}

func (c *KSMHCPController) syncHandler(ctx context.Context, key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return fmt.Errorf("invalid key %q: %w", key, err)
	}

	logger := klog.FromContext(ctx).WithValues("namespace", namespace, "name", name)
	ctx = klog.NewContext(ctx, logger)

	hcp, err := c.hcpLister.HostedControlPlanes(namespace).Get(name)
	if apierrors.IsNotFound(err) {
		logger.V(4).Info("HostedControlPlane deleted, resources will be garbage collected via OwnerReference")
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get HostedControlPlane %q: %w", key, err)
	}

	if !hcp.DeletionTimestamp.IsZero() {
		logger.V(4).Info("HostedControlPlane is being deleted, letting GC clean up KSM resources")
		return nil
	}

	if !isKubeAPIServerAvailable(hcp) {
		logger.V(4).Info("KubeAPIServer not yet available, skipping until next informer event")
		return nil
	}

	return c.reconcile(ctx, hcp)
}

func (c *KSMHCPController) reconcile(ctx context.Context, hcp *hypershiftv1beta1.HostedControlPlane) error {
	logger := klog.FromContext(ctx)
	ns := hcp.Namespace

	ownerRef := metav1.OwnerReference{
		APIVersion: "hypershift.openshift.io/v1beta1",
		Kind:       "HostedControlPlane",
		Name:       hcp.Name,
		UID:        hcp.UID,
	}

	configMap := buildConfigMap(ns, ownerRef)
	if err := c.applyConfigMap(ctx, configMap); err != nil {
		return fmt.Errorf("failed to apply configmap in %s: %w", ns, err)
	}

	deployment := buildDeployment(ns, c.ksmImage, serviceNetworkKubeconfigSecret, serviceNetworkKubeconfigKey, ownerRef)
	if err := c.applyDeployment(ctx, deployment); err != nil {
		return fmt.Errorf("failed to apply deployment in %s: %w", ns, err)
	}

	service := buildService(ns, ownerRef)
	if err := c.applyService(ctx, service); err != nil {
		return fmt.Errorf("failed to apply service in %s: %w", ns, err)
	}

	// The identity is resolved after the KSM workload is applied, so that node
	// and IngressController info collection does not depend on it.
	identity, err := c.identityFor(hcp)
	if err != nil {
		return fmt.Errorf("failed to resolve identity of HostedControlPlane %s/%s: %w", ns, hcp.Name, err)
	}
	if identity.clusterID == "" || identity.resourceID == "" {
		logger.V(4).Info("HostedControlPlane identity is incomplete, omitting the missing identity labels until it is set",
			"clusterIDSet", identity.clusterID != "", "resourceIDSet", identity.resourceID != "")
	}

	serviceMonitor, err := buildServiceMonitor(ns, c.monitoringAPIGroup, ownerRef, identity)
	if err != nil {
		return fmt.Errorf("failed to build servicemonitor in %s: %w", ns, err)
	}
	if err := c.applyServiceMonitor(ctx, serviceMonitor); err != nil {
		return fmt.Errorf("failed to apply servicemonitor in %s: %w", ns, err)
	}

	if err := c.deleteStaleServiceMonitor(ctx, ns); err != nil {
		return fmt.Errorf("failed to delete stale servicemonitor in %s: %w", ns, err)
	}

	if err := c.reconcileSecondaryCollector(ctx, hcp); err != nil {
		return err
	}

	logger.Info("Reconciled KSM resources for HostedControlPlane")
	return nil
}

// reconcileSecondaryCollector renders the selected resource sets and
// applies one secondary, cluster-scoped collector. An empty selection
// removes the secondary objects. An invalid catalog is an error, never a
// deselection: the base collector above stays applied either way.
func (c *KSMHCPController) reconcileSecondaryCollector(ctx context.Context, hcp *hypershiftv1beta1.HostedControlPlane) error {
	logger := klog.FromContext(ctx)
	ns := hcp.Namespace

	ownerRef := metav1.OwnerReference{
		APIVersion: "hypershift.openshift.io/v1beta1",
		Kind:       "HostedControlPlane",
		Name:       hcp.Name,
		UID:        hcp.UID,
	}

	catalog, err := c.loadResourceSetCatalog()
	if err != nil {
		logger.Error(err, "Invalid resource set catalog; reconciling the base collector only")
		return fmt.Errorf("invalid resource set catalog: %w", err)
	}
	selected, err := catalog.Select(hcp.Spec)
	if err != nil {
		return fmt.Errorf("failed to select resource sets for HostedControlPlane %s/%s: %w", ns, hcp.Name, err)
	}

	if len(selected) == 0 {
		if err := c.deleteSecondaryResources(ctx, hcp); err != nil {
			return fmt.Errorf("failed to remove the secondary collector in %s: %w", ns, err)
		}
	} else {
		config, err := renderSecondaryCollector(selected)
		if err != nil {
			return fmt.Errorf("failed to render the secondary collector in %s: %w", ns, err)
		}

		configMap := buildSecondaryConfigMap(ns, ownerRef, config)
		if err := c.applyConfigMap(ctx, configMap); err != nil {
			return fmt.Errorf("failed to apply secondary configmap in %s: %w", ns, err)
		}
		deployment := buildSecondaryDeployment(ns, c.ksmImage, serviceNetworkKubeconfigSecret, serviceNetworkKubeconfigKey, ownerRef, config)
		if err := c.applyDeployment(ctx, deployment); err != nil {
			return fmt.Errorf("failed to apply secondary deployment in %s: %w", ns, err)
		}
		service := buildSecondaryService(ns, ownerRef)
		if err := c.applyService(ctx, service); err != nil {
			return fmt.Errorf("failed to apply secondary service in %s: %w", ns, err)
		}
		serviceMonitor, err := buildSecondaryServiceMonitor(ns, c.monitoringAPIGroup, ownerRef, config)
		if err != nil {
			return fmt.Errorf("failed to build secondary servicemonitor in %s: %w", ns, err)
		}
		if err := c.applyServiceMonitor(ctx, serviceMonitor); err != nil {
			return fmt.Errorf("failed to apply secondary servicemonitor in %s: %w", ns, err)
		}
	}

	if err := c.deleteStaleSecondaryServiceMonitor(ctx, ns); err != nil {
		return fmt.Errorf("failed to delete stale secondary servicemonitor in %s: %w", ns, err)
	}
	return nil
}

// deleteSecondaryResources removes the secondary collector objects on an
// empty selection. It deletes only objects this HostedControlPlane owns.
// It uses the observed object UID as a delete precondition, so a foreign
// object under a reserved name survives.
func (c *KSMHCPController) deleteSecondaryResources(ctx context.Context, hcp *hypershiftv1beta1.HostedControlPlane) error {
	logger := klog.FromContext(ctx)
	ns := hcp.Namespace

	deployment, err := c.kubeClientset.AppsV1().Deployments(ns).Get(ctx, secondaryResourceName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("failed to get secondary deployment in %s: %w", ns, err)
	case ownedByHCP(deployment, hcp.UID):
		if err := c.kubeClientset.AppsV1().Deployments(ns).Delete(ctx, secondaryResourceName, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: ptr.To(deployment.UID)},
		}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete secondary deployment in %s: %w", ns, err)
		}
	default:
		logger.Info("Secondary deployment has a foreign owner; leaving it in place", "namespace", ns, "name", secondaryResourceName)
	}

	service, err := c.kubeClientset.CoreV1().Services(ns).Get(ctx, secondaryResourceName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("failed to get secondary service in %s: %w", ns, err)
	case ownedByHCP(service, hcp.UID):
		if err := c.kubeClientset.CoreV1().Services(ns).Delete(ctx, secondaryResourceName, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: ptr.To(service.UID)},
		}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete secondary service in %s: %w", ns, err)
		}
	default:
		logger.Info("Secondary service has a foreign owner; leaving it in place", "namespace", ns, "name", secondaryResourceName)
	}

	configMap, err := c.kubeClientset.CoreV1().ConfigMaps(ns).Get(ctx, secondaryConfigMapName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("failed to get secondary configmap in %s: %w", ns, err)
	case ownedByHCP(configMap, hcp.UID):
		if err := c.kubeClientset.CoreV1().ConfigMaps(ns).Delete(ctx, secondaryConfigMapName, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: ptr.To(configMap.UID)},
		}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete secondary configmap in %s: %w", ns, err)
		}
	default:
		logger.Info("Secondary configmap has a foreign owner; leaving it in place", "namespace", ns, "name", secondaryConfigMapName)
	}

	monitor, err := c.dynamicClient.Resource(ServiceMonitorGVRForGroup(c.monitoringAPIGroup)).Namespace(ns).Get(ctx, secondaryResourceName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
	case err != nil:
		return fmt.Errorf("failed to get secondary servicemonitor in %s: %w", ns, err)
	case ownedByHCP(monitor, hcp.UID):
		if err := c.dynamicClient.Resource(ServiceMonitorGVRForGroup(c.monitoringAPIGroup)).Namespace(ns).Delete(ctx, secondaryResourceName, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: ptr.To(monitor.GetUID())},
		}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete secondary servicemonitor in %s: %w", ns, err)
		}
	default:
		logger.Info("Secondary servicemonitor has a foreign owner; leaving it in place", "namespace", ns, "name", secondaryResourceName)
	}
	return nil
}

// ownedByHCP reports whether obj carries an owner reference to the
// HostedControlPlane with the given UID.
func ownedByHCP(obj metav1.Object, hcpUID types.UID) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.APIVersion == "hypershift.openshift.io/v1beta1" && ref.Kind == "HostedControlPlane" && ref.UID == hcpUID {
			return true
		}
	}
	return false
}

// deleteStaleServiceMonitor removes the kube-state-metrics ServiceMonitor from
// the *other* monitoring API group. When monitoringApiGroup is switched (e.g.
// OSS monitoring.coreos.com -> AMA azmonitoring.coreos.com), the monitor
// previously created in the old group is HCP-owned and would otherwise linger
// until the HCP is deleted. Leaving it in place would also let the monitor
// translator pick it up and translate it into the AMA group, colliding on the
// same name/namespace with the monitor this controller now creates directly.
// Deleting it keeps a single active ServiceMonitor per HCP.
func (c *KSMHCPController) deleteStaleServiceMonitor(ctx context.Context, namespace string) error {
	staleGVR := ServiceMonitorGVRForGroup(otherMonitoringGroup(c.monitoringAPIGroup))
	err := c.dynamicClient.Resource(staleGVR).Namespace(namespace).Delete(ctx, resourceName, metav1.DeleteOptions{})
	switch {
	case err == nil:
		klog.FromContext(ctx).V(4).Info("Deleted stale ServiceMonitor from previous monitoring API group", "group", staleGVR.Group)
		return nil
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		// Nothing to clean up, or the other group's CRD is not installed on this
		// cluster (e.g. azmonitoring is absent on a pure-OSS management cluster).
		return nil
	default:
		return err
	}
}

// deleteStaleSecondaryServiceMonitor removes the secondary collector's
// ServiceMonitor from the *other* monitoring API group after a switch. It
// matches the base cleanup: it deletes by name, without an owner check.
// See deleteStaleServiceMonitor for the rationale.
func (c *KSMHCPController) deleteStaleSecondaryServiceMonitor(ctx context.Context, namespace string) error {
	staleGVR := ServiceMonitorGVRForGroup(otherMonitoringGroup(c.monitoringAPIGroup))
	err := c.dynamicClient.Resource(staleGVR).Namespace(namespace).Delete(ctx, secondaryResourceName, metav1.DeleteOptions{})
	switch {
	case err == nil:
		klog.FromContext(ctx).V(4).Info("Deleted stale secondary ServiceMonitor from previous monitoring API group", "group", staleGVR.Group)
		return nil
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		return nil
	default:
		return err
	}
}

func (c *KSMHCPController) applyDeployment(ctx context.Context, desired *appsac.DeploymentApplyConfiguration) error {
	_, err := c.kubeClientset.AppsV1().Deployments(*desired.Namespace).Apply(
		ctx, desired, metav1.ApplyOptions{FieldManager: fieldManager, Force: true},
	)
	return err
}

func (c *KSMHCPController) applyConfigMap(ctx context.Context, desired *coreac.ConfigMapApplyConfiguration) error {
	_, err := c.kubeClientset.CoreV1().ConfigMaps(*desired.Namespace).Apply(
		ctx, desired, metav1.ApplyOptions{FieldManager: fieldManager, Force: true},
	)
	return err
}

func (c *KSMHCPController) applyService(ctx context.Context, desired *coreac.ServiceApplyConfiguration) error {
	_, err := c.kubeClientset.CoreV1().Services(*desired.Namespace).Apply(
		ctx, desired, metav1.ApplyOptions{FieldManager: fieldManager, Force: true},
	)
	return err
}

func (c *KSMHCPController) applyServiceMonitor(ctx context.Context, desired *unstructured.Unstructured) error {
	data, err := json.Marshal(desired)
	if err != nil {
		return fmt.Errorf("failed to marshal servicemonitor: %w", err)
	}
	_, err = c.dynamicClient.Resource(ServiceMonitorGVRForGroup(c.monitoringAPIGroup)).Namespace(desired.GetNamespace()).Patch(
		ctx, desired.GetName(), types.ApplyPatchType, data,
		metav1.PatchOptions{FieldManager: fieldManager, Force: ptr.To(true)},
	)
	return err
}

func isKubeAPIServerAvailable(hcp *hypershiftv1beta1.HostedControlPlane) bool {
	for _, c := range hcp.Status.Conditions {
		if c.Type == "KubeAPIServerAvailable" {
			return c.Status == metav1.ConditionTrue
		}
	}
	return false
}
