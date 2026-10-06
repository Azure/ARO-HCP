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

const (
	nodeClaimConditionMetricName = "karpenter_nodeclaim_status_condition_transition_time_seconds"
	// retainedTrueConditionMarkerLabel is a temporary metric relabel label.
	// The True-drop rule removes every True-valued Karpenter condition
	// except NodeClaim InstanceTerminating. This label marks the retained
	// series before the drop rule runs, so the drop can exempt it. The
	// label is removed after the drop.
	retainedTrueConditionMarkerLabel = "__tmp_karpenter_retained_true_condition"
	retainedTrueNodeClaimConditionRE = nodeClaimConditionMetricName + ";(InstanceTerminating);True"
	unmarkedTrueKarpenterConditionRE = "karpenter_(nodepool|nodeclaim|openshiftazurenodeclass)_status_condition_transition_time_seconds;True;"
	metricAllowlist                  = "kube_node_status_condition,kube_node_info,ingresscontroller_info,kube_node_spec_unschedulable,karpenter_nodepool_status_condition_transition_time_seconds,karpenter_nodepool_status_nodes,karpenter_nodeclaim_status_condition_transition_time_seconds,karpenter_openshiftazurenodeclass_status_condition_transition_time_seconds"
)

// Alerts to create based on the ingresscontroller_info metric:
//
//	absent(ingresscontroller_info{name="default"}) for 10m => default ingress missing
//	ingresscontroller_info{name="default",endpoint_publishing_strategy_type!="LoadBalancerService"} for 10m => unexpected endpointPublishingStrategy
//	ingresscontroller_info{name="default",dns_management_policy!="Managed"} for 10m => unexpected dnsManagementPolicy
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
  - groupVersionKind:
      group: karpenter.sh
      kind: NodePool
      version: v1
    metricNamePrefix: karpenter_nodepool
    labelsFromPath:
      name: [metadata, name]
    metrics:
    - name: "status_condition_transition_time_seconds"
      help: "Unix timestamp when the Karpenter NodePool status condition last changed"
      each:
        type: Gauge
        gauge:
          path: [status, conditions]
          labelsFromPath:
            condition: [type]
            status: [status]
            reason: [reason]
          valueFrom: [lastTransitionTime]
    - name: "status_nodes"
      help: "Current number of nodes managed by the Karpenter NodePool"
      each:
        type: Gauge
        gauge:
          path: [status, resources, nodes]
  - groupVersionKind:
      group: karpenter.sh
      kind: NodeClaim
      version: v1
    metricNamePrefix: karpenter_nodeclaim
    labelsFromPath:
      name: [metadata, name]
    metrics:
    - name: "status_condition_transition_time_seconds"
      help: "Unix timestamp when the Karpenter NodeClaim status condition last changed"
      each:
        type: Gauge
        gauge:
          path: [status, conditions]
          labelsFromPath:
            condition: [type]
            status: [status]
            reason: [reason]
          valueFrom: [lastTransitionTime]
  - groupVersionKind:
      group: karpenter.hypershift.openshift.io
      kind: OpenShiftAzureNodeClass
      version: v1alpha1
    metricNamePrefix: karpenter_openshiftazurenodeclass
    labelsFromPath:
      name: [metadata, name]
    metrics:
    - name: "status_condition_transition_time_seconds"
      help: "Unix timestamp when the Karpenter OpenShiftAzureNodeClass status condition last changed"
      each:
        type: Gauge
        gauge:
          path: [status, conditions]
          labelsFromPath:
            condition: [type]
            status: [status]
            reason: [reason]
          valueFrom: [lastTransitionTime]
`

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
						// --namespaces is intentionally unset. KSM applies it to custom-resource
						// clients as well as native resources, which would make cluster-scoped
						// Karpenter CRs use an invalid namespaced API path. The default all-namespace
						// watch still finds the namespaced IngressController; --resources and the
						// metric allowlist prevent unrelated Kubernetes metrics from being exported.
						WithArgs(
							"--resources=nodes",
							"--kubeconfig=/opt/k8s/.kube/config",
							"--metric-allowlist="+metricAllowlist,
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
func buildServiceMonitor(namespace, apiGroup string, ownerRef metav1.OwnerReference) (*unstructured.Unstructured, error) {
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
					MetricRelabelConfigs: []monitoringv1.RelabelConfig{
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
						{
							// Add future True-valued NodeClaim conditions that require SRE attention
							// to retainedTrueNodeClaimConditionRE and extend the retention tests.
							SourceLabels: []monitoringv1.LabelName{"__name__", "condition", "status"},
							TargetLabel:  retainedTrueConditionMarkerLabel,
							Regex:        retainedTrueNodeClaimConditionRE,
							Replacement:  ptr.To("true"),
							Action:       "replace",
						},
						{
							SourceLabels: []monitoringv1.LabelName{"__name__", "status", monitoringv1.LabelName(retainedTrueConditionMarkerLabel)},
							Regex:        unmarkedTrueKarpenterConditionRE,
							Action:       "drop",
						},
						{
							Regex:  retainedTrueConditionMarkerLabel,
							Action: "labeldrop",
						},
					},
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
