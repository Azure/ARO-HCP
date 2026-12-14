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
	"regexp"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/yaml"

	"github.com/Azure/ARO-Tools/testutil"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hcplisters "github.com/openshift/hypershift/client/listers/hypershift/v1beta1"
)

const (
	testClusterID  = "2a6d7c3e-9f1b-4c5d-8e7f-0a1b2c3d4e5f"
	testResourceID = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/test-hcp"
)

// conditionFamilyRegex is the relabeling regex that selects the
// IngressController condition families.
const conditionFamilyRegex = "(ingresscontroller_available|ingresscontroller_load_balancer_ready|ingresscontroller_dns_ready|ingresscontroller_deployment_available|ingresscontroller_degraded)"

// baseMetricRelabelings returns the metric relabelings that every KSM
// ServiceMonitor carries, independent of the cluster identity.
func baseMetricRelabelings(namespace string) []monitoringv1.RelabelConfig {
	return []monitoringv1.RelabelConfig{
		{
			TargetLabel: "hostedcontrolplane",
			Replacement: ptr.To(namespace),
			Action:      "replace",
		},
		{
			SourceLabels: []monitoringv1.LabelName{"exported_namespace"},
			TargetLabel:  "namespace",
			Regex:        "(.+)",
			Action:       "replace",
		},
	}
}

// identityRelabeling returns the metric relabeling that sets the given label on
// the IngressController condition families.
func identityRelabeling(label, value string) monitoringv1.RelabelConfig {
	return monitoringv1.RelabelConfig{
		SourceLabels: []monitoringv1.LabelName{"__name__"},
		Regex:        conditionFamilyRegex,
		TargetLabel:  label,
		Replacement:  ptr.To(value),
		Action:       "replace",
	}
}

func newTestHCP(namespace, name, clusterID string) *hypershiftv1beta1.HostedControlPlane {
	return &hypershiftv1beta1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
			UID:       types.UID("uid-" + name),
		},
		Spec: hypershiftv1beta1.HostedControlPlaneSpec{
			ClusterID: clusterID,
		},
		Status: hypershiftv1beta1.HostedControlPlaneStatus{
			Conditions: []metav1.Condition{
				{Type: "KubeAPIServerAvailable", Status: metav1.ConditionTrue},
			},
		},
	}
}

func newTestNamespace(name, resourceID string) *corev1.Namespace {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if resourceID != "" {
		ns.Annotations = map[string]string{hypershiftv1beta1.ManagedAzureResourceIDAnnotation: resourceID}
	}
	return ns
}

// newTestController returns a controller backed by the given HostedControlPlanes
// and Namespaces. ServiceMonitor applies are recorded in the returned map, keyed
// by "<api group>/<namespace>".
func newTestController(t *testing.T, monitoringAPIGroup string, hcps []*hypershiftv1beta1.HostedControlPlane, namespaces []*corev1.Namespace) (*KSMHCPController, *kubefake.Clientset, map[string]*monitoringv1.ServiceMonitor) {
	t.Helper()

	hcpIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, hcp := range hcps {
		if err := hcpIndexer.Add(hcp); err != nil {
			t.Fatalf("failed to add HostedControlPlane %s/%s to the indexer: %v", hcp.Namespace, hcp.Name, err)
		}
	}
	namespaceIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, ns := range namespaces {
		if err := namespaceIndexer.Add(ns); err != nil {
			t.Fatalf("failed to add Namespace %s to the indexer: %v", ns.Name, err)
		}
	}

	applied := map[string]*monitoringv1.ServiceMonitor{}
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		ServiceMonitorGVRForGroup(DefaultMonitoringAPIGroup): "ServiceMonitorList",
		ServiceMonitorGVRForGroup(AMAMonitoringAPIGroup):     "ServiceMonitorList",
	})
	dc.PrependReactor("patch", "servicemonitors", func(action clienttesting.Action) (bool, runtime.Object, error) {
		patch, ok := action.(clienttesting.PatchAction)
		if !ok || patch.GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}
		sm := &monitoringv1.ServiceMonitor{}
		if err := json.Unmarshal(patch.GetPatch(), sm); err != nil {
			return true, nil, err
		}
		applied[patch.GetResource().Group+"/"+patch.GetNamespace()] = sm
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(patch.GetPatch(), &obj.Object); err != nil {
			return true, nil, err
		}
		return true, obj, nil
	})

	kc := kubefake.NewClientset()
	c := &KSMHCPController{
		kubeClientset:      kc,
		dynamicClient:      dc,
		hcpLister:          hcplisters.NewHostedControlPlaneLister(hcpIndexer),
		namespaceLister:    corelisters.NewNamespaceLister(namespaceIndexer),
		workqueue:          workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
		ksmImage:           "mcr.microsoft.com/oss/v2/kubernetes/kube-state-metrics@sha256:abc",
		monitoringAPIGroup: monitoringAPIGroup,
	}
	t.Cleanup(c.workqueue.ShutDown)
	return c, kc, applied
}

func TestIsKubeAPIServerAvailable(t *testing.T) {
	tests := []struct {
		name       string
		conditions []metav1.Condition
		want       bool
	}{
		{
			name: "HCP ready with KubeAPIServer available",
			conditions: []metav1.Condition{
				{Type: "EtcdAvailable", Status: metav1.ConditionTrue},
				{Type: "KubeAPIServerAvailable", Status: metav1.ConditionTrue},
				{Type: "Available", Status: metav1.ConditionTrue},
			},
			want: true,
		},
		{
			name: "HCP provisioning, KubeAPIServer not yet available",
			conditions: []metav1.Condition{
				{Type: "EtcdAvailable", Status: metav1.ConditionTrue},
				{Type: "KubeAPIServerAvailable", Status: metav1.ConditionFalse},
			},
			want: false,
		},
		{
			name: "HCP early provisioning, no KubeAPIServer condition yet",
			conditions: []metav1.Condition{
				{Type: "InfrastructureReady", Status: metav1.ConditionTrue},
			},
			want: false,
		},
		{
			name: "empty status, freshly created HCP",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hcp := &hypershiftv1beta1.HostedControlPlane{
				Status: hypershiftv1beta1.HostedControlPlaneStatus{
					Conditions: tt.conditions,
				},
			}
			if got := isKubeAPIServerAvailable(hcp); got != tt.want {
				t.Errorf("isKubeAPIServerAvailable() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildConfigMap(t *testing.T) {
	cm := buildConfigMap("ocm-arohcppers-abc123-xyz", metav1.OwnerReference{
		APIVersion: "hypershift.openshift.io/v1beta1",
		Kind:       "HostedControlPlane",
		Name:       "test-hcp",
		UID:        "uid-123",
	})

	testutil.CompareWithFixture(t, cm)
}

func TestBuildDeployment(t *testing.T) {
	dep := buildDeployment(
		"ocm-arohcppers-abc123-xyz",
		"mcr.microsoft.com/oss/v2/kubernetes/kube-state-metrics@sha256:abc",
		serviceNetworkKubeconfigSecret,
		serviceNetworkKubeconfigKey,
		metav1.OwnerReference{
			APIVersion: "hypershift.openshift.io/v1beta1",
			Kind:       "HostedControlPlane",
			Name:       "test-hcp",
			UID:        "uid-123",
		},
	)

	testutil.CompareWithFixture(t, dep)
}

func TestBuildService(t *testing.T) {
	svc := buildService("ocm-arohcppers-abc123-xyz", metav1.OwnerReference{
		APIVersion: "hypershift.openshift.io/v1beta1",
		Kind:       "HostedControlPlane",
		Name:       "test-hcp",
		UID:        "uid-123",
	})

	testutil.CompareWithFixture(t, svc)
}

func TestBuildServiceMonitor(t *testing.T) {
	sm, err := buildServiceMonitor("ocm-arohcppers-abc123-xyz", DefaultMonitoringAPIGroup, metav1.OwnerReference{
		APIVersion: "hypershift.openshift.io/v1beta1",
		Kind:       "HostedControlPlane",
		Name:       "test-hcp",
		UID:        "uid-123",
	}, hcpIdentity{clusterID: testClusterID, resourceID: testResourceID})
	if err != nil {
		t.Fatalf("buildServiceMonitor() error: %v", err)
	}

	testutil.CompareWithFixture(t, sm)
}

// TestBuildServiceMonitorAMAGroup verifies that in AMA mode the KSM monitor is
// emitted directly as the azmonitoring.coreos.com type AMA discovers, so it does
// not have to be created as monitoring.coreos.com and translated (which would
// duplicate the microsoft_metrics_include_label relabel rule), and that it
// carries the same metric relabelings as the monitoring.coreos.com monitor.
func TestBuildServiceMonitorAMAGroup(t *testing.T) {
	const amaGroup = "azmonitoring.coreos.com"
	ownerRef := metav1.OwnerReference{
		APIVersion: "hypershift.openshift.io/v1beta1",
		Kind:       "HostedControlPlane",
		Name:       "test-hcp",
		UID:        "uid-123",
	}
	identity := hcpIdentity{clusterID: testClusterID, resourceID: testResourceID}
	sm, err := buildServiceMonitor("ocm-arohcppers-abc123-xyz", amaGroup, ownerRef, identity)
	if err != nil {
		t.Fatalf("buildServiceMonitor() error: %v", err)
	}

	if got, want := sm.GetAPIVersion(), amaGroup+"/v1"; got != want {
		t.Errorf("apiVersion = %q, want %q", got, want)
	}
	if got, want := ServiceMonitorGVRForGroup(amaGroup).Group, amaGroup; got != want {
		t.Errorf("ServiceMonitorGVRForGroup group = %q, want %q", got, want)
	}

	ossSM, err := buildServiceMonitor("ocm-arohcppers-abc123-xyz", DefaultMonitoringAPIGroup, ownerRef, identity)
	if err != nil {
		t.Fatalf("buildServiceMonitor() error: %v", err)
	}
	if diff := cmp.Diff(ossSM.Object["spec"], sm.Object["spec"]); diff != "" {
		t.Errorf("AMA and OSS ServiceMonitor specs differ (-oss +ama):\n%s", diff)
	}
}

// crsConfig mirrors the parts of the kube-state-metrics custom resource state
// configuration that customResourceStateConfig uses. It is decoded strictly, so
// a misspelled key fails the test instead of being ignored.
type crsConfig struct {
	Spec struct {
		Resources []struct {
			GroupVersionKind struct {
				Group   string `json:"group"`
				Kind    string `json:"kind"`
				Version string `json:"version"`
			} `json:"groupVersionKind"`
			MetricNamePrefix string              `json:"metricNamePrefix"`
			LabelsFromPath   map[string][]string `json:"labelsFromPath"`
			Metrics          []struct {
				Name string `json:"name"`
				Help string `json:"help"`
				Each struct {
					Type string `json:"type"`
					Info *struct {
						LabelsFromPath map[string][]string `json:"labelsFromPath"`
					} `json:"info"`
					StateSet *struct {
						Path      []string `json:"path"`
						LabelName string   `json:"labelName"`
						List      []string `json:"list"`
					} `json:"stateSet"`
				} `json:"each"`
			} `json:"metrics"`
		} `json:"resources"`
	} `json:"spec"`
}

// TestConditionMetricsMatchStateSets verifies that
// ingressControllerConditionMetrics, from which the kube-state-metrics
// allowlist and the identity relabelings are built, lists exactly the StateSet
// families of customResourceStateConfig. The TestBuildConfigMap fixture pins
// the content of the configuration, but the ConfigMap, Deployment and
// ServiceMonitor fixtures are regenerated independently, so they cannot detect
// a StateSet that is missing from the allowlist and the relabelings. Selecting
// each condition by its type and emitting no series for an absent condition
// are behaviors of kube-state-metrics, which this module does not depend on.
func TestConditionMetricsMatchStateSets(t *testing.T) {
	var cfg crsConfig
	if err := yaml.UnmarshalStrict([]byte(customResourceStateConfig), &cfg); err != nil {
		t.Fatalf("failed to decode the custom resource state config: %v", err)
	}
	var stateSetFamilies []string
	for _, resource := range cfg.Spec.Resources {
		for _, m := range resource.Metrics {
			if m.Each.Type == "StateSet" {
				stateSetFamilies = append(stateSetFamilies, resource.MetricNamePrefix+"_"+m.Name)
			}
		}
	}
	if diff := cmp.Diff(ingressControllerConditionMetrics, stateSetFamilies); diff != "" {
		t.Errorf("ingressControllerConditionMetrics does not match the StateSet families of the custom resource state config (-want +got):\n%s", diff)
	}
}

// TestIdentityRelabelConfigs verifies which identity relabelings are emitted
// for complete, partial and missing identities, and that applying them the
// way Prometheus does sets the exact identity values on the condition families
// only.
func TestIdentityRelabelConfigs(t *testing.T) {
	tests := []struct {
		name     string
		identity hcpIdentity
		want     []monitoringv1.RelabelConfig
	}{
		{
			name:     "complete identity",
			identity: hcpIdentity{clusterID: testClusterID, resourceID: testResourceID},
			want: []monitoringv1.RelabelConfig{
				identityRelabeling("_id", testClusterID),
				identityRelabeling("resource_id", testResourceID),
			},
		},
		{
			name:     "cluster ID only",
			identity: hcpIdentity{clusterID: testClusterID},
			want:     []monitoringv1.RelabelConfig{identityRelabeling("_id", testClusterID)},
		},
		{
			name:     "resource ID only",
			identity: hcpIdentity{resourceID: testResourceID},
			want:     []monitoringv1.RelabelConfig{identityRelabeling("resource_id", testResourceID)},
		},
		{
			name: "missing identity",
		},
		{
			name:     "dollar signs are escaped",
			identity: hcpIdentity{clusterID: "id-$1-${2}"},
			want:     []monitoringv1.RelabelConfig{identityRelabeling("_id", "id-$$1-$${2}")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := identityRelabelConfigs(tt.identity)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Fatalf("identityRelabelConfigs() mismatch (-want +got):\n%s", diff)
			}

			wantValues := map[string]string{"_id": tt.identity.clusterID, "resource_id": tt.identity.resourceID}
			for _, rc := range got {
				// Prometheus anchors the regex and expands the replacement
				// with the match of the joined source label values.
				re := regexp.MustCompile("^(?s:" + rc.Regex + ")$")
				for _, family := range ingressControllerConditionMetrics {
					match := re.FindStringSubmatchIndex(family)
					if match == nil {
						t.Errorf("%s relabeling does not match %q", rc.TargetLabel, family)
						continue
					}
					if got := string(re.ExpandString(nil, *rc.Replacement, family, match)); got != wantValues[rc.TargetLabel] {
						t.Errorf("%s relabeling sets %q on %q, want %q", rc.TargetLabel, got, family, wantValues[rc.TargetLabel])
					}
				}
				for _, family := range []string{"ingresscontroller_info", "kube_node_info", "kube_node_status_condition", "kube_node_spec_unschedulable", "up", "ingresscontroller_available_total"} {
					if re.MatchString(family) {
						t.Errorf("%s relabeling unexpectedly matches %q", rc.TargetLabel, family)
					}
				}
			}
		})
	}
}

// TestSyncHandlerIdentity verifies that each HostedControlPlane gets a
// ServiceMonitor with its own identity, read from the HostedControlPlane and
// its namespace, in both monitoring API groups; that a missing identity omits
// the identity labels; and that the KSM workload is applied either way.
func TestSyncHandlerIdentity(t *testing.T) {
	const (
		namespaceA  = "ocm-arohcppers-1111aaaa-cluster-a"
		namespaceB  = "ocm-arohcppers-2222bbbb-cluster-b"
		namespaceC  = "ocm-arohcppers-3333cccc-cluster-c"
		namespaceD  = "ocm-arohcppers-4444dddd-cluster-d"
		clusterIDA  = "0b4a1f6e-1111-4c1d-9a1e-aaaaaaaaaaaa"
		clusterIDB  = "7c2e9d3a-2222-4b5f-8e2d-bbbbbbbbbbbb"
		clusterIDD  = "5d3f0e4b-4444-4a6e-9f3c-dddddddddddd"
		resourceIDA = "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg-a/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-a"
		resourceIDB = "/subscriptions/00000000-0000-0000-0000-00000000000b/resourceGroups/rg-b/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-b"
	)
	hcps := []*hypershiftv1beta1.HostedControlPlane{
		newTestHCP(namespaceA, "cluster-a", clusterIDA),
		newTestHCP(namespaceB, "cluster-b", clusterIDB),
		// Neither the cluster ID nor the resource ID annotation is set yet.
		newTestHCP(namespaceC, "cluster-c", ""),
		// The resource ID annotation has not been propagated yet.
		newTestHCP(namespaceD, "cluster-d", clusterIDD),
	}
	namespaces := []*corev1.Namespace{
		newTestNamespace(namespaceA, resourceIDA),
		newTestNamespace(namespaceB, resourceIDB),
		newTestNamespace(namespaceC, ""),
		newTestNamespace(namespaceD, ""),
	}
	want := map[string][]monitoringv1.RelabelConfig{
		namespaceA: append(baseMetricRelabelings(namespaceA),
			identityRelabeling("_id", clusterIDA),
			identityRelabeling("resource_id", resourceIDA),
		),
		namespaceB: append(baseMetricRelabelings(namespaceB),
			identityRelabeling("_id", clusterIDB),
			identityRelabeling("resource_id", resourceIDB),
		),
		namespaceC: baseMetricRelabelings(namespaceC),
		namespaceD: append(baseMetricRelabelings(namespaceD),
			identityRelabeling("_id", clusterIDD),
		),
	}

	for _, group := range []string{DefaultMonitoringAPIGroup, AMAMonitoringAPIGroup} {
		t.Run(group, func(t *testing.T) {
			ctx := context.Background()
			c, kc, applied := newTestController(t, group, hcps, namespaces)
			for _, hcp := range hcps {
				if err := c.syncHandler(ctx, hcp.Namespace+"/"+hcp.Name); err != nil {
					t.Fatalf("syncHandler(%s/%s) error: %v", hcp.Namespace, hcp.Name, err)
				}
			}

			for _, hcp := range hcps {
				sm, ok := applied[group+"/"+hcp.Namespace]
				if !ok {
					t.Errorf("no %s ServiceMonitor was applied in %s", group, hcp.Namespace)
					continue
				}
				if len(sm.Spec.Endpoints) != 1 {
					t.Errorf("ServiceMonitor in %s has %d endpoints, want 1", hcp.Namespace, len(sm.Spec.Endpoints))
					continue
				}
				if diff := cmp.Diff(want[hcp.Namespace], sm.Spec.Endpoints[0].MetricRelabelConfigs); diff != "" {
					t.Errorf("ServiceMonitor in %s metric relabelings mismatch (-want +got):\n%s", hcp.Namespace, diff)
				}

				// Node and IngressController info collection does not depend
				// on the identity.
				if _, err := kc.AppsV1().Deployments(hcp.Namespace).Get(ctx, resourceName, metav1.GetOptions{}); err != nil {
					t.Errorf("KSM Deployment was not applied in %s: %v", hcp.Namespace, err)
				}
				if _, err := kc.CoreV1().ConfigMaps(hcp.Namespace).Get(ctx, configMapName, metav1.GetOptions{}); err != nil {
					t.Errorf("KSM ConfigMap was not applied in %s: %v", hcp.Namespace, err)
				}
			}
			if len(applied) != len(hcps) {
				t.Errorf("got %d applied ServiceMonitors, want %d", len(applied), len(hcps))
			}
		})
	}
}

// TestNamespaceEventHandler verifies that the HostedControlPlanes of a namespace
// are reconciled when its Azure resource ID annotation appears, changes or is
// removed, and not on unrelated namespace changes.
func TestNamespaceEventHandler(t *testing.T) {
	const namespace = "ocm-arohcppers-1111aaaa-cluster-a"
	hcps := []*hypershiftv1beta1.HostedControlPlane{
		newTestHCP(namespace, "cluster-a", testClusterID),
		newTestHCP("ocm-arohcppers-2222bbbb-cluster-b", "cluster-b", ""),
	}
	withLabel := func(ns *corev1.Namespace) *corev1.Namespace {
		ns.Labels = map[string]string{"example.com/unrelated": "true"}
		return ns
	}

	tests := []struct {
		name   string
		update bool
		old    *corev1.Namespace
		new    *corev1.Namespace
		want   []string
	}{
		{
			name: "add with resource ID",
			new:  newTestNamespace(namespace, testResourceID),
			want: []string{namespace + "/cluster-a"},
		},
		{
			name: "add without resource ID",
			new:  newTestNamespace(namespace, ""),
		},
		{
			name:   "resource ID set",
			update: true,
			old:    newTestNamespace(namespace, ""),
			new:    newTestNamespace(namespace, testResourceID),
			want:   []string{namespace + "/cluster-a"},
		},
		{
			name:   "resource ID changed",
			update: true,
			old:    newTestNamespace(namespace, testResourceID+"-old"),
			new:    newTestNamespace(namespace, testResourceID),
			want:   []string{namespace + "/cluster-a"},
		},
		{
			name:   "resource ID removed",
			update: true,
			old:    newTestNamespace(namespace, testResourceID),
			new:    newTestNamespace(namespace, ""),
			want:   []string{namespace + "/cluster-a"},
		},
		{
			name:   "unrelated change",
			update: true,
			old:    newTestNamespace(namespace, testResourceID),
			new:    withLabel(newTestNamespace(namespace, testResourceID)),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _, _ := newTestController(t, DefaultMonitoringAPIGroup, hcps, nil)
			handler := c.namespaceEventHandler()
			if tt.update {
				handler.OnUpdate(tt.old, tt.new)
			} else {
				handler.OnAdd(tt.new, false)
			}

			var got []string
			for c.workqueue.Len() > 0 {
				key, _ := c.workqueue.Get()
				got = append(got, key)
				c.workqueue.Done(key)
			}
			slices.Sort(got)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("enqueued keys mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestDeleteStaleServiceMonitor verifies that when the controller runs in AMA
// mode it removes the leftover monitoring.coreos.com kube-state-metrics monitor
// created before the monitoringApiGroup switch, so only a single active monitor
// remains and the translator does not collide with it.
func TestDeleteStaleServiceMonitor(t *testing.T) {
	ossGVR := ServiceMonitorGVRForGroup(DefaultMonitoringAPIGroup)
	gvrToListKind := map[schema.GroupVersionResource]string{
		ossGVR: "ServiceMonitorList",
		ServiceMonitorGVRForGroup(AMAMonitoringAPIGroup): "ServiceMonitorList",
	}

	stale := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": DefaultMonitoringAPIGroup + "/v1",
		"kind":       "ServiceMonitor",
		"metadata": map[string]any{
			"name":      resourceName,
			"namespace": "ocm-test",
		},
	}}

	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, stale)
	c := &KSMHCPController{dynamicClient: dc, monitoringAPIGroup: AMAMonitoringAPIGroup}

	if err := c.deleteStaleServiceMonitor(context.Background(), "ocm-test"); err != nil {
		t.Fatalf("deleteStaleServiceMonitor() error: %v", err)
	}

	_, err := dc.Resource(ossGVR).Namespace("ocm-test").Get(context.Background(), resourceName, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected stale monitor to be deleted, got err %v", err)
	}

	// Idempotent: deleting again when nothing is left is not an error.
	if err := c.deleteStaleServiceMonitor(context.Background(), "ocm-test"); err != nil {
		t.Errorf("deleteStaleServiceMonitor() second call error: %v", err)
	}
}
