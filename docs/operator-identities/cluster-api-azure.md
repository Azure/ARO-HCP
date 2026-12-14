# Cluster API Provider Azure (CAPZ) Identity

This operator has a **single** identity: a control plane identity used by
the CAPZ controller running in the management cluster. It does not have a
data plane identity.

## Why This Operator Is Needed

ARO HCP node pools are implemented with [Cluster API](https://cluster-api.sigs.k8s.io/).
For every node pool, HyperShift creates Cluster API machine objects, and
**Cluster API Provider Azure** (CAPZ) is the controller that turns each
machine into real Azure infrastructure: the worker VM, its OS disk, its NIC,
and (in some cases) an availability set. Without CAPZ no worker node could
be created, scaled, replaced, or deleted.

## Architecture: What This Identity Actually Does

- **Where it runs:** CAPZ runs in the hosted control plane namespace on the
  management cluster, as part of the Hosted Control Plane. Its image comes
  from the OpenShift release payload.
- **What CAPZ manages:** only worker machines. HyperShift marks the cluster
  network as externally managed, so CAPZ never creates or changes the VNet,
  subnets, NSG, route tables, load balancers, NAT gateway, or private DNS.
- **What each worker machine becomes:** a VM, its OS disk, and a NIC in
  the customer subnet.

## Control Plane RBAC Permissions

The production role is the ARO HCP built-in role **Azure Red Hat OpenShift
Hosted Control Planes Cluster API Provider**
(`88366f10-ed47-4cc0-9fab-c8a06148393e`). There is no upstream OpenShift
`CredentialsRequest` for CAPZ; the role was created for ARO HCP.

| # | Azure RBAC Permission (Action) | Semantic Meaning | Scope |
|---|---|---|---|
| 1 | `Microsoft.Compute/virtualMachines/read`<br>`Microsoft.Compute/virtualMachines/write`<br>`Microsoft.Compute/virtualMachines/delete` | Create, read, update, and delete the worker node VMs. This is CAPZ's core job: scale-up, machine replacement during upgrades, and scale-down. | Managed resource group |
| 2 | `Microsoft.Compute/disks/read`<br>`Microsoft.Compute/disks/write`<br>`Microsoft.Compute/disks/delete` | The OS disk is created as part of the VM create request (Azure checks disk write for the implicitly created managed disk). When a machine is deleted, CAPZ explicitly deletes the OS disk, which otherwise outlives the VM. | Managed resource group |
| 3 | `Microsoft.Compute/diskEncryptionSets/read` | Reference a customer-provided Disk Encryption Set (DES) from the OS disk when the node pool's OS disk encryption set is configured. Azure checks read on the DES during the VM create request. **Only used when a DES is configured.** The DES is always in a customer resource group, never in the managed resource group, so this action in the role never actually applies to it. This identity needs `Reader` on the DES (see [Related permissions](#related-permissions-granted-outside-this-role)). | Disk Encryption Set in the customer resource group |
| 4 | `Microsoft.Compute/availabilitySets/read`<br>`Microsoft.Compute/availabilitySets/write`<br>`Microsoft.Compute/availabilitySets/delete` | CAPZ places VMs in an availability set when no availability zone is set. So **a node pool without an availability zone gets an availability set**, and CAPZ deletes it once its last VM is gone. Unused if every node pool is zonal. | Managed resource group |
| 5 | `Microsoft.Network/networkInterfaces/read`<br>`Microsoft.Network/networkInterfaces/write`<br>`Microsoft.Network/networkInterfaces/delete` | Create, read, and delete the NIC for each worker VM. | Managed resource group |
| 6 | `Microsoft.Network/networkInterfaces/join/action` | Attach the NIC to the VM. Azure checks this linked-access permission when the VM create request references the NIC. | Managed resource group |
| 7 | `Microsoft.Network/virtualNetworks/subnets/join/action` | Place the NIC in the customer-supplied (BYO) subnet. This linked-access check happens on the subnet, which lives in the customer's resource group. | Customer's cluster subnet |
| 8 | `Microsoft.Network/loadBalancers/backendAddressPools/join/action` | Add each worker NIC to the backend pool of the cluster's load balancer, which the Cloud Controller Manager uses for `LoadBalancer` Services. CAPZ does not create this load balancer; the Cloud Controller Manager does. | Managed resource group |

> Source: production role definition (`az role definition list --name 88366f10-ed47-4cc0-9fab-c8a06148393e`).
> The DEV custom role "Azure Red Hat OpenShift Cluster API Role - Dev" in
> [`dev-infrastructure/configurations/dev-operator-roles.tmpl.bicepparam`](../../dev-infrastructure/configurations/dev-operator-roles.tmpl.bicepparam)
> grants the same 16 actions.

### Related permissions granted outside this role

These two optional features need permissions on resources in the customer
resource group.

| Feature | Permission CAPZ needs | Role | Scope | Why |
|---|---|---|---|---|
| Container registry pull managed identity (configured on the cluster) | `Microsoft.ManagedIdentity/userAssignedIdentities/assign/action` | `Managed Identity Operator` | Pull managed identity in the customer resource group | CAPZ attaches the pull identity to every worker VM. Azure requires `assign/action` on an identity before it can be attached to a VM. |
| OS disk encryption with a customer Disk Encryption Set (configured on the node pool) | `Microsoft.Compute/diskEncryptionSets/read` | `Reader` | Disk Encryption Set in the customer resource group | Azure checks read on the DES when the VM create request references it from the OS disk. The service managed identity needs the same `Reader` assignment. |

## See Also

- [Operator Identities Index](README.md)
- [`internal/azure/cluster_scoped_identities_config.go`](../../internal/azure/cluster_scoped_identities_config.go)
