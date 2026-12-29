# Management-cluster pressure

ARO-30244 publishes `Pressure` in the Cosmos `ManagementClusterScheduling.Status.Conditions` collection.
The singleton is `/providers/Microsoft.RedHatOpenShift/stamps/<stamp>/managementClusters/default/scheduling/default`.
In the raw Cosmos document, scheduling data is nested under `properties.status`.
This condition measures reserve at the worker pools' maximum node counts.

## Policy and accounting

For CPU, memory and `aro.openshift.io/swift-nic` independently:

```text
occupancy = max(ObservedResources.Usage, ObservedResources.Requests)
reserve % = 100 × (ScaleCeiling.Capacity − occupancy) / ScaleCeiling.Capacity
```

The thresholds are **10% for each resource**. The capacity-report age limit is
**five minutes**. Both are defined in `fleet/pkg/controllers/capacityreporting/pressure.go`.
Equality meets the threshold. Negative reserve indicates pressure.

Placement reserves Swift NICs for pending HCP assignments to prevent concurrent
placements from overbooking a management cluster. A new HCP contributes to
pressure when its pods' requests or usage appear in the capacity report. For
Swift NICs, the report uses the pods' requested NIC count for both values.

`Pressure=True` means at least one resource is below its own threshold.
`Pressure=False` means all three pass with valid current evidence.
`Pressure=Unknown` means the result cannot be established. Validate every input
before accepting either True or False. Missing values differ from explicit zero
usage/requests; zero scale-ceiling capacity is an invalid denominator.

The pressure controller watches scheduling changes and resyncs stamps every two minutes.
If capacity reports stop arriving, the next reconciliation after expiry marks pressure as unknown.
Scale-ceiling collection also polls every two minutes. It sets `ScaleCeiling.LastReportedAt`
on the first successful publication, when capacity changes, or when scaling health recovers.
A successful poll with unchanged capacity and health skips the scheduling-document write.
Pressure accepts a healthy ceiling regardless of how long ago it was published.
Collection errors retain the last successful ceiling and timestamp. The reported failure
sets `ScalingDataCurrent=False`, which makes pressure unknown.
Each worker pool must supply all resource dimensions and its applicable maximum
count; a complete pool cannot mask another pool's missing inputs.

`LastTransitionTime` changes only on transitions between True, False and Unknown.
Repeated evaluations, reason/message changes and controller restarts retain it
while status is unchanged.

## Investigating Unknown

Inspect the `Pressure` reason/message, both reporting conditions, both source
timestamps, and all three resource entries in the ceiling/usage/requests maps.
Use `ObservedResources.LastReportedAt` to check the age of the capacity report and
`ScalingDataCurrent` to check the outcome of scale-ceiling collection.

| Reason | Next check |
| --- | --- |
| `CapacityCollectionNotCurrent` | Inspect mirrored `CapacityDataCurrent`, the management-agent CapacityReport `ReportCurrent` condition, kube-applier mirroring and collector logs. |
| `ScalingCollectionNotCurrent` | Inspect `ScalingDataCurrent` and Fleet's scale-ceiling controller logs; check AKS resource ID, pool data and Azure API/SKU lookup failures. |
| `MissingCapacityReportTimestamp`, `MissingScaleCeilingTimestamp` | Await a successful collection; check collector versions and required input availability. |
| `InvalidCapacityReportTimestamp`, `InvalidScaleCeilingTimestamp` | Check collector clocks and future-dated reports. |
| `StaleCapacityReport` | Check the CapacityReport timestamp on the management cluster and its mirror in `ObservedResources.LastReportedAt` to locate a collection or mirroring delay. |
| `MissingResourceData`, `InvalidResourceData` | Identify the resource in the message; check all usage/request/ceiling entries and positive ceiling capacity. |
| `InvalidReserveThreshold` | Correct the code policy; thresholds must be in the range 0–100. |

Recovery requires valid current data; changing a reason or rewriting a document
does not establish recovery.
