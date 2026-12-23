# Subscription Access (Owner, Reader, PIM Eligibility)

`subscription-management ensure` ([`tooling/subscription-management`](../../tooling/subscription-management)) enforces the intended access on a list of ARO-HCP-managed subscriptions, given as `--subscriptions "id=name,id=name"`. The command does not read the config itself: the `subscription-access` make target derives the list of one environment from `ci.<env>.e2eSubscriptions` and `ci.<env>.infrastructureSubscriptions` in [`config/config-dev-ci.yaml`](../../config/config-dev-ci.yaml) (needs `yq`). Subscriptions that are not ARO-HCP-managed (`provisioning: unmanaged` in the [slot catalog](../../test/e2e-config/e2e-slots.yaml)) are not in those lists and are never touched.

## What It Ensures

Per subscription, in this order:

1. **Direct Owner for the Service Lifecycle principal engineers.** A permanent, unconditioned Owner assignment at subscription scope for each `--owner` user. This is the fallback when PIM is unavailable. A matching assignment that carries an ABAC condition is updated in place to drop the condition: a conditioned Owner cannot assign Owner, and Azure allows only one assignment per principal, role and scope, so a second unconditioned one would conflict.
2. **Direct Reader for the `aro-hcp-engineering-App Developer` group** (`--reader-group`).
3. **PIM-eligible Owner for the `aro-hcp-owners` group** (`--group`).

Steps 1 and 2 run first. If either fails or is blocked (see below), the subscription is skipped before any eligibility change, so a failed run never leaves PIM as the only way to Owner.

The command is idempotent. Only an open-ended, non-activated, unconditioned assignment at the subscription itself counts as present; a PIM activation does not. Users, groups and the owners group are identified by Entra object ID; the defaults are in `tooling/subscription-management/cmd/ensure/options.go`.

## Running It

You need Owner (or User Access Administrator) on each subscription, and an Azure CLI login. When you only hold the eligible Owner, activate it first.

```bash
make -C tooling/subscription-management subscription-access ENV=dev ARGS="--dry-run"
make -C tooling/subscription-management subscription-access ENV=dev
```

`ENV` is `dev`, `int`, `stg` or `prod`; `ARGS` is passed to `ensure`. To run the binary directly, build it with `make -C tooling/subscription-management subscription-management` and pass the list yourself: `subscription-management ensure --subscriptions "id=name,id=name" --dry-run`.

## Auditing

`--dry-run` is the audit. It changes nothing and logs one `subscription ensured` entry per subscription (`-v` adjusts the verbosity), with these fields:

- `access`: `ok` when every direct assignment is in place, `incomplete` when a principal is blocked. `changes` lists `+<principal>(would add)` and `~<principal>(would uncondition)`; `blocked` lists a principal that is PIM-activated (`activated`) or otherwise blocked;
- `eligibility` and `eligibleUntil`: `already eligible` with its end date, or `would Assign` for the group. After a real grant or renewal (`granted (Assign)` or `granted (Extend)`), `eligibleUntil` is the end date read back from Azure after the request, not the one it replaced;
- `note`: `group still has a permanent Owner` when the group holds a standing Owner assignment.

Failures are logged as `subscription failed` with the `stage` that failed. The closing `subscription access run completed` entry carries the totals.

It exits non-zero when any subscription failed, is incomplete, or has pending changes, so a clean exit means the environment matches the intent.

A user who is currently PIM-activated, or holds a time-bound assignment of the same role, cannot get a direct Owner, because Azure allows one assignment per principal, role and scope and the existing one is already that assignment. The subscription is reported `incomplete`, its eligibility is left alone (even with `--renew`), and the run exits non-zero. Who runs the command does not matter: deactivate the PIM activation (or wait for it to expire, or remove the time-bound assignment), then rerun. A conditioned assignment that is permanent is not blocked; its condition is dropped in place.

## Renewing Eligibility

PIM eligibility is time-bound (policy maximum `P365D`). Renew before the end date:

```bash
make -C tooling/subscription-management subscription-access ENV=<env> ARGS="--dry-run --renew"
make -C tooling/subscription-management subscription-access ENV=<env> ARGS="--renew"
```

`--renew` skips the "already eligible" check and extends the existing eligibility (`AdminExtend`), or grants it when missing.

Renewing makes PIM delete the group's permanent Owner assignment on that subscription. The direct access runs first and a failure skips the eligibility change, but confirm with `--dry-run --renew` that every direct owner is in place before renewing an environment; the dry run also reports `group has a permanent Owner, which this renewal removes` where that applies.
