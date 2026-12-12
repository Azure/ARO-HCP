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
	"strings"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsac "k8s.io/client-go/applyconfigurations/apps/v1"
	coreac "k8s.io/client-go/applyconfigurations/core/v1"
	metaac "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/utils/ptr"
)

const configMapName = resourceName + "-crs-config"

// Alerts to create based on the ingresscontroller_info metric:
//
//	absent(ingresscontroller_info{name="default"}) for 10m => default ingress missing
//	ingresscontroller_info{name="default",endpoint_publishing_strategy_type!="LoadBalancerService"} for 10m => unexpected endpointPublishingStrategy
//	ingresscontroller_info{name="default",dns_management_policy!="Managed"} for 10m => unexpected dnsManagementPolicy
//
// The condition StateSets select each IngressController status condition by
// its type, not by its position in the list. A present condition yields one
// series per state in list, 1 for the observed status and 0 for the others. An
// absent condition yields no series, so it is never reported as False.
const customResourceStateConfig = `spec:
  resources:
  - groupVersionKind:
      group: operator.openshift.io
      kind: IngressController
      version: v1
    metricNamePrefix: ingresscontroller
    labelsFromPath:
      name: [metadata, name]
      namespace: [metadata, namespace]
    metrics:
    - name: "info"
      help: "IngressController configuration"
      each:
        type: Info
        info:
          labelsFromPath:
            default_certificate_name: [spec, defaultCertificate, name]
            endpoint_publishing_strategy_type: [spec, endpointPublishingStrategy, type]
            dns_management_policy: [spec, endpointPublishingStrategy, loadBalancer, dnsManagementPolicy]
            load_balancer_scope: [spec, endpointPublishingStrategy, loadBalancer, scope]
    - name: "available"
      help: "IngressController Available condition"
      each:
        type: StateSet
        stateSet:
          path: [status, conditions, "[type=Available]", status]
          labelName: status
          list: ["True", "False", "Unknown"]
    - name: "load_balancer_ready"
      help: "IngressController LoadBalancerReady condition"
      each:
        type: StateSet
        stateSet:
          path: [status, conditions, "[type=LoadBalancerReady]", status]
          labelName: status
          list: ["True", "False", "Unknown"]
    - name: "dns_ready"
      help: "IngressController DNSReady condition"
      each:
        type: StateSet
        stateSet:
          path: [status, conditions, "[type=DNSReady]", status]
          labelName: status
          list: ["True", "False", "Unknown"]
    - name: "deployment_available"
      help: "IngressController DeploymentAvailable condition"
      each:
        type: StateSet
        stateSet:
          path: [status, conditions, "[type=DeploymentAvailable]", status]
          labelName: status
          list: ["True", "False", "Unknown"]
    - name: "degraded"
      help: "IngressController Degraded condition"
      each:
        type: StateSet
        stateSet:
          path: [status, conditions, "[type=Degraded]", status]
          labelName: status
          list: ["True", "False", "Unknown"]
`

// ingressControllerConditionMetrics are the metric families produced by the
// condition StateSets in customResourceStateConfig. They are added to the
// kube-state-metrics allowlist, and they are the only families that receive
// the identity labels of the owning cluster at scrape time.
var ingressControllerConditionMetrics = []string{
	"ingresscontroller_available",
	"ingresscontroller_load_balancer_ready",
	"ingresscontroller_dns_ready",
	"ingresscontroller_deployment_available",
	"ingresscontroller_degraded",
}

// metricAllowlist returns the value of the kube-state-metrics
// --metric-allowlist flag.
func metricAllowlist() string {
	allowlist := []string{
		"kube_node_status_condition",
		"kube_node_info",
		"ingresscontroller_info",
		"kube_node_spec_unschedulable",
	}
	return strings.Join(append(allowlist, ingressControllerConditionMetrics...), ",")
}

// hcpIdentity identifies the cluster that owns a HostedControlPlane. It is read
// only from management cluster objects, never from the hosted cluster. An empty
// field means that the value is not known yet.
type hcpIdentity struct {
	// clusterID is the HostedControlPlane spec.clusterID, which HyperShift
	// copies from the HostedCluster spec.clusterID. It is exported as the _id
	// label, like on the hostedClusterAPI_* series of the management cluster
	// kube-state-metrics.
	clusterID string
	// resourceID is the Azure resource ID annotation that HyperShift
	// propagates from the HostedCluster to the control plane namespace. It is
	// exported as the resource_id label, like on the hostedClusterAPI_* series.
	resourceID string
}

// identityRelabelConfigs returns the metric relabelings that add the identity
// labels to the IngressController condition families. Other families keep
// their labels unchanged. A label whose value is not known is omitted rather
// than set to a guessed value.
func identityRelabelConfigs(identity hcpIdentity) []monitoringv1.RelabelConfig {
	// Prometheus anchors relabeling regexes, so this only matches the exact
	// family names. The names contain no regex metacharacters.
	conditionMetricsRegex := "(" + strings.Join(ingressControllerConditionMetrics, "|") + ")"

	var relabelings []monitoringv1.RelabelConfig
	for _, label := range []struct{ name, value string }{
		{name: "_id", value: identity.clusterID},
		{name: "resource_id", value: identity.resourceID},
	} {
		if label.value == "" {
			continue
		}
		relabelings = append(relabelings, monitoringv1.RelabelConfig{
			SourceLabels: []monitoringv1.LabelName{"__name__"},
			Regex:        conditionMetricsRegex,
			TargetLabel:  label.name,
			// Prometheus expands "$" references in the replacement, so "$" is
			// escaped to keep the value literal.
			Replacement: ptr.To(strings.ReplaceAll(label.value, "$", "$$")),
			Action:      "replace",
		})
	}
	return relabelings
}

func buildConfigMap(namespace string, ownerRef metav1.OwnerReference) *coreac.ConfigMapApplyConfiguration {
	return coreac.ConfigMap(configMapName, namespace).
		WithLabels(map[string]string{labelApp: resourceName}).
		WithOwnerReferences(metaac.OwnerReference().
			WithAPIVersion(ownerRef.APIVersion).
			WithKind(ownerRef.Kind).
			WithName(ownerRef.Name).
			WithUID(ownerRef.UID)).
		WithData(map[string]string{
			"config.yaml": customResourceStateConfig,
		})
}

func buildDeployment(namespace, ksmImage, kubeconfigSecretName, kubeconfigKey string, ownerRef metav1.OwnerReference) *appsac.DeploymentApplyConfiguration {
	return appsac.Deployment(resourceName, namespace).
		WithLabels(map[string]string{labelApp: resourceName}).
		WithOwnerReferences(metaac.OwnerReference().
			WithAPIVersion(ownerRef.APIVersion).
			WithKind(ownerRef.Kind).
			WithName(ownerRef.Name).
			WithUID(ownerRef.UID)).
		WithSpec(appsac.DeploymentSpec().
			WithReplicas(1).
			WithSelector(metaac.LabelSelector().
				WithMatchLabels(map[string]string{labelApp: resourceName})).
			WithTemplate(coreac.PodTemplateSpec().
				WithLabels(map[string]string{labelApp: resourceName}).
				WithSpec(coreac.PodSpec().
					WithContainers(coreac.Container().
						WithName("kube-state-metrics").
						WithImage(ksmImage).
						WithArgs(
							"--resources=nodes",
							"--namespaces=openshift-ingress-operator",
							"--kubeconfig=/opt/k8s/.kube/config",
							"--metric-allowlist="+metricAllowlist(),
							"--custom-resource-state-config-file=/etc/customresourcestate/config.yaml",
						).
						WithPorts(
							coreac.ContainerPort().
								WithName("http-metrics").
								WithContainerPort(8080).
								WithProtocol(corev1.ProtocolTCP),
							coreac.ContainerPort().
								WithName("telemetry").
								WithContainerPort(8081).
								WithProtocol(corev1.ProtocolTCP),
						).
						WithLivenessProbe(coreac.Probe().
							WithHTTPGet(coreac.HTTPGetAction().
								WithPath("/livez").
								WithPort(intstr.FromString("http-metrics"))).
							WithInitialDelaySeconds(5).
							WithTimeoutSeconds(5)).
						WithReadinessProbe(coreac.Probe().
							WithHTTPGet(coreac.HTTPGetAction().
								WithPath("/readyz").
								WithPort(intstr.FromString("telemetry"))).
							WithInitialDelaySeconds(5).
							WithTimeoutSeconds(5)).
						WithResources(coreac.ResourceRequirements().
							WithRequests(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("10m"),
								corev1.ResourceMemory: resource.MustParse("64Mi"),
							}).
							WithLimits(corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("256Mi"),
							})).
						WithVolumeMounts(
							coreac.VolumeMount().
								WithName("kubeconfig").
								WithMountPath("/opt/k8s/.kube").
								WithReadOnly(true),
							coreac.VolumeMount().
								WithName("crs-config").
								WithMountPath("/etc/customresourcestate").
								WithReadOnly(true),
						).
						WithSecurityContext(coreac.SecurityContext().
							WithRunAsNonRoot(true).
							WithAllowPrivilegeEscalation(false).
							WithReadOnlyRootFilesystem(true).
							WithSeccompProfile(coreac.SeccompProfile().
								WithType(corev1.SeccompProfileTypeRuntimeDefault)).
							WithCapabilities(coreac.Capabilities().
								WithDrop(corev1.Capability("ALL"))))).
					WithAutomountServiceAccountToken(false).
					WithVolumes(
						coreac.Volume().
							WithName("kubeconfig").
							WithSecret(coreac.SecretVolumeSource().
								WithSecretName(kubeconfigSecretName).
								WithItems(coreac.KeyToPath().
									WithKey(kubeconfigKey).
									WithPath("config"))),
						coreac.Volume().
							WithName("crs-config").
							WithConfigMap(coreac.ConfigMapVolumeSource().
								WithName(configMapName)),
					).
					WithSecurityContext(coreac.PodSecurityContext().
						WithRunAsNonRoot(true).
						WithRunAsUser(65534).
						WithRunAsGroup(65534).
						WithFSGroup(65534).
						WithSeccompProfile(coreac.SeccompProfile().
							WithType(corev1.SeccompProfileTypeRuntimeDefault))))))
}

func buildService(namespace string, ownerRef metav1.OwnerReference) *coreac.ServiceApplyConfiguration {
	return coreac.Service(resourceName, namespace).
		WithLabels(map[string]string{labelApp: resourceName}).
		WithOwnerReferences(metaac.OwnerReference().
			WithAPIVersion(ownerRef.APIVersion).
			WithKind(ownerRef.Kind).
			WithName(ownerRef.Name).
			WithUID(ownerRef.UID)).
		WithSpec(coreac.ServiceSpec().
			WithPorts(
				coreac.ServicePort().
					WithName("http-metrics").
					WithPort(8080).
					WithTargetPort(intstr.FromString("http-metrics")).
					WithProtocol(corev1.ProtocolTCP),
				coreac.ServicePort().
					WithName("telemetry").
					WithPort(8081).
					WithTargetPort(intstr.FromString("telemetry")).
					WithProtocol(corev1.ProtocolTCP),
			).
			WithSelector(map[string]string{labelApp: resourceName}))
}

// buildServiceMonitor returns an unstructured ServiceMonitor because the
// monitoring CRDs (monitoring.coreos.com and its AMA azmonitoring.coreos.com
// mirror) have no typed apply configurations. The apiGroup is configurable so
// that in AMA mode the monitor is emitted directly as the azmonitoring type AMA
// discovers, rather than being created as monitoring.coreos.com and translated.
// The identity labels of the owning cluster are added to the IngressController
// condition families only (see identityRelabelConfigs).
func buildServiceMonitor(namespace, apiGroup string, ownerRef metav1.OwnerReference, identity hcpIdentity) (*unstructured.Unstructured, error) {
	sm := &monitoringv1.ServiceMonitor{
		TypeMeta: metav1.TypeMeta{
			APIVersion: apiGroup + "/v1",
			Kind:       "ServiceMonitor",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            resourceName,
			Namespace:       namespace,
			Labels:          map[string]string{labelApp: resourceName},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
		Spec: monitoringv1.ServiceMonitorSpec{
			Endpoints: []monitoringv1.Endpoint{
				{
					Port:     "http-metrics",
					Interval: "30s",
					// Target relabeling (relabel_configs) applies to every series the
					// target emits, including the synthetic per-target series (up,
					// scrape_*). The routing label must live here so up carries it and
					// survives the HCP data collection rule's labelIncludeFilter; set via
					// MetricRelabelConfigs it would be absent from up and dropped.
					RelabelConfigs: []monitoringv1.RelabelConfig{
						{
							TargetLabel: "microsoft_metrics_include_label",
							Replacement: ptr.To("hcp"),
							Action:      "replace",
						},
					},
					MetricRelabelConfigs: append([]monitoringv1.RelabelConfig{
						{
							TargetLabel: "hostedcontrolplane",
							Replacement: ptr.To(namespace),
							Action:      "replace",
						},
						{
							// exported_namespace exists only on scraped KSM samples, not
							// on synthetic series, so this rename stays metric-level.
							SourceLabels: []monitoringv1.LabelName{"exported_namespace"},
							TargetLabel:  "namespace",
							Regex:        "(.+)",
							Action:       "replace",
						},
					}, identityRelabelConfigs(identity)...),
				},
			},
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{labelApp: resourceName},
			},
			NamespaceSelector: monitoringv1.NamespaceSelector{
				MatchNames: []string{namespace},
			},
		},
	}

	data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(sm)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: data}, nil
}
