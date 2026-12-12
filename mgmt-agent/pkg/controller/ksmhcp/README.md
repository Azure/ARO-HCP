# KSM HCP Controller

The KSM HCP controller enables monitoring of customer worker nodes across Hosted Control Planes. In the HyperShift architecture, worker nodes register with the HCP's own API server — they are invisible to the management cluster's KSM. This controller deploys a [kube-state-metrics](https://github.com/kubernetes/kube-state-metrics) instance into each HCP's control plane namespace, scraping node metrics directly from the HCP API server and forwarding them to the HCP Azure Managed Prometheus workspace.

## How It Works

The controller runs inside mgmt-agent alongside the SwiftNIC controller under a single leader election. It watches `HostedControlPlane` CRs and, once the kube-apiserver is available, creates a KSM Deployment, Service, and ServiceMonitor in the HCP's control plane namespace. KSM connects to the HCP API server using the `service-network-admin-kubeconfig` secret. The ServiceMonitor injects the `namespace` label so metrics route to the HCP Azure Monitor Workspace via the existing remote write filter. The `region` and `environment` labels are provided globally via Prometheus external labels.

Resources are owned by the HostedControlPlane CR and cleaned up automatically by Kubernetes garbage collection when the HCP is deleted.

Enabled via the `--ksm-image` flag. The collected metrics are controlled via `--metric-allowlist` in [`resources.go`](resources.go).

## IngressController Conditions

The custom resource state configuration exports the `Available`, `LoadBalancerReady`, `DNSReady`, `DeploymentAvailable` and `Degraded` conditions of the guest cluster's IngressControllers as the StateSets `ingresscontroller_available`, `ingresscontroller_load_balancer_ready`, `ingresscontroller_dns_ready`, `ingresscontroller_deployment_available` and `ingresscontroller_degraded`. Each condition is selected by its type. A present condition produces one series per status (`True`, `False`, `Unknown`), with value 1 for the observed status. An absent condition produces no series, so it is never reported as `False`. The ingress operator derives `Degraded` from the other conditions, with a grace period for most of them.

The ServiceMonitor adds the identity of the owning cluster to these five families only, using the same labels as the `hostedClusterAPI_*` series of the management cluster kube-state-metrics:

- `_id` comes from the HostedControlPlane `spec.clusterID`, which HyperShift copies from the HostedCluster `spec.clusterID`.
- `resource_id` comes from the `azure.microsoft.com/hcp-cluster-azure-resource-id` annotation on the control plane namespace, which HyperShift propagates from the HostedCluster.

Both values come from management cluster objects. If a value is not set yet, its label is omitted, and the controller updates the ServiceMonitor when the HostedControlPlane or the namespace changes.
