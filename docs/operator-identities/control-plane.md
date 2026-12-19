# HyperShift Control Plane Operator Identity

This operator has a **single** identity: a control plane identity used by
the HyperShift Control Plane Operator (CPO) running in the management
cluster. It does not have a data plane identity.

## Why This Operator Is Needed

The **Control Plane Operator** is the HyperShift component that runs in
each hosted control plane namespace and manages everything in that
control plane: kube-apiserver, etcd, the controller manager, the Cloud
Controller Manager, the KMS plugin, and more. Most of that work happens
only inside Kubernetes and needs no Azure access. The CPO's own Azure
identity is used for one narrow job: **checking that the customer's
network resources are in the same Azure region as the cluster** before
the control plane is considered valid.

## Architecture: What This Identity Actually Does

- **Where it runs:** the CPO runs in the hosted control plane namespace on
  the management cluster, as part of the Hosted Control Plane.
- **Region check:** while it manages the control plane, the CPO keeps
  reading three Azure resources and compares their regions:
  1. the customer's VNet
  2. the customer's NSG
  3. the cluster's managed resource group

  If the regions don't all match, the CPO marks the hosted control plane
  configuration as invalid and the control plane rollout is blocked.

## Control Plane RBAC Permissions

The production role is the ARO HCP built-in role **Azure Red Hat OpenShift
Hosted Control Planes Control Plane Operator**
(`fc0c873f-45e9-4d0d-a7d1-585aab30c6ed`). There is no upstream OpenShift
`CredentialsRequest` for the CPO; the role was created for ARO HCP.

| # | Azure RBAC Permission (Action) | Semantic Meaning | Scope |
|---|---|---|---|
| 1 | `Microsoft.Network/virtualNetworks/read` | Read the customer VNet to get its region for the region-match check. | Customer's VNet |
| 2 | `Microsoft.Network/networkSecurityGroups/read` | Read the customer NSG to get its region for the region-match check. | Customer's NSG |
| 3 | `Microsoft.Resources/subscriptions/resourceGroups/read` | Read the cluster's managed resource group to get its region for the region-match check. | Managed resource group |

> Source: production role definition (`az role definition list --name fc0c873f-45e9-4d0d-a7d1-585aab30c6ed`).
> The DEV custom role "Azure Red Hat OpenShift Control Plane Operator Role - Dev" in
> [`dev-infrastructure/configurations/dev-operator-roles.tmpl.bicepparam`](../../dev-infrastructure/configurations/dev-operator-roles.tmpl.bicepparam)
> grants the same 3 actions.

## See Also

- [Operator Identities Index](README.md)
- [`internal/azure/cluster_scoped_identities_config.go`](../../internal/azure/cluster_scoped_identities_config.go)
