# Cluster API Provider Azure (CAPZ) Identity

This operator has a **single** identity: a control plane identity used by the
Cluster API Provider Azure running in the management cluster. It does not have a
data plane identity.

## Why This Operator Is Needed

Cluster API Provider Azure (CAPZ) is the infrastructure reconciler that
translates Kubernetes `AzureMachine` and `AzureCluster` objects into actual
Azure VMs, NICs, disks, and availability sets on the customer subscription.
HyperShift delegates node lifecycle to CAPZ: when a node pool is scaled up or
down, CAPZ creates or deletes the underlying Azure VMs. Without this identity,
no worker VMs can be created or deleted for HCP node pools.

## Architecture: What This Identity Actually Does

CAPZ runs as a control-plane component on the management cluster alongside the
rest of the Hosted Control Plane. It watches `AzureMachine` objects and
reconciles them against Azure:

1. **Machine provisioning** — creates Azure VMs, managed OS disks, and NICs for
   each `AzureMachine`, then sets `spec.providerID` once the VM is running. If
   a VM reaches a failed state before `spec.providerID` is populated, CAPZ calls
   the Azure `reapply` API to attempt in-place recovery before falling back to
   deletion and re-creation.

2. **Machine deletion** — deletes VMs, NICs, and OS disks when an `AzureMachine`
   is removed (node pool scale-down or cluster deletion).

3. **Availability set management** — creates and manages Azure availability sets
   that back fault-domain distribution for node pool VMs.

4. **Disk encryption** — reads `DiskEncryptionSet` resources when a node pool is
   configured with a customer-managed encryption key.

5. **Load balancer backend pool membership** — joins new VMs into the cluster's
   internal load balancer backend pool so the API server can reach nodes.

## Control Plane RBAC Permissions

| # | Azure RBAC Permission (Action) | Semantic Meaning | Scope |
|---|---|---|---|
| 1 | `Microsoft.Compute/availabilitySets/read`<br>`Microsoft.Compute/availabilitySets/write`<br>`Microsoft.Compute/availabilitySets/delete` | Create, read, update, and delete Azure availability sets that back fault-domain placement for node pool VMs. | Managed resource group |
| 2 | `Microsoft.Compute/disks/read`<br>`Microsoft.Compute/disks/write`<br>`Microsoft.Compute/disks/delete` | Manage managed OS disks attached to worker node VMs (create on scale-up, delete on scale-down). | Managed resource group |
| 3 | `Microsoft.Compute/virtualMachines/read`<br>`Microsoft.Compute/virtualMachines/write`<br>`Microsoft.Compute/virtualMachines/delete` | Create, read, update, and delete Azure VMs for HCP node pool workers; read the VM to populate `spec.providerID` and monitor machine health. | Managed resource group |
| 4 | `Microsoft.Compute/virtualMachines/reapply/action` | Call the Azure VM `reapply` API to attempt in-place recovery when a VM fails to reach a running state before `spec.providerID` is set. Without this, failed VMs can only be recovered by deletion and re-creation, which is slower and may leave orphaned resources. | Managed resource group |
| 5 | `Microsoft.Compute/diskEncryptionSets/read` | Read the customer-managed `DiskEncryptionSet` reference when creating an OS disk for a node pool configured with etcd or disk encryption. | Customer or managed resource group |
| 6 | `Microsoft.Network/networkInterfaces/read`<br>`Microsoft.Network/networkInterfaces/write`<br>`Microsoft.Network/networkInterfaces/delete`<br>`Microsoft.Network/networkInterfaces/join/action` | Create, update, and delete NICs for worker VMs; join a NIC to the VM at creation time. | Managed resource group |
| 7 | `Microsoft.Network/loadBalancers/backendAddressPools/join/action` | Add a node NIC to the cluster's internal load balancer backend pool so the HCP API server can reach the node. | Managed resource group |
| 8 | `Microsoft.Network/virtualNetworks/subnets/join/action` | Join new NICs into the customer's subnet at VM creation time. | Customer resource group |
