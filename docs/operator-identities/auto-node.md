# AutoNode (Karpenter) Operator Identity

This operator has a **single** identity: a data plane identity used by the Karpenter controller. The controller runs in the hosted control plane on the management cluster. The identity remains a data plane identity because it is federated to a ServiceAccount in the guest cluster. It does not have a control plane identity.

## Why This Operator Is Needed

AutoNode is ARO HCP's node provisioning layer. It is built on Karpenter. Karpenter watches the guest cluster's pending pods and launches the Azure virtual machines they need. When the pods go away, Karpenter removes the machines. A cluster enables AutoNode by setting `properties.autoNode.mode` to `Enabled`.

## Requirements

The identity is provisioned only when AutoNode is enabled (`OnEnablement`), and only on OpenShift 4.22 or later. Admission rejects AutoNode on older versions.

## Architecture: What This Identity Actually Does

The Karpenter controller does not run in the guest cluster. It runs with the other control plane components, in the cluster's control plane namespace on the management cluster. HyperShift deploys the standalone `karpenter-operator` into that namespace. The operator installs the Karpenter CRDs into the guest cluster and deploys the `karpenter` controller Deployment beside itself.

The controller watches the guest cluster's API server and reconciles `NodeClaim` objects there. It calls Azure APIs directly to create, resize, and delete the virtual machines that become cluster nodes, together with their network interfaces. The controller authenticates through workload identity federation (OIDC). A `token-minter` sidecar in the controller pod projects the federated credential of the guest `karpenter` ServiceAccount. The operator also runs a `karpenter-machine-approver`, which approves the CSRs of the joining Karpenter nodes.

## Data Plane RBAC Permissions

| # | Azure RBAC Role Definition (built-in) | Semantic Meaning | Scope |
|---|---|---|---|
| 1 | Virtual Machine Contributor (`9980e02c-c2be-4d73-94e8-173b1dc7cf3c`) | Manage node virtual machines and their network interfaces. | Managed resource group |
| 2 | Azure Red Hat OpenShift First Party Network (`42f3c60f-e7b1-46d7-ba56-6de681664342`) | Join node network interfaces to the customer subnet. | Customer resource group, or customer virtual network and network security group |

The backend grants Virtual Machine Contributor on the managed resource group. For a customer subnet, the recommended customer grant is Azure Red Hat OpenShift First Party Network. The [E2E template](../../test/e2e-setup/bicep/modules/autonode-assignments.bicep) uses the broader Network Contributor role (`4d97b98b-1d4f-4787-a291-c67834d212e7`). It grants that role on the customer resource group, or on both the virtual network and the network security group. The virtual network grant covers its subnets.

> Source: AutoNode is not an upstream OpenShift operator. It submits no `CredentialsRequest`. DEV and public environments use the same roles.

## Federated ServiceAccount (Guest Cluster)

Workload identity federation binds the identity to a ServiceAccount in the guest cluster. The controller presents that ServiceAccount's identity from the hosted control plane:

| Namespace | ServiceAccount |
|---|---|
| `kube-system` | `karpenter` |

## See Also

- [Operator Identities Index](README.md)
- [`internal/azure/cluster_scoped_identities_config.go`](../../internal/azure/cluster_scoped_identities_config.go) — canonical definition of this identity
- [Azure/karpenter-provider-azure](https://github.com/Azure/karpenter-provider-azure) — upstream Karpenter provider for Azure
