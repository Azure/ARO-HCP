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

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sort"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/blang/semver/v4"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armsubscriptions"

	configv1 "github.com/openshift/api/config/v1"
	configv1client "github.com/openshift/client-go/config/clientset/versioned/typed/config/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	hcpsdk20270201 "github.com/Azure/ARO-HCP/test/sdk/v20270201/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/config"
	"github.com/Azure/ARO-HCP/test/util/framework"
	promutil "github.com/Azure/ARO-HCP/test/util/prometheus"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

const autoNodeTestOpenshiftVersion = "4.22"

// autoNodeRegularWorkerReplicas is the replica count of the regular worker
// pool. It matches the framework default. Two workers have space for the
// two-replica cluster-infra workloads. Thus Karpenter provisions nodes only for
// the test workload.
const autoNodeRegularWorkerReplicas = int32(2)

// defaultAutoNodeCPOImage is the control plane operator build validated for
// AutoNode e2e. It carries the OCPBUGS-131839 fix. The fix makes the Azure
// cloud node manager tolerate the karpenter.sh/unregistered taint, so
// Karpenter nodes can register. The image lives in the OCP ACR because the
// HostedCluster pull secret covers only that registry.
//
// Remove this default before merge. Remove it earlier when a served 4.22
// payload carries the fix; see
// https://github.com/openshift/hypershift/pull/10383.
const defaultAutoNodeCPOImage = "arohcpocpdev.azurecr.io/asampaio/hypershift-cpo:aro-hcp-4.22.23-20261124-r3@sha256:309483b32a2cad839a80379f7affadc34a6313dedc4d7c9a2ab99e4953ee1b86"

// applyAutoNodeCPOImage sets the CPO image override tag on the cluster
// parameters. An explicit CPO_IMAGE_OVERRIDE wins; otherwise the validated
// AutoNode build above. The tag flows through the same CPO image override
// path the CI hypershift-images-push step drives with CPO_IMAGE_OVERRIDE.
func applyAutoNodeCPOImage(clusterParams framework.ClusterParams20270201) {
	image := defaultAutoNodeCPOImage
	if override := os.Getenv("CPO_IMAGE_OVERRIDE"); override != "" {
		image = override
	}
	clusterParams.Tags[metadataapi.TagClusterCPOImageOverride] = to.Ptr(image)
}

// skipUnlessAPI20270201Deployed probes the v20270201 API before a spec
// creates Azure resources. Before the deployment deadline a missing API
// skips the spec. After the deadline the spec fails. A create error that
// follows a successful probe is a real failure; it must never skip.
func skipUnlessAPI20270201Deployed(ctx context.Context, clustersClient *hcpsdk20270201.HcpOpenShiftClustersClient) {
	GinkgoHelper()
	By("checking that the v20270201 API is deployed before creating Azure resources")
	apiDeployed, probeErr := framework.IsAPI20270201Deployed(ctx, clustersClient)
	Expect(probeErr).NotTo(HaveOccurred(), "failed to probe the v20270201 API")
	if apiDeployed {
		return
	}
	if time.Now().Before(framework.V20270201DeploymentDeadline) {
		Skip(fmt.Sprintf("v20270201 API not yet deployed; skipping until %s", framework.V20270201DeploymentDeadline.Format(time.RFC3339)))
	}
	Fail(fmt.Sprintf("v20270201 API still not deployed as of %s deadline", framework.V20270201DeploymentDeadline.Format(time.RFC3339)))
}

type karpenterRun struct {
	resourceName, workloadNamespace, workloadName string
	// nodeNames holds the distinct nodes that run the workload replicas, sorted.
	// It records what the workload actually used. It is continuity evidence for
	// the upgrade, never the set of nodes the pool may hold: an untainted pool
	// also serves unrelated guest demand.
	nodeNames []string
}

type karpenterRunOptions struct {
	startupTaints      []corev1.Taint
	provisioningChecks verifiers.KarpenterProvisioningChecks
	// nodeClassOptions configure the test-owned NodeClass before creation.
	nodeClassOptions []framework.OpenShiftAzureNodeClassOption
	// replicas sets the workload replica count. Karpenter provisions one node per
	// replica when the workload has a required anti-affinity rule. Zero means 1.
	replicas int32
}

func validateAutoNodeIdentity20270201(profile *hcpsdk20270201.UserAssignedIdentitiesProfile) {
	GinkgoHelper()
	Expect(profile).NotTo(BeNil(), "UserAssignedIdentitiesProfile should be populated after creating customer resources")
	autoNodeIdentityID := profile.DataPlaneOperators["autonode"]
	Expect(autoNodeIdentityID).NotTo(BeNil(), "DataPlaneOperators should contain an \"autonode\" identity")
	Expect(*autoNodeIdentityID).NotTo(BeEmpty(), "autonode data-plane identity resource ID should not be empty")
}

func validateAutoNodeEnabled20270201(ctx context.Context, client *hcpsdk20270201.HcpOpenShiftClustersClient, resourceGroupName, clusterName string, subscriptionID func(context.Context) (string, error)) {
	GinkgoHelper()
	actualHCPCluster, err := client.Get(ctx, resourceGroupName, clusterName, nil)
	Expect(err).NotTo(HaveOccurred(), "failed to get HCP cluster %s", clusterName)
	Expect(actualHCPCluster.Properties).NotTo(BeNil(), "AutoNode cluster response properties must be present")
	if actualHCPCluster.Properties.AutoNode == nil || actualHCPCluster.Properties.AutoNode.Mode == nil || *actualHCPCluster.Properties.AutoNode.Mode != hcpsdk20270201.AutoNodeModeEnabled {
		subscriptionID, subErr := subscriptionID(ctx)
		if subErr != nil {
			subscriptionID = fmt.Sprintf("<unknown, failed to resolve: %s>", subErr)
		}
		var gotMode any
		if actualHCPCluster.Properties.AutoNode != nil {
			gotMode = actualHCPCluster.Properties.AutoNode.Mode
		}
		Fail(fmt.Sprintf(
			"AutoNode mode did not round-trip (got %v) on subscription %s. "+
				"A missing %q AFEC registration fails the create with a Forbidden error, "+
				"so reaching this point means the stored mode was lost after a successful create. "+
				"Check normalizeAutoNode (internal/azureapi/v20270201) and "+
				"mutateClusterExperimentalFeatures (internal/admission/admit_cluster.go):\n"+
				"  az feature show --namespace Microsoft.RedHatOpenShift --name ExperimentalReleaseFeatures --subscription %s",
			gotMode, subscriptionID, metadataapi.FeatureExperimentalReleaseFeatures, subscriptionID,
		))
	}
}

func resolveAutoNodeWorkerVersion(ctx context.Context, adminRESTConfig *rest.Config, clusterName string) string {
	GinkgoHelper()
	configClient, err := configv1client.NewForConfig(adminRESTConfig)
	Expect(err).NotTo(HaveOccurred(), "failed to create OpenShift config client for cluster %s", clusterName)
	var parseableVersions []string
	Eventually(ctx, func(g Gomega, ctx context.Context) {
		clusterVersion, err := configClient.ClusterVersions().Get(ctx, "version", metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred(), "failed to get ClusterVersion for cluster %s", clusterName)
		parseableVersions = nil
		for _, h := range clusterVersion.Status.History {
			if _, err := semver.ParseTolerant(h.Version); err != nil {
				continue
			}
			parseableVersions = append(parseableVersions, h.Version)
			if h.State == configv1.CompletedUpdate {
				break
			}
		}
		g.Expect(parseableVersions).NotTo(BeEmpty(), "no parseable node pool install version found in ClusterVersion history for cluster %s", clusterName)
	}, time.Minute, verifiers.DefaultPollInterval).Should(Succeed(), "failed to resolve a node pool install version from ClusterVersion history for cluster %s", clusterName)
	sort.Slice(parseableVersions, func(i, j int) bool {
		vi, _ := semver.ParseTolerant(parseableVersions[i])
		vj, _ := semver.ParseTolerant(parseableVersions[j])
		return vi.LT(vj)
	})
	return parseableVersions[0]
}

func provisionKarpenterNode(ctx context.Context, adminRESTConfig *rest.Config, clusterName string, options karpenterRunOptions) karpenterRun {
	GinkgoHelper()
	By("verifying the guest Karpenter CRDs are installed")
	// Hard precondition. The standalone karpenter-operator installs these CRDs at
	// startup. A missing CRD shows that the container is broken. It is not a timing
	// state, and the test does not build a fallback.
	err := verifiers.VerifyKarpenterCRDsInstalled(5*time.Minute).Verify(ctx, adminRESTConfig)
	Expect(err).NotTo(HaveOccurred(), "guest Karpenter CRDs are not installed on cluster %s", clusterName)

	const karpenterResourceName = "autonode-e2e"
	karpenterInstanceTypes := []string{"Standard_D4s_v3", "Standard_D4s_v5"}
	err = framework.ValidateKarpenterInstanceTypes(karpenterInstanceTypes)
	Expect(err).NotTo(HaveOccurred(), "invalid instance types for Karpenter NodePool %q", karpenterResourceName)

	By("creating a test-owned OpenShiftAzureNodeClass for Karpenter")
	err = framework.ApplyOpenShiftAzureNodeClass(ctx, adminRESTConfig, karpenterResourceName, options.nodeClassOptions...)
	Expect(err).NotTo(HaveOccurred(), "failed to create OpenShiftAzureNodeClass %q", karpenterResourceName)
	DeferCleanup(func(ctx context.Context) {
		if err := framework.DeleteOpenShiftAzureNodeClassAndNodePool(ctx, adminRESTConfig, karpenterResourceName); err != nil {
			GinkgoLogr.Error(err, "failed to delete OpenShiftAzureNodeClass and Karpenter NodePool", "nodeClass", karpenterResourceName)
		}
	})

	By("waiting for the OpenShiftAzureNodeClass to become ready")
	err = verifiers.VerifyOpenShiftAzureNodeClassReady(karpenterResourceName, 5*time.Minute).Verify(ctx, adminRESTConfig)
	Expect(err).NotTo(HaveOccurred(), "OpenShiftAzureNodeClass %q did not become ready", karpenterResourceName)

	By("creating a Karpenter NodePool that references the ready NodeClass")
	var nodePoolOptions []framework.KarpenterNodePoolOption
	if len(options.startupTaints) > 0 {
		nodePoolOptions = append(nodePoolOptions, framework.WithKarpenterStartupTaints(options.startupTaints...))
	}
	err = framework.ApplyKarpenterNodePool(ctx, adminRESTConfig, karpenterResourceName, karpenterInstanceTypes, nodePoolOptions...)
	Expect(err).NotTo(HaveOccurred(), "failed to create Karpenter NodePool %q", karpenterResourceName)

	// Deploy the workload.
	nodeSelector := map[string]string{
		"autonode":                       "true",
		framework.KarpenterNodePoolLabel: karpenterResourceName,
	}
	const workloadNamespace = "autonode-e2e-workload"
	const workloadName = "autonode-e2e-pending"
	run := karpenterRun{resourceName: karpenterResourceName, workloadNamespace: workloadNamespace, workloadName: workloadName}

	replicas := options.replicas
	if replicas == 0 {
		replicas = 1
	}
	workloadOptions := []framework.PendingWorkloadOption{}
	if replicas > 1 {
		// One replica per node. Karpenter then provisions one node per replica,
		// and the test gets several Karpenter nodes to compare.
		workloadOptions = append(workloadOptions, framework.WithPodAntiAffinityOnHostname())
	}

	By("deploying a workload matched to the Karpenter NodePool, initially at 0 replicas")
	err = framework.DeployPendingWorkload(ctx, adminRESTConfig, workloadNamespace, workloadName, nodeSelector, workloadOptions...)
	Expect(err).NotTo(HaveOccurred(), "failed to deploy pending workload %q", workloadName)
	DeferCleanup(func(ctx context.Context) {
		if err := framework.DeleteNamespace(ctx, adminRESTConfig, workloadNamespace); err != nil {
			GinkgoLogr.Error(err, "failed to delete workload namespace", "namespace", workloadNamespace)
		}
	})

	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	Expect(err).NotTo(HaveOccurred(), "failed to create kubernetes client for cluster %s", clusterName)

	By("scaling the workload to create real scheduling pressure")
	err = framework.ScaleDeployment(ctx, adminRESTConfig, workloadNamespace, workloadName, replicas)
	Expect(err).NotTo(HaveOccurred(), "failed to scale workload %q to %d replicas", workloadName, replicas)

	By("verifying the workload's pod is Pending, proving the scheduling pressure is real")
	Eventually(func(g Gomega) {
		pods, err := kubeClient.CoreV1().Pods(workloadNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + workloadName})
		g.Expect(err).NotTo(HaveOccurred(), "failed to list pods for workload %q", workloadName)
		g.Expect(pods.Items).To(HaveLen(int(replicas)), "expected %d pods for workload %q", replicas, workloadName)
		for i := range pods.Items {
			g.Expect(pods.Items[i].Status.Phase).To(Equal(corev1.PodPending), "expected workload pod %q to be Pending: no node satisfying the NodePool's requirements should exist yet", pods.Items[i].Name)
		}
	}, time.Minute, 5*time.Second).Should(Succeed(), "workload pods never reached Pending phase")

	By("waiting for Karpenter to provision and register a real Azure node")
	// A Karpenter-provisioned Azure VM needs about five minutes to initialize and
	// start registration. The cluster creation above adds more time. Budget
	// generously.
	err = verifiers.VerifyKarpenterNodeProvisioned(karpenterResourceName, 25*time.Minute, options.provisioningChecks).Verify(ctx, adminRESTConfig)
	Expect(err).NotTo(HaveOccurred(), "Karpenter never provisioned a Ready, schedulable, fully-linked node for NodePool %q", karpenterResourceName)

	By("verifying every workload pod reaches Running on a Karpenter-provisioned node")
	// Karpenter plans all NodeClaims in one scheduling pass and launches them
	// concurrently, so the replicas finish at about the same time. The budget
	// grows with the replica count only as a safety margin.
	Eventually(func(g Gomega) {
		pods, err := kubeClient.CoreV1().Pods(workloadNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + workloadName})
		g.Expect(err).NotTo(HaveOccurred(), "failed to list pods for workload %q", workloadName)
		g.Expect(pods.Items).To(HaveLen(int(replicas)), "expected %d pods for workload %q", replicas, workloadName)
		nodeNames := make([]string, 0, len(pods.Items))
		for i := range pods.Items {
			g.Expect(pods.Items[i].Status.Phase).To(Equal(corev1.PodRunning), "expected workload pod %q to reach Running once Karpenter provisioned a node", pods.Items[i].Name)
			nodeNames = append(nodeNames, pods.Items[i].Spec.NodeName)
		}
		slices.Sort(nodeNames)
		run.nodeNames = slices.Compact(nodeNames)
		g.Expect(run.nodeNames).To(HaveLen(int(replicas)), "expected %d distinct nodes for %d replicas, observed %v", replicas, replicas, run.nodeNames)
	}, time.Duration(replicas)*5*time.Minute, 10*time.Second).Should(Succeed(), "workload pods never reached Running on %d distinct Karpenter-provisioned nodes", replicas)

	By("verifying a simple web app runs on a node of the Karpenter NodePool")
	// The tied check proves the route response came from the serving pod, and
	// that the pod runs on a live, cloud-linked node of this pool. The pool
	// can also hold nodes that unrelated guest pods requested, so pool
	// membership, not co-location with the workload, is the placement
	// contract.
	err = verifiers.VerifySimpleWebAppWithOptions(nodeSelector, verifiers.WithServingPodOnKarpenterNodePool(karpenterResourceName)).Verify(ctx, adminRESTConfig)
	Expect(err).NotTo(HaveOccurred(), "failed to verify a simple web app served from the Karpenter NodePool %q on cluster %q", karpenterResourceName, clusterName)
	return run
}

func deprovisionKarpenterNode(ctx context.Context, adminRESTConfig *rest.Config, run karpenterRun) {
	GinkgoHelper()
	By("scaling the workload back down and deleting the NodePool/OpenShiftAzureNodeClass, verifying Karpenter actually deprovisions the node")
	err := framework.ScaleDeployment(ctx, adminRESTConfig, run.workloadNamespace, run.workloadName, 0)
	Expect(err).NotTo(HaveOccurred(), "failed to scale workload %q back to 0 replicas", run.workloadName)
	err = framework.DeleteOpenShiftAzureNodeClassAndNodePool(ctx, adminRESTConfig, run.resourceName)
	Expect(err).NotTo(HaveOccurred(), "failed to delete OpenShiftAzureNodeClass/NodePool %q", run.resourceName)
	// 10m budget: with the regular worker pool in place, drain and deprovision
	// took about 1m15s in practice. The test NodePool sets consolidateAfter:
	// Never (framework.ApplyKarpenterNodePool), so deleting the NodePool is what
	// removes the node. Without the regular worker pool, the drain can block on
	// the router-default PodDisruptionBudget.
	err = verifiers.VerifyKarpenterDeprovisioned(run.resourceName, 10*time.Minute).Verify(ctx, adminRESTConfig)
	Expect(err).NotTo(HaveOccurred(), "Karpenter did not remove Nodes, NodeClaims, and both NodeClasses for NodePool %q; resources may remain", run.resourceName)

	By("deleting the workload namespace")
	err = framework.DeleteNamespace(ctx, adminRESTConfig, run.workloadNamespace)
	Expect(err).NotTo(HaveOccurred(), "failed to delete workload namespace %q", run.workloadNamespace)
}

// verifyKarpenterMetricsInWorkspace checks that the Karpenter resource
// condition metrics from this exact cluster are ingested in the HCP Azure
// Monitor Workspace. The workspace is shared by many HCPs. Thus the check
// first maps the provider ID of a Karpenter node to the hostedcontrolplane
// namespace through kube_node_info. It then queries only that namespace, and
// only from metricsStart, so samples from other HCPs or earlier runs cannot
// pass. The check requires a non-True condition: the KSM relabel pipeline
// drops True conditions but must keep every other status.
// A second test context would truncate azure.log and redirect the global Azure SDK logger.
// Passing the spec's credential and client factory preserves cleanup diagnostics.
func verifyKarpenterMetricsInWorkspace(
	ctx context.Context, adminRESTConfig *rest.Config, clusterName, nodeName string, metricsStart time.Time,
	cred azcore.TokenCredential, subscriptionsClientFactory *armsubscriptions.ClientFactory,
) {
	GinkgoHelper()

	By("reading the provider ID of the Karpenter node from the guest")
	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	Expect(err).NotTo(HaveOccurred(), "failed to create Kubernetes client for metrics check on cluster %q", clusterName)
	node, err := kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to get Karpenter node %q on cluster %q", nodeName, clusterName)
	providerID := node.Spec.ProviderID
	Expect(providerID).NotTo(BeEmpty(), "Karpenter node %q on cluster %q has no spec.providerID", nodeName, clusterName)

	By("resolving the HCP workspace Prometheus endpoint")
	serviceConfig, err := config.GetServiceConfig()
	Expect(err).NotTo(HaveOccurred(), "failed to load service config")

	regionRGStr, err := config.GetStringByPath(serviceConfig, "regionRG")
	Expect(err).NotTo(HaveOccurred(), "failed to resolve regionRG")

	hcpWorkspaceNameStr, err := config.GetStringByPath(serviceConfig, "monitoring.hcpWorkspaceName")
	Expect(err).NotTo(HaveOccurred(), "failed to resolve monitoring.hcpWorkspaceName")

	svcSubscriptionNameStr, err := config.GetStringByPath(serviceConfig, "svc.subscription.key")
	Expect(err).NotTo(HaveOccurred(), "failed to resolve svc.subscription.key")

	subscriptionID, err := framework.GetSubscriptionID(ctx, subscriptionsClientFactory.NewClient(), svcSubscriptionNameStr)
	Expect(err).NotTo(HaveOccurred(), "failed to look up svc subscription ID for %q", svcSubscriptionNameStr)

	endpoint, err := promutil.LookupPrometheusEndpoint(ctx, cred, subscriptionID, regionRGStr, hcpWorkspaceNameStr)
	Expect(err).NotTo(HaveOccurred(), "failed to look up HCP Prometheus endpoint")

	httpClient := &http.Client{Timeout: 30 * time.Second}

	nodeInfoQuery := fmt.Sprintf(`kube_node_info{provider_id=%q,hostedcontrolplane!=""}`, providerID)
	var hostedControlPlane string

	By("polling Azure Monitor for Karpenter condition metrics from this cluster")
	Eventually(func(g Gomega) {
		now := time.Now()
		nodeInfo, err := promutil.QueryRange(ctx, httpClient, cred, endpoint, nodeInfoQuery, metricsStart, now, "60s")
		g.Expect(err).NotTo(HaveOccurred(), "Prometheus query_range failed for query %q", nodeInfoQuery)

		// Duplicate scrapes of one node carry the same label value. Several
		// distinct values make the mapping ambiguous, so the check stops.
		namespaces := sets.New[string]()
		for _, series := range nodeInfo.Data.Result {
			if namespace := series.Metric["hostedcontrolplane"]; namespace != "" {
				namespaces.Insert(namespace)
			}
		}
		if namespaces.Len() > 1 {
			StopTrying(fmt.Sprintf("query %q returned more than one hostedcontrolplane namespace: %v", nodeInfoQuery, sets.List(namespaces))).Now()
		}
		g.Expect(namespaces.UnsortedList()).To(HaveLen(1),
			"no kube_node_info series found for query %q; the KSM metric pipeline may not be ingesting from cluster %q", nodeInfoQuery, clusterName)
		hostedControlPlane = namespaces.UnsortedList()[0]

		// The KSM relabel pipeline drops True conditions but must keep every
		// other status, so a non-True series proves the pipeline end to end.
		conditionQuery := fmt.Sprintf(`karpenter_nodeclaim_status_condition_transition_time_seconds{hostedcontrolplane=%q,status=~"False|Unknown"}`, hostedControlPlane)
		resp, err := promutil.QueryRange(ctx, httpClient, cred, endpoint, conditionQuery, metricsStart, now, "60s")
		g.Expect(err).NotTo(HaveOccurred(), "Prometheus query_range failed for query %q", conditionQuery)
		g.Expect(resp.Data.Result).NotTo(BeEmpty(),
			"no Karpenter NodeClaim condition metrics found for query %q; the KSM metric pipeline may not be ingesting from cluster %q", conditionQuery, clusterName)
		GinkgoLogr.Info("Karpenter condition metric found",
			"providerID", providerID,
			"hostedControlPlane", hostedControlPlane,
			"query", conditionQuery,
			"series", len(resp.Data.Result))
	}).WithTimeout(15*time.Minute).WithPolling(30*time.Second).WithContext(ctx).Should(Succeed(), func() string {
		// A function defers the read, so the message shows the namespace
		// that the poll resolved.
		return fmt.Sprintf("Karpenter NodeClaim condition metrics did not appear in the HCP workspace for provider_id %q (hostedcontrolplane %q)", providerID, hostedControlPlane)
	})
}
