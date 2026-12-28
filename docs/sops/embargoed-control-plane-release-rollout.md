# Rolling Out an Embargoed Control Plane Release

Use this procedure when OCP provides a control plane fix under embargo and Cincinnati does not publish the release. The backend maps this **out-of-band version** to a private release image by digest. NodePools stay on the public release.

Deploy the backend first. Then pin the affected channels and verify the upgrades in EV2 waves. Once each channel offers a public release with the fix, clear its pin.

## Prerequisites

- Get the exact payload version and release image digest from OCP for each affected minor version. If available, also get the first public version confirmed to contain the fix.
- Check access to the [EV2 pipelines](https://aka.ms/arohcp-pipelines) and the [release dashboard](https://releases.dev.aro.azure-test.net/releases/versions).
- Confirm you can run **Pin control plane rollout version** in batch mode.
- Check Kusto access to `cosmosResourceSnapshots` in each target environment.

## Procedure

### 1. Add the allowlist entries

Add each version and digest to `defaultOutOfBandControlPlaneReleaseImages` in [cpoutofband.go](../../internal/cpoutofband/cpoutofband.go). See [PR #8394](https://github.com/Azure/ARO-HCP/pull/8394) for an example.

```go
"4.20.48-assembly.art2026120101": fmt.Sprintf("%s@sha256:c68b5bb5be9d0ec3cd5731dd52cba82485b76e4a4addd63ef0c093732cb40c6f", ocpReleaseImagesPrivRepository),
```

- Copy the payload version verbatim. A mismatch prevents the rollout from recognizing completed upgrades.
- Use canonical SemVer without build metadata. Geneva Actions reject build metadata.
- Use the full image digest without a tag. Invalid allowlist entries prevent backend startup.

### 2. Roll out the backend

Deploy the backend through EV2 (int → stg → prod). Record the backend version that includes the allowlist change. Each region is ready for pinning once that build is deployed there and its [E2E tests](../ci/ev2-integration.md) pass.

### 3. Prepare the channel pins

Prepare one CSV row per channel (`candidate`, `fast`, `stable`) for every affected minor version. Copy `smeexactversion` from the allowlist.

The pin releases automatically when the channel's best public version **exceeds** `smeuntilexactversion`. If set, this threshold must be at least the pinned version. Choose the threshold for each minor version as shown below for `4.20.48-assembly.art2026120101`.

| First public release with the fix | `smeuntilexactversion` | Rule |
| --- | --- | --- |
| Unconfirmed | Leave empty | Clear the pin manually in step 5. |
| `4.20.48` | `4.20.48-assembly.art2026120101` | For the same patch number, use the out-of-band version itself. |
| `4.20.50` | `4.20.49` | For a later patch, use the preceding public patch number. |

Use the column order `smechannelid,smerolloutpinmode,smeexactversion,smeuntilexactversion`. This example leaves the threshold empty for all three channels.

```csv
candidate-4.20,Set,4.20.48-assembly.art2026120101,
fast-4.20,Set,4.20.48-assembly.art2026120101,
stable-4.20,Set,4.20.48-assembly.art2026120101,
```

### 4. Roll out in waves

Follow EV2 Safe Deployment Practices (SDP) from int to stg to prod. In prod, start with the canary regions (`eastus2euap`, `centraluseuap`), then follow the EV2 wave order. Regions in the same wave can run in parallel.

Repeat this checklist for each region. To interrupt the rollout, see [Stopping a rollout](#stopping-a-rollout).

#### Before pinning

- Check the [release dashboard](https://releases.dev.aro.azure-test.net/releases/versions) for the backend version deployed in this region. Confirm it includes the allowlist change and the regional E2E tests passed.
- Run the [cluster inventory](#cluster-inventory-and-progress). Record the count per channel and use the [per-cluster view](#per-cluster-view) to identify individual pins and experimental exact-version overrides. Track these clusters separately.
- Run the [channel query](#channel-status). Verify that every affected channel has a recent snapshot. Resolve any [missing snapshots](#missing-snapshots) before proceeding.
- `Set` replaces the current pin. If this release supersedes an earlier embargo build, confirm `pin.exactVersion` matches that earlier build. Resolve any unrelated pins before proceeding.
- Compare each version in `desiredCounts` with the target using SemVer. **Stop if any desired version is higher.** Pinning can downgrade a cluster from public `4.20.48` to `4.20.48-assembly.*`.
- If you set an automatic release threshold, check whether `bestPublic` already exceeds it. If so, the pin would be inactive. Verify whether the channel already offers the fix.

#### Pin the channels

> [!WARNING]
> Compare each `smeexactversion` with the deployed allowlist key verbatim. Geneva Actions can accept an unknown version, which blocks new installs and upgrades.

- Run **Pin control plane rollout version** in batch mode using the [CSV from step 3](#3-prepare-the-channel-pins).
- Rerun the [channel query](#channel-status). Verify `pin.exactVersion` matches the allowlist key and `pin.untilExactVersion` matches the CSV. Record the region, channels and pins in the incident ticket for [cleanup](#5-release-the-pins).

#### Verify completion

The backend starts with canary clusters in each region. It counts a cluster as successful after more than an hour on target. By default, it counts an upgrade as failed after two hours without reaching the target.

- Compare the [progress query](#cluster-inventory-and-progress) totals with the recorded inventory per channel. Investigate missing clusters, `missing` snapshots and unexpected count changes. An empty result alone cannot confirm completion.
- Use the [per-cluster view](#per-cluster-view) to check outstanding upgrades. See [Stalled upgrades](#stalled-upgrades) if progress stops.
- If a pin releases mid-rollout, count a `pending` cluster as `done` only if the per-cluster view shows `Completed` on a public version confirmed to contain the fix.
- **Move to the next wave** once every cluster covered by the channel rollout in this wave is `done`. No additional readiness wait is required.

### 5. Release the pins

When OCP confirms the public fix, revisit each region and channel in the incident ticket. Rerun the [channel query](#channel-status). Clear the pin only when `bestPublic` is newer than the out-of-band version **and contains the fix**. If the first fixed release is `4.20.50`, keep the pin while the channel still offers `4.20.49`. Check `stable` separately because it normally trails by one patch.

Clear even automatically released pins. They remain stored and can reactivate if the public version drops. Verify `pin.exactVersion` still matches this rollout’s out-of-band version, then run **Pin control plane rollout version** in batch mode with one `Clear` row per affected channel in that region.

```csv
candidate-4.20,Clear,,
fast-4.20,Clear,,
stable-4.20,Clear,,
```

Verify that `pin.exactVersion` is absent for each cleared channel and mark it cleared in the ticket. Clusters follow the public release through the normal rollout waves.

## Stopping a rollout

Stop pinning new regions. Rollouts in pinned regions continue. [Clear each pin](#5-release-the-pins) only after confirming that the channel's current `bestPublic` contains the fix. After `Clear`, new installs use that release and existing clusters move to it in waves.

## Troubleshooting

### Stalled upgrades

Check `conditions` and `failures` in the [channel query](#channel-status). The backend pauses progressive assignments for that channel in the region when the failure count exceeds `max(2, 5% of clusters targeting the version)`.

Investigate the affected clusters and fix the cause. Assignments resume automatically once failures fall within budget and the rollout gates allow progress. Assigning the same version again does not restart a failed upgrade.

### Forcing individual cluster upgrades

> [!WARNING]
> This bypasses rollout waves and the failure budget. Use it only after confirming the fix on one cluster and verifying that the channel pin is still active.

1. Copy `smehcpresourceid` for each selected cluster from the [per-cluster view](#per-cluster-view).
2. Run **Pin cluster version** in batch mode with columns `smehcpresourceid,smeexactversion,smeuntilexactversion`. Set both version fields to the channel's pinned out-of-band version. The backend assigns that version and [clears the individual pin immediately](#single-cluster-pins).
3. Rerun the per-cluster view. Verify each selected cluster reaches `done` and its individual `pin.exactVersion` is absent.

### Missing snapshots

Check the environment, region and channel names in the [Kusto queries](#kusto-queries). Both queries only show snapshots from the last three hours. After the log forwarder switches to `AllAroHcpLogs`, use that entity group in place of `AllServiceLogs`.

## Kusto queries

For both queries, replace `<environment>` with `int`, `stg` or `prod` and `<region>` with the Azure region name.

### Channel status

List every affected channel in the `resourceName` filter.

```kusto
macro-expand AllServiceLogs as logs
(
    logs.cosmosResourceSnapshots
    | where timestamp > ago(3h)
    | where environment == "<environment>" and region == "<region>"
    | where cosmosContainer == "fleet"
    | where resourceType =~ "Microsoft.RedHatOpenShift/controlPlaneVersionRollouts"
    | where resourceName in~ ("candidate-4.20", "fast-4.20", "stable-4.20")
    | summarize arg_max(timestamp, *) by environment, region, resourceName
    | extend spec = content.properties.spec, rollout = content.properties.status
    | project timestamp, channel = resourceName, bestPublic = tostring(spec.bestExactVersion),
              pin = spec.pinnedVersion, desiredCounts = rollout.clusterCountByDesiredExactVersion,
              failures = rollout.failedClusterCountByDesiredExactVersion, conditions = rollout.conditions
)
```

### Cluster inventory and progress

Set `pinned` to the channel and version pairs from your CSV. The query groups non-deleting clusters by channel and checks the latest HostedCluster history entry. `missing` means the service provider or HostedCluster snapshot is unavailable.

```kusto
let pinned = datatable(channel:string, oobVersion:string)
[
    "candidate-4.20", "4.20.48-assembly.art2026120101",
    "fast-4.20",      "4.20.48-assembly.art2026120101",
    "stable-4.20",    "4.20.48-assembly.art2026120101"
];
macro-expand AllServiceLogs as logs
(
    logs.cosmosResourceSnapshots
    | where timestamp > ago(3h)
    | where environment == "<environment>" and region == "<region>"
    | where (cosmosContainer == "resources" and resourceType in~ (
                "Microsoft.RedHatOpenShift/hcpOpenShiftClusters",
                "Microsoft.RedHatOpenShift/hcpOpenShiftClusters/serviceProviderClusters"))
         or (cosmosContainer == "kubeApplier" and resourceName =~ "readonlyhypershifthostedcluster")
    | extend id = tolower(resourceID)
    | summarize arg_max(timestamp, content, resourceType) by id, region
    | extend hcpID = replace_regex(id, @"/(serviceproviderclusters|readdesires)/[^/]+$", "")
    | summarize cluster = take_anyif(content.properties, id == hcpID),
                sp = take_anyif(content.properties.spec, resourceType endswith "/serviceProviderClusters"),
                hc = take_anyif(content.properties.status.kubeContent, resourceType endswith "/readDesires")
        by hcpID, region
    | where isnotempty(cluster) and isempty(cluster.serviceProviderProperties.deletionTimestamp)
    | extend requested = cluster.customerProperties.version,
             desired = tostring(sp.control_plane_version.desired_version),
             pin = sp.pinnedVersion,
             override = tostring(cluster.serviceProviderProperties.experimentalFeatures.controlPlaneExactVersion)
    | extend minor = coalesce(extract(@"^([0-9]+\.[0-9]+)", 1, desired), extract(@"-([0-9]+\.[0-9]+)$", 1, tostring(hc.spec.channel)), tostring(requested.id))
    | extend channel = strcat(requested.channelGroup, "-", minor)
    | join kind=inner pinned on channel
    | extend lastUpdate = hc.status.controlPlaneVersion.history[0]
    | extend rolloutState = case(
        isempty(sp) or isempty(hc), "missing",
        tostring(lastUpdate.version) == oobVersion and tostring(lastUpdate.state) == "Completed", "done",
        tostring(lastUpdate.version) == oobVersion, "upgrading",
        "pending")
    | summarize clusters = count(), versions = make_set(tostring(lastUpdate.version)) by region, channel, rolloutState
)
```

#### Per-cluster view

Replace the final `| summarize` line above with the following lines. Keep the closing parenthesis. Check `pin.exactVersion` for individual pins and `override` for experimental exact versions. To show only outstanding clusters, add `| where rolloutState != "done"` before `| project`.

```kusto
    | project smehcpresourceid = hcpID, channel, pin, override, desired, rolloutState,
              version = tostring(lastUpdate.version), state = tostring(lastUpdate.state)
```

## Background

### How out-of-band versions work

The backend sets `spec.controlPlaneRelease.image` to the allowlisted digest and adds the `force-upgrade-to` annotation. On creation it sends the channel's best public version to Cluster Service, which rejects unknown versions.

`spec.release.image` continues to follow the best public version. When that version changes, in-cluster components rendered from `spec.release` (such as ingress or OVN) can update across all pinned clusters at once. The channel pin leaves NodePools unchanged.

### Channel pins

An [active channel pin](../../internal/utils/apihelpers/version.go) sets the target for progressive upgrades, new installs and minor upgrades. An active individual pin or an experimental exact version can keep a cluster on a different version. The experimental `Immediate` policy bypasses progressive rollout gates.

### Single-cluster pins

A single-cluster pin releases when the channel's effective version **reaches or exceeds** the threshold. An active channel pin makes its target the effective version. This is why setting both cluster fields to that target releases the individual pin immediately.

**Pin cluster version** cannot clear an individual pin manually. It sends an empty `smeexactversion` as `""`, which the API rejects.

### Infrastructure and implementation references

| Component | PR |
| --- | --- |
| Embargo ACR, pull permissions and registry policy | [#8235](https://github.com/Azure/ARO-HCP/pull/8235) |
| HyperShift registry overrides for the embargo ACR | [#8254](https://github.com/Azure/ARO-HCP/pull/8254) |
| HyperShift control plane release pull secret | [#8355](https://github.com/Azure/ARO-HCP/pull/8355) |
| Out-of-band release image allowlist | [#8240](https://github.com/Azure/ARO-HCP/pull/8240) |
| Progressive channel pin | [#8238](https://github.com/Azure/ARO-HCP/pull/8238) |
| Single-cluster pin | [#7162](https://github.com/Azure/ARO-HCP/pull/7162) |
