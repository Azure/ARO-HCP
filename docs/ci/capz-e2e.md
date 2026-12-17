# CAPZ E2E Jobs

The `capz-e2e` variant of the ARO-HCP ci-operator configuration (`Azure-ARO-HCP-main__capz-e2e.yaml` in `openshift/release`) runs a different kind of test than the rest of ARO HCP CI. Instead of exercising the ARO-HCP RP with the Go E2E suite, it checks that Cluster API Provider Azure (CAPZ) can create, verify and delete an ARO HCP hosted cluster through the public RP API. The test logic lives in the `stolostron/cluster-api-installer` and `stolostron/capi-tests` repositories and is maintained by the CAPZ team, who are the approvers of the `capz-arohcp-*` steps in the step registry. This page describes only how those jobs borrow ARO HCP CI infrastructure, so that people changing slots, mock identities or environments know the jobs exist and what they depend on.

## What The Jobs Do

Both jobs follow the same shape. A small AKS cluster is created as the CAPI management cluster, the CAPI, CAPZ and ASO controllers are installed on it, and CAPZ manifests are generated and applied against an ARO HCP frontend. The job waits for the hosted cluster to come up, verifies its nodes and operators, deletes it and checks that its Azure resources are gone. Each of these phases is a `capz-arohcp-*` step, and the post steps always run a safety-net teardown and clean up role assignments left on the identities the cluster used.

| Job | Trigger | Target environment |
| :-- | :------ | :----------------- |
| `capz-e2e-dev` (presubmit) | Optional, run manually with `/test capz-e2e-dev` | A DEV environment provisioned by the job itself, so unmerged changes are exercised |
| `capz-e2e-production` (periodic) | Weekday schedule, reports to the CAPZ team's Slack channel | The existing PROD environment, with no ARO-HCP provisioning |
| `capz-e2e-images` (presubmit) | Only on request with `/test capz-e2e-images`; it never runs automatically | None; it only builds the service images that `capz-e2e-dev` deploys |

The `stolostron/capi-tests` repository also has its own periodic copy of the PROD flow in `openshift/release`. It stops after generating the manifests and is owned by the CAPZ team.

## Where It Touches ARO HCP CI

**Environment provisioning (DEV only).** `capz-e2e-dev` uses the same `aro-hcp-provision-environment` and `aro-hcp-deprovision-environment` steps as the E2E jobs, deploying the `ci01` environment with the images built by `capz-e2e-images`. Region selection is pinned rather than weighted, see [DEV CI Regional Load Management](dev-region-load-management.md).

**Slots.** Every CAPZ consumer (`capz-e2e-dev`, `capz-e2e-production` and the two `stolostron/capi-tests` PROD jobs) acquires a slot with the `aro-hcp-lease-acquire` step and releases it with `aro-hcp-lease-release`, like any other E2E job (see the [slot-manager design](../../test/cmd/aro-hcp-tests/slot-manager/DESIGN.md)). The CAPZ steps take everything from the slot environment: `CUSTOMER_SUBSCRIPTION_ID` and `SELECTED_CLUSTER_PROFILE_DIR` for the subscription the hosted cluster and the AKS management cluster are created in and the credentials to use, `LEASED_MSI_CONTAINERS` for the hosted cluster's managed identities (the same [E2E identity](slot-assets.md#e2e-identities) assets the Go E2E jobs use), and `SELECTED_LOCATION` for the region of the AKS cluster and the hosted cluster. A CAPZ run therefore counts against the [capacity](e2e-capacity.md) budget like any other run. If CAPZ's own deletion of the cluster fails, role assignments can stay behind on the container's identities, which is why a post step removes everything scoped to the container's resource group.

**PROD pool.** The PROD jobs select the dedicated `capz` pool with `POOL_SELECTOR: slots.aro-hcp.azure.com/consumer=capz-prod` and name no subscription: the catalog decides which subscription backs that label (Prod - 05 today), and the jobs follow it. The pool has five slots of one identity container each, which bounds CAPZ at five concurrent hosted clusters, and no other job selects it. Three properties of CAPZ constrain it:

- **Region.** The hosted cluster must be created in a region where PROD offers `Microsoft.RedHatOpenShift/HCPOpenShiftClusters`; `westus3` is not one. The PROD jobs pin `MULTISTAGE_PARAM_OVERRIDE_LOCATION: brazilsouth`. `uksouth` has very little compute capacity.
- **Identity container region.** CAPZ declares the leased identities as ASO `UserAssignedIdentity` resources (`detach-on-delete`) at `MSI_REGION`, and Azure rejects a different location for an identity that already exists. `MSI_REGION` therefore has to be the region the pool's containers were provisioned in (`provisioning_region`, which defaults to the pool's `region`), not the run's region. `write-env` defaults it to `SELECTED_LOCATION`, which is only correct when the run always happens in the containers' region, as in `capz-e2e-dev` today. The PROD jobs set `MSI_REGION: uksouth` explicitly, and a job that draws regions needs the same, until slot-manager exports the containers' region.
- **Node pool VM size.** The node pool size is fixed in the `cluster-api-installer` templates (`Standard_D4s_v5`). `Standard_D4s_v3` is deprecated and reports `NotAvailableForSubscription` in the MCA PROD subscriptions (Prod - 02 to Prod - 05), where the node pool then never provisions. Check that the size is available in a subscription before adding a CAPZ pool to it.

**Cleanup.** The hosted cluster's resource group is tagged so the usual sweepers can remove it if the job is aborted, see [CI Cleanup](cleanup.md). The jobs also run their own pre-test cleanup of leftovers from earlier aborted runs.

**Credentials.** The jobs read their Azure credentials from the same cluster profile secrets as the other ARO HCP jobs (`aro-hcp-dev` for DEV, `aro-hcp-prod-rh` for PROD), through `SELECTED_CLUSTER_PROFILE_DIR`.

## Migrating The DEV Job To ci02

The PROD jobs already take their subscription, identity container, credentials and region from a slot. What remains is the DEV job: it runs on `ci01` with a subscription list copied from `e2e-parallel`, and the goal is `ci02` instead. The `ci02` environment is the right home: it is smaller and cheaper per run (see [Service Cluster Consolidation](system-pool-only.md)), and the `dev-xs` catalog entry for `shard4` already says it exists for upgrade and CAPZ on-demand testing, with room for the CAPZ job next to the upgrade presubmit.

This section is a working checklist for the CAPZ team and should be removed once the DEV job is migrated. Everything in it comes from reading `Azure-ARO-HCP-main__capz-e2e.yaml` and the `capz-arohcp-*` steps.

### `capz-e2e-dev`

| Where | Today | Needed |
| :---- | :---- | :----- |
| `ARO_HCP_DEPLOY_ENV` and `ALLOWED_SUBSCRIPTIONS` | `ci01` with the four subscriptions of the `dev` environment's first shards, copied from `e2e-parallel` | `ci02`, and the subscription of the `dev-xs` pool (the one `e2e-parallel-inplace-upgrade` uses). Check the pool's `slot_count` leaves headroom for both jobs. |
| Region | `MULTISTAGE_PARAM_OVERRIDE_LOCATION` pins `westus3`; the steps take the region from the slot's `SELECTED_LOCATION` | Decide whether to keep a fixed region or move to `LOCATION_WEIGHTS` like the other `ci02` jobs. The steps follow the slot's region, so weights should work, but the `dev-xs` pool provisions its identity containers only in `westus3` (`provisioning_region`), whatever region a run draws. With weights, `MSI_REGION` would default to the drawn region (`centralus`, `canadacentral`) and hit the ASO location mismatch described above, so set `MSI_REGION: westus3` explicitly until slot-manager exports the containers' region. See [DEV CI Regional Load Management](dev-region-load-management.md). |
| `capz-arohcp-dev-setup` | Reads `infra-<env>-subscription-id` from the cluster profile secret | Confirm the `ci02` key exists, or use `INFRA_SUBSCRIPTION_ID`, which the slot environment already publishes for the environment's infrastructure subscription. |
| Network access for the management cluster | Adds an inbound rule `allow-istio-ingress-aks-mgmt` at fixed priority `1001` to the service cluster's node NSG, never removed | Fine while the environment is created and deleted per run. It will collide as soon as two runs share an environment or the job moves to a persistent one, so the CAPZ and ARO HCP teams should agree on a different way to reach the frontend. |
| `releases` stanza | Pins 4.19 integration releases, which the `main` and `e2e` configs do not have | Drop it unless something in the steps needs the payload. |

### Shared step behaviour

The `capz-arohcp-*` steps are thin wrappers around the generic `capz-test-*` ones (the commands are symlinks), which the `capi-tests` jobs also use, so changes to a script reach both families.

- **Credential sources.** `write-env` also supports `osServicePrincipal.json` from a cluster profile and a `/var/run/capz-azure-credentials` mount that overrides everything, including the subscription. No step in these jobs mounts either, so they are dead paths here; keep them only if some other job uses them.
- **Cleanup scope.** `cleanup-pre` and `teardown` run `make clean-azure` with `FORCE=1`, which in `scripts/cleanup-azure-resources.sh` finds Azure resources with a Resource Graph query on `name contains <prefix>` and no subscription scope, and deletes AD applications and service principals by display-name prefix. The prefixes come from the run's deployment state, falling back to the Make defaults (`prow-ci` here) and to `capz-tests`, and neither is unique per run. Two concurrent runs, or anything else whose name contains the prefix in a subscription the CI identity can read, can be hit. Slots make concurrent CAPZ runs in one subscription normal, so scope the cleanup to the run's resource group and its own tag, as the slot-based jobs do (see [CI Cleanup](cleanup.md)). This comes from reading the script, not from observing a deletion.
- **Role assignment cleanup.** `cleanup-msi-roleassignments` deletes every role assignment under the leased container's resource group, but it leaves any federated credentials. The slot's E2E identity admission removes leftover role assignments before the container is reused, so check whether this step is still needed for them; admission does not remove federated credentials, so an aborted CAPZ run can leave stale ones that need a separate cleanup.
- **Management cluster capacity.** The AKS management cluster is one `Standard_D4s_v5` node created per run in the slot's customer subscription. It draws on the same VM family quota as the pool's hosted clusters, which [E2E Capacity And Quotas](e2e-capacity.md) does not account for. It is tagged for the expired resource group cleanup, so a leaked cluster is removed after six hours.
- **Coupling to this repository.** `capz-arohcp-dev-setup` runs ARO HCP make targets (`svc.aks.kubeconfig.pipeline`, `frontend-grant-ingress`, `e2e-local/setup`) from the `aro-hcp-e2e-tests` image. Those are not a stable interface, so changes to them need to take this job into account until the dependency is replaced.

## When To Update This Page

Update it when the jobs start or stop using slots, change the environment they provision or target, or are renamed. Changes to what the CAPZ test phases do belong in the CAPZ repositories, not here.
