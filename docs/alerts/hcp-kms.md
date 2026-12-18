# HCP KMS alerts

Two alerts watch etcd envelope encryption with a customer-managed key for each
hosted control plane (HCP). Both are defined in
[`HCPkms-prometheusRule.yaml`](../../observability/alerts/HCPkms-prometheusRule.yaml)
and evaluate against the HCP Azure Monitor Workspace:

- **`HCPKMSConfigurationInvalid`** (severity 4): a configuration warning from the
  HostedCluster `ValidAzureKMSConfig` condition.
- **`HCPKMSRuntimeFailure`** (severity 3): the hosted kube-apiserver cannot
  complete KMS calls or stops receiving valid KMS Status responses.

Thresholds and hold durations are starting values to validate against production
history with [alert-tester](../alert-verification.md). Both alerts only fire for
HostedClusters that are not being deleted and were already inventoried 15 minutes
earlier, so newly provisioned and deleting clusters do not alert.

## Alert labels and access

Each alert identifies one HCP:

| Label | Meaning |
|---|---|
| `resource_id` | Azure resource ID of the cluster |
| `_id` | Cluster ID |
| `cluster` | Management cluster |
| `namespace`, `name` | HostedCluster namespace and name |
| `hcp_namespace` | Control plane namespace (`<namespace>-<name>`) running the kube-apiserver and the KMS plugin |

Both alerts use the correlation ID `HCPKMS/<cluster>/<hcp_namespace>`. A
configuration warning and a runtime failure of the same HCP therefore correlate
into one incident; check which alert names are firing before acting. Get
management cluster access with `hcpctl mc breakglass <cluster>` and export the
printed `KUBECONFIG`.

## HCPKMSConfigurationInvalid

Fires when the HostedCluster's `ValidAzureKMSConfig` condition has been `False` for
15 minutes. `Unknown`, `True` or a missing condition never fire.

This is a configuration warning, not an outage. Older control planes can report
`False` for a healthy private Key Vault (OCPBUGS-97705). Releases with the fix
report `Unknown` for that case instead.

1. Read the condition reason and message:

   ```bash
   kubectl get hostedcluster -n <namespace> <name> \
     -o jsonpath='{.status.conditions[?(@.type=="ValidAzureKMSConfig")]}'
   ```
2. Check whether KMS really works before you dismiss the warning.
   - A silent `HCPKMSRuntimeFailure` is not enough, because missing KMS series
     never fire it.
   - Fresh or successful Status calls are not enough either. Status timestamps
     can stay fresh while the KMS plugin is unhealthy, and Status calls can
     succeed while Encrypt or Decrypt calls fail.

   Confirm all of the following:
   - The [runtime queries](#hcpkmsruntimefailure) return series for this HCP,
     `kas:kms_status_check_age:max` is at most 180, and the Status call rate is
     non-zero.
   - Every KMS method that has calls (Status, Encrypt and Decrypt) has an error
     ratio close to 0. Check the per-method, per-code query too, because a method
     with too few calls to fire the alert can still be failing.
   - The KMS plugin containers in the kube-apiserver pods are running, are not
     restarting repeatedly, and their logs show no Key Vault authorization,
     network or key-state errors (see step 2 of
     [HCPKMSRuntimeFailure](#hcpkmsruntimefailure)).
   - The condition reason and message from step 1 name no cause other than the
     private Key Vault behaviour.

   Only when all of these checks agree, on an older release with a private Key
   Vault, is this likely the known false positive above. Even then, treat that
   classification as provisional. If any check disagrees, handle the warning as
   a real configuration problem (step 3).
3. Otherwise the message usually names a cause on the customer side:
   - the KMS identity lacks the **Key Vault Crypto User** role (see
     [KMS plugin identity](../operator-identities/kms.md));
   - the key or key version is disabled, expired or deleted;
   - the Key Vault network blocks access.

The alert resolves once the condition is no longer `False`.

## HCPKMSRuntimeFailure

Fires when, for at least 5 minutes, either of the following holds for the HCP:

- **Errors:** for at least one KMS method (Status, Encrypt or Decrypt), more than
  5% of calls fail, and that method made at least 10 calls in 5 minutes.
- **Stale Status:** the worst kube-apiserver replica has received no valid Status
  response for more than 180 seconds.

The hold continues when the evidence switches from one branch to the other.

The impact depends on which method fails and on the kube-apiserver's cache
state. Confirm the failing method (step 1) and the API errors actually observed,
for example in the kube-apiserver logs or in failing client requests, before
describing the impact:

- **Encrypt failures** can affect writes that need KMS encryption. This can
  happen, for example, when the kube-apiserver has to generate a new data
  encryption key (DEK) after a restart or a key change.
- **Decrypt failures** can affect reads that need a KMS Decrypt call,
  particularly after a DEK cache miss or a kube-apiserver restart. Reads may
  continue to succeed while cached key material is still usable.
- **Status failures or stale Status** alone do not establish that Encrypt or
  Decrypt calls are failing.

1. Find the failing branch and method in the HCP workspace. Replace `<cluster>`
   and `<hcp_namespace>` with the alert labels.

   Error ratio per method:

   ```promql
   kas:kms_operations_errors:rate5m{cluster="<cluster>", namespace="<hcp_namespace>"}
     / kas:kms_operations_total:rate5m{cluster="<cluster>", namespace="<hcp_namespace>"}
   ```

   Calls per method in the last 5 minutes:

   ```promql
   kas:kms_operations_total:rate5m{cluster="<cluster>", namespace="<hcp_namespace>"} * 300
   ```

   Seconds since the last valid Status response (worst replica):

   ```promql
   kas:kms_status_check_age:max{cluster="<cluster>", namespace="<hcp_namespace>"}
   ```

   Calls per second by method, gRPC status code and pod, with HA replicas
   collapsed:

   ```promql
   sum by (method_name, grpc_status_code, pod) (
     max without (prometheus_replica) (
       rate(apiserver_envelope_encryption_kms_operations_latency_seconds_count{cluster="<cluster>", namespace="<hcp_namespace>"}[5m])
     )
   )
   ```

   `kas:kms_decrypt_latency:p99_5m`, `kas:kms_encrypt_latency:p99_5m` and
   `kas:kms_dek_cache_size:min` add latency and cache context.
2. Inspect the kube-apiserver pods and their KMS plugin containers:

   ```bash
   kubectl get pods -n <hcp_namespace> -l app=kube-apiserver
   kubectl get pod -n <hcp_namespace> <pod> -o jsonpath='{.spec.containers[*].name}'
   kubectl logs -n <hcp_namespace> <pod> -c <kms-plugin-container>
   ```

   - **Customer side:** Key Vault authorization errors (403), key state errors
     (disabled, expired, deleted) and network errors point to the customer's
     Key Vault, key or role assignment. Check `ValidAzureKMSConfig` as described
     above for the same cause.
   - **Platform side:** a KMS plugin container that is not running, restarts
     repeatedly or cannot obtain its identity token points to the hosted control
     plane. Collect its status, restart count and logs together with the queries
     above.

The error branch uses 5-minute rates, so the alert can take up to about 5 minutes
to resolve after calls succeed again.
