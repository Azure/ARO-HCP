# Subscription Access (Owner, Reader, PIM Eligibility)

`hack/aro-subscription-access.sh` enforces the intended access on every ARO-HCP-managed E2E and infrastructure subscription of one environment. It reads the subscription list from `ci.<env>.e2eSubscriptions` and `ci.<env>.infrastructureSubscriptions` in [`config/config-dev-ci.yaml`](../../config/config-dev-ci.yaml). Subscriptions that are not ARO-HCP-managed (`provisioning: unmanaged` in the [slot catalog](../../test/e2e-config/e2e-slots.yaml)) are not in that list and are never touched.

## What It Ensures

Per subscription, in this order:

1. **Direct Owner for the Service Lifecycle principal engineers.** A permanent, unconditioned Owner assignment at subscription scope for each user in `OWNER_USERS`. This is the fallback when PIM is unavailable. A matching assignment that carries an ABAC condition is updated in place to drop the condition: a conditioned Owner cannot assign Owner, and Azure allows only one assignment per principal, role and scope, so a second unconditioned one would conflict.
2. **Direct Reader for the `aro-hcp-engineering-App Developer` group** (`READER_GROUPS`).
3. **PIM-eligible Owner for the `aro-hcp-owners` group.**

Steps 1 and 2 run first. If either fails, the subscription is skipped before any eligibility change, so a failed run never leaves PIM as the only way to Owner.

The script is idempotent. Only an open-ended, non-activated, unconditioned assignment at the subscription itself counts as present; a PIM activation does not.

## Running It

You need Owner (or User Access Administrator) on each subscription. When you only hold the eligible Owner, activate it first.

```bash
hack/aro-subscription-access.sh --env dev --dry-run
hack/aro-subscription-access.sh --env dev
```

A user who is currently PIM-activated cannot get their own direct Owner, because the activation already is the assignment for that principal, role and scope. The sub is reported `INCOMPLETE` and the run exits non-zero. Have another direct owner run the script for them, or run it after the activation expires.

## Renewing Eligibility

PIM eligibility is time-bound (policy maximum `P365D`). Renew before the end date:

```bash
hack/aro-subscription-access.sh --env <env> --renew
```

`--renew` skips the "already eligible" check and extends the existing eligibility (`AdminExtend`), or grants it when missing.

Renewing makes PIM delete the group's permanent Owner assignment on that subscription. Confirm every direct owner is in place (a plain run, or `--dry-run`, shows it) before renewing an environment.
