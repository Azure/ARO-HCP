# Configuration Management
The [ARO Tools Documentation](https://github.com/Azure/ARO-Tools/blob/main/config/README.md) explains in greater detail how the configuration templates are used.
It is important to note that these configuration files are **Go templates** and are not valid YAML until they are rendered. The `.yaml` file extension can therefore be misleading, and linters may not catch issues caused by template syntax versus YAML syntax. Use the ARO-Tools library to render these files.

## Purpose of Configuration Management Strategy
Managing configuration effectively is crucial for ensuring that deployments remain consistent and adaptable to various environments. Configuration data for every aspect of ARO HCP is stored in a configuration file and used for infrastructure and service deployments alike.

Nested YAML structures, override layers, and region-agnostic templating of config values allow sharing common configuration elements across environments and regions. These mechanisms provide the flexibility to adapt settings for a specific cloud, environment, or region when necessary. The configuration structure is enforced by a schema, ensuring the correctness of the configuration while allowing for elaborate override scenarios.

## Nested YAML Structure

Once the templates are rendered ARO HCP configuration is available in YAML format, allowing for a structured representation of settings. The configuration supports nested structures, enabling hierarchical organization of properties and logical grouping of related settings.

```yaml
...
frontend:
  cosmosDB:
    name: arohcp-rp
    private: true
    zoneRedundantMode: 'Auto'
  cert:
    name: frontend-cert
    issuer: OneCertV2-PublicCA
...
```

## Override Layers

Configuration properties are embedded into a layered structure within the configuration file. This layering approach enables reusability of common configuration settings while allowing targeted overrides for specific clouds, environments, and regions.

### Layers

- **Default**: This is the base layer of the configuration. It should contain options that apply to most clouds, environments, and regions.
- **Cloud**: This layer holds overrides relevant to a specific Azure cloud, such as `public` or `fairfax`. There is a dedicated cloud named `dev` that can be used to dev purposes in the public cloud. The main purpose of `dev` is to keep `public` cloud settings clean and free of development-related overrides.
- **Environments**: This layer provides overrides for a specific deployment environment within a cloud. Examples include `dev`, `pers`, `integration`, `stage`, and `production`.
- **Region**: This layer holds overrides for a specific region within a deployment environment, allowing for fine-tuned configuration adjustments.

### Base Structure

Below is an example representation:

```yaml
defaults:
  <configuration goes here>
clouds:
  public:
    defaults:
      <configuration goes here>
    environments:
      prod:
        defaults:
          <configuration goes here>
        regions:
          westus3:
            <configuration goes here>
          <other-region>:
            ...
      <other-env>:
        ...
  fairfax:
    ...
```

### Partial Configuration

Configuration in layers can be partial, meaning not all required fields need to be defined in every level if they do not make sense in that context. As long as all layers together eventually provide the necessary fields, the configuration remains valid.

```yaml
defaults:
  frontend:
    cosmosDB:
      private: true                        (1)
      zoneRedundantMode: 'Auto'            (2)
clouds:
  public:
    defaults: {}
    environments:
      dev:
        defaults:
          frontend:
            cosmosDB:
              private: false               (3)
              name: arohcp-rp-dev          (4)
      prod:
        defaults:
          frontend:
            cosmosDB:
              name: arohcp-rp-prod         (5)
```

In this example:

- The global defaults (1) and (2) set `private: true` and `zoneRedundantMode: 'Auto'` for all Cosmos DB instances, as these are generally good settings for almost all Cosmos DB instances.
- The Cosmos DB name is not set in the global defaults, as each deployment requires a unique name.
- In the `public` cloud `dev` environment, the `private` (3) setting is overridden to `false` to make it easier for developers to access their Cosmos DB instance. The DB `name` (4) is introduced at this level, as it is unique to the environment.
- In the `public` cloud `prod` environment, only the `name` (5) is overridden and the inherited `private` and `zoneRedundantMode` settings from the global defaults remain unchanged.

## Region Agnostic Template Variables

Certain configuration fields require unique values within a deployment environment or even an Azure cloud. For example, **Key Vault names** must be unique within an Azure cloud, while **management cluster names** must be unique within a deployment environment.

To prevent repetitive declarations of such values, templating can be used within the configuration. Templating is supported via Go templates in property values, allowing dynamic value substitution based on contextual variables:

- **`ctx.cloud`**: The identifier we use in configuration to refer to the cloud, under `clouds` in the `config.yaml`.
  - Common values are 'dev', 'public', and 'ff'.
- **`ctx.environment`**: The identifier we use in configuration to refer to the environment, under `environments` in the `config.yaml`.
  - Common values are 'int', 'stg', 'prod'.
- **`ctx.region`**: The full Azure region name.
  - Length: up to 20 characters long.
  - Consists of letters and digits. Starts with a letter.
- **`ctx.regionShort`**: A shorter version of the region name.
  - Length: 2 to 4 characters.
  - Consists of letters and digits. Starts with a letter.
- **`ctx.stamp`**: The numerical value to enumerate the instances of management clusters.
  - Relates to the [EV2 stamp](terminology.md#ev2-stamp).
  - Usually starts with 1
- **`ev2.${ev2 central config config variable}$`**: Additional variables provided by the EV2 central configuration
  - The ARO-Tools repository provides a subset of the real EV2 central configuration as an [additional region agnostic configuration layer](https://github.com/Azure/ARO-Tools/blob/main/config/ev2config/config.yaml) which works also in RH DEV environment deployments.
  - Variable paths are prefixed with `ev2.` to avoid conflicts with other configuration variables, e.g. `ev2.availabilityZoneCount`
  - Refer to the ARO-Tools [configuration README](https://github.com/Azure/ARO-Tools/blob/main/pkg/config/ev2config/README.md) to learn more about supported EV2 variables and how to add additional ones.
  - EV2 variables can be used for tooling scripts by looking them up with `tooling/templatize/templatize-$(uname -m) ev2lookup`.

Using these variables, configuration files can remain mostly **region-agnostic**, avoiding almost all regional overrides.

In this example the name of the Cosmos DB instance is defined by using the `ctx.regionShort` template variable. This ensures that the Cosmos DB name is unique within the region.

```yaml
$schema: config.schema.json
defaults:
  frontend:
    cosmosDB:
      ...
      name: arohcp-rp-{{ .ctx.regionShort }}
```

## Configuration Best Practices

- **Avoid Hardcoding**: Use templating to avoid hardcoding values that are unique to a region or environment. Also avoid hardcoding values if they are repeated in various contexts, e.g. a deployment script, Helm chart or Bicep template.
- **Check name restrictions**: Ensure that the names of resources are compliant with Azure naming restrictions, especially when constructing names with templating using `{{ .ctx }}`. We have plans to improve configuration validation to catch these issues automatically.
- **Be aware of the scope of name uniqueness**: Understand the scope of uniqueness for resource names and use appropriate measures like resourcename prefixes and templating. For example
  - Key Vault names must be unique within an Azure cloud - this is an Azure restriction
  - management cluster names must be unique within a deployment environment - this is an architectural restriction

## Using Configuration

Configuration settings can be used in [pipeline files](pipeline-concept.md) and [bicepparam files](bicep.md) to customize service and infra deployments.

### Pipelines

Individual configuration properties can be referenced in pipeline files for use in shell steps:

```yaml
steps:
  - ...
    action: Shell
    variables:
    - name: FRONTEND_COSMOS_DB_NAME
      configRef: frontend.cosmosDB.name
```

For more details on shell steps, refer to the [Shell Step Documentation](pipeline-concept.md#shell-step).

### Bicep Templates

To use configuration values for Bicep templates, [bicepparam](bicep.md#parameters) files are processed as **Go templates**, allowing configuration lookups using the following syntax:

```bicep
param rpCosmosDbName = '{{ .frontend.cosmosDB.name }}' // quote strings ...
param rpCosmosDbPrivate = {{ .frontend.cosmosDB.private }} // ... but not boolean or number values
```

For string parameters constrained by Bicep `@allowed`, wrap the value in `any()`, for example `param eventHubSku = any('{{ .auditLogsEventHub.sku }}')`. EV2 compiles parameter files with `__path.to.value__` placeholders and substitutes the configuration values afterward. The cast lets the placeholder compile while retaining the allowed-value constraint in the ARM template; the configuration schema validates the configured value.

### Limitations

- Only **basic fields** (string, boolean, or number types) should be referenced from pipeline files and Bicepparam files. Complex data types do not translate well to EV2 configuration settings right now.
- Avoid using **arrays** in configuration. Instead, represent arrays as a list of comma separated values and parse them in Bicep templates using the `csvToArray` function from `modules/common.bicep`. Arrays do not translate well to EV2 configuration settings right now.

## Management Controller Scheduling

`mgmt.scheduling.role` selects the `aro-hcp.azure.com/role` node label for
`mgmt-agent` and `kube-applier`. Supported roles are `infra` (the default) and
`system`. Helm derives their single pod toleration from the role: `infra` uses
`infra=true:NoSchedule`, and `system` uses `CriticalAddonsOnly=true:NoSchedule`.
The operator is always `Equal`, the value `"true"`, and the effect `NoSchedule`.

These settings do not change node pools or the scheduling of other workloads.

## Swift Management VNet Identity

`mgmt.swiftVnetIdentityResourceId` selects a user-assigned managed identity for
management VNet creation and tagging. An empty value uses the global deployment
identity. The `swift-vnet-permissions` step grants the selected identity Network
Contributor and Tag Contributor on the management resource group and exports its
resource ID to both the `swift-vnet` Shell launcher and its nested VNet container.
Other deployment steps retain their existing identities.
When the override is non-empty, this step also grants Azure Container Instances
Contributor Role to the selected identity on the management resource group for
nested-container creation, inspection, logs and cleanup. Empty overrides do not
add this grant.

Environment-specific identity selections belong in the private
`sdp-pipelines/hcp/config.msft.sensitive.clouds-overlay.yaml` overlay.
Keep the ARO-HCP default empty so the override is opt-in. If an override selects
an identity shared with PROD, both the Shell launcher and the temporary container
run with that identity's existing privileges, including any PROD access. Limit
that selection to the required deployment environment and region.

Before deployment, verify that EV2 can attach the selected identity to the Shell
launcher and that the selected identity can assign itself to the nested container
(`Microsoft.ManagedIdentity/userAssignedIdentities/assign/action`). These
identity-assignment permissions are not granted by `swift-vnet-permissions`.
The ARM deployment must be authorized to read the identity and assign the Network,
Tag and, for a non-empty override, Container Instances Contributor roles on the
management resource group. The default global launcher retains its existing
container-management permissions.

SWIFTv2 uses the onboarded writer identity to stamp `CreatorServiceName` on the
management VNet. DNC validates that value against the customer subnet's SAL
ownership. The [ARO SWIFT architecture reference](https://eng.ms/docs/cloud-ai-platform/azure-core/azure-cloud-native-and-management-platform/control-plane-bburns/azure-red-hat-openshift/azure-redhat-openshift-team-doc/hcp/components-and-architecture/swift-networking-information)
documents support for adding the security tag day-2.

Deploy both the `swift-vnet-permissions` and `swift-vnet` steps for each affected
stamp, record the selected identity's VNet write, and verify effective ownership
and SWIFT network readiness. A successful write alone does not prove that an
existing AKS stamp is repaired. Confirm the supported remediation with AKS Network:
day-2 stamping may not be sufficient for an already affected stamp, but recreation
is not a universal prerequisite. Any destructive stamp or VNet recreation requires
a separate approved operation. Verify a SWIFT-enabled E2E scenario before
increasing concurrency.

After AKS Network registers the intended deployment identity, remove the private
regional override to restore the empty default, deploy both steps, and repeat
verification. Remove the temporary identity's role assignments after successful cutback.
Incremental ARM deployments do not automatically remove superseded role assignments.

## Global ACR Home Region

`acr.location` sets the home region of the global ACRs (`svc`, `ocp` and
`ocpControlPlaneEmbargo`) and of their purge tasks, diagnostics workspaces and
dashboards. An empty value uses `global.region`. Keep the ARO-HCP default empty
so the override is opt-in. Environment-specific values belong in the private
`sdp-pipelines/hcp/config.msft.sensitive.clouds-overlay.yaml` overlay.

Azure resources cannot move to another region in place. When overriding
`acr.location` for an environment whose registries already exist, also set new
`acr.*.name` values, plus new diagnostics workspace and dashboard names if those
are enabled. Migrate images and consumers to the new registries before removing
the old ones.

### Renaming a Global ACR

When changing an `acr.*.name`, set `acr.*.previousName` to the old name in the
same change. The old registry must be in the same resource group as the new one.
While `previousName` is set, the service and management clusters keep pull access
to the old registry, their image registry policy still allows images from it, and
Cluster Service and the backend keep token management on the old OCP registry, so
workloads that still reference the old registry keep working until they move to
the new one. Do not add the old registry to
`imageRegistryPolicy.extraAllowedRegistries`.

Setting `previousName` also changes the parameters of the service and management
cluster deployments, so incremental rollouts run them again and grant access to the
new registry. Without it, incremental rollouts skip those deployments, because the
registry IDs reach them only as outputs of the global deployment, and workloads
move to a registry their clusters cannot pull from.

Once nothing uses the old registry, clear `previousName`. The next deployments
remove the clusters' access to the old registry and remove it from the image
registry policy, which then denies new pods that reference it. Clear it before
deleting the old registry, because the cluster deployments fail if a registry
named in `previousName` does not exist.

## Schema

The structure of the configuration is strictly defined by a [JSON schema](https://json-schema.org/) to ensure correctness, enforce required fields, and enable validation. This schema is maintained in [config.schema.json](../config/config.schema.json) and dictates the format of the YAML configuration, including supported properties, nested structures, and allowed values.

By enforcing a schema, configuration files remain predictable and can be automatically validated before deployment, reducing misconfigurations and ensuring consistency across environments.

Environments that ingest billing events during failover configure `billing.bcdr`
in their overlay. It identifies the destination Kusto cluster, its resource group
and region, and the source Event Hub namespace and resource group. Omit the
block in environments without BCDR ingestion; when present, all five settings
are required.

## Current Configuration Files

- **[config.yaml](../config/config.yaml)** - Contains the baseline configuration for all ARO HCP environments and Red Hat development environment specific configuration under `clouds.dev`
  - **pers**: personal DEV environment - used by developers to create new personal ARO HCP instances.
  - **perf**: personal perfscale environment - used by the perfscale team to create new ARO HCP instances with production grade management cluster settings
- **[ADO sdp-pipelines/hcp/config.msft.sensitive.clouds-overlay.yaml](https://dev.azure.com/msazure/AzureRedHatOpenShift/_git/sdp-pipelines?path=/hcp/config.msft.sensitive.clouds-overlay.yaml)** - Contains the configuration overlay for the Microsoft deployment environments, adding MSFT specific settings to the baseline configuration.
  - **int**: MSIT INT environment - a dedicated environment for testing EV2 deployments and MISE.
  - **stg**: MSFT STAGE environment - a dedicated environment for testing AME specific features before promoting to production.

## Update Configuration

1. Update the respective YAML file and run:

   ```sh
   make -C config materialize
   ```

2. Inspect the effects of the changes in the materialized configuration files.
3. Commit the materialized files, open a PR, review, and merge.

Check [Propagate Configuration Changes](#propagate-configuration-changes) for more details.

## Propagate Configuration Changes

Propagation of configuration changes varies depending on the environment:

- **[config.yaml](../config/config.yaml)**:
  - personal development environments (**pers**) are fully controlled by developers. If there are relevant changes, notify developers so they can apply updates manually.

- **[ADO sdp-pipelines/hcp/config.msft.sensitive.clouds-overlay.yaml](https://dev.azure.com/msazure/AzureRedHatOpenShift/_git/sdp-pipelines?path=/hcp/config.msft.sensitive.clouds-overlay.yaml)**:
  - This file serves as a `clouds.public` override to the [ARO HCP baseline configuration](../config/config.yaml) for Microsoft environments.
  - Propagation is **not automated**.
  - Refer to the [EV2 deployment documentation](ev2-deployment.md) for details on how to prepare and trigger a deployment.
