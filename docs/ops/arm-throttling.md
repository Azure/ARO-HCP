# Investigating ARM throttling

Look for `msg = arm_request_throttled` in the backend logs. Each entry is one outbound Azure SDK HTTP attempt that received a 429, even if a retry succeeded. A `429 → 429 → 200` sequence produces two entries. Use the event count directly: counting reconciliation errors as well would double-count some failures and miss others. These logs have no success denominator.

Here's an overview of the fields of the log event:

| Field | Optional | Description | Source |
|---|---|---|---|
| `attempt` | no | One-based attempt number; each SDK page fetch or long-running operation poll is its own request. | [SDK pipeline](../../internal/azsdk/arm_throttling.go) |
| `method` | no | HTTP method of the attempt. | Request |
| `path` | no | Request URL path (no host, query, fragment, or userinfo). | Request URL |
| `status_code` | no | HTTP status (always 429 for a logged event). | Response |
| `target_subscription_id` | no | Subscription the request targeted; empty on routes without a subscription (the throttled subscription from the error is not substituted here). | Request URL |
| `target_resource_type` | no | Resource type inferred from the route; empty when unavailable. | Request URL |
| `response_payload` | no | Raw response body as text; empty when unavailable. | Response body |

The caller is recorded outside the `arm` object. Controller requests carry `controller_name`; Cosmos account, database, and container throughput reads at startup carry `arm_call_origin: cosmos_startup_discovery`.

Only requests through the backend's ARM client factory are counted. The Check Access V2 API, Managed Identity data-plane API, token endpoints, Cosmos data plane, and other processes are outside that coverage. If token acquisition is throttled, the ARM request may never be sent; absence of an ARM event does not rule that out. Managed Identity `OperationEvent` records are service-side evidence, not a count of all backend traffic. Covering token acquisition is proposed as follow-up work.

## Queries

Run these in the region's `ServiceLogs` database and adjust `Start` and `End` for the interval you need.

### Simple query

Most basic query, without any additional processing. This will e.g. not contain a column for the scope of the limit.
If you're interested in the latter, see "Extended Query" below.

```kusto
let Start = ago(24h);
let End = now();
backendLogs
| where timestamp >= Start and timestamp < End
| where msg contains "arm_request_throttled"
| order by timestamp desc
```

### Extended Query

The extended query adds `LimitScope` (e.g. `subscription`, `tenant`, or `calling_resource`) and LimitId (e.g. a subscription id, or the full resource ID of the calling resource) parsed from the response payload.
An additional field `CallOrigin` determines where the call originated (e.g. which controller). Should come in handy to drill down to the cause of the throttling.

#### Shared Preamble

Each query below starts with this block.

```kusto
let Start = ago(24h);
let End = now();
let Guid = @"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}";
let QuotedGuid = strcat(@"['\x22]?(", Guid, @")['\x22]?");
let Issued = strcat(
    @"\bthrottled because (subscription|tenant) ", QuotedGuid,
    @" has issued too many requests\b");
let Actor = strcat(
    @"\bnumber of ['\x22]?(?:read|write|delete)['\x22]? requests for (subscription) ",
    QuotedGuid, @" actor ['\x22]?", Guid, @"['\x22]? exceeded\b");
let Network = strcat(
    @"\bsubscription ", QuotedGuid,
    @" was used to perform too many calls within last \d+ minutes?\. the number of calls exceeds microsoft\.network throttling limit\b");
let CallingResource = @"(?i)\bthrottled because resource (/subscriptions/[^\s""\\]+) has issued too many requests\b";
backendLogs
| where timestamp >= Start and timestamp < End
| where msg contains "arm_request_throttled"
| extend
    CallOrigin = coalesce(tostring(log.arm_call_origin), controller_name, "unknown"),
    TargetResourceType = coalesce(tostring(log.arm.target_resource_type), "unknown")
| extend Message = tostring(log.arm.response_payload)
| extend MessageLower = tolower(Message)
| extend
    CallingResourceIds = coalesce(extract_all(CallingResource, Message), dynamic([])),
    NetworkSubscriptionIds = coalesce(extract_all(Network, MessageLower), dynamic([]))
| extend LimitBuckets = set_union(
    coalesce(extract_all(Issued, MessageLower), dynamic([])),
    coalesce(extract_all(Actor, MessageLower), dynamic([])),
    iff(array_length(NetworkSubscriptionIds) == 1,
        pack_array(pack_array("subscription/microsoft.network", tostring(NetworkSubscriptionIds[0]))),
        dynamic([])),
    iff(array_length(CallingResourceIds) == 1,
        pack_array(pack_array("calling_resource", tostring(CallingResourceIds[0]))),
        dynamic([])))
| extend
    LimitScope = iff(array_length(LimitBuckets) == 1, tostring(LimitBuckets[0][0]), "unknown"),
    LimitId    = iff(array_length(LimitBuckets) == 1, tostring(LimitBuckets[0][1]), "unknown")
| project-away Message, MessageLower, CallingResourceIds, NetworkSubscriptionIds, LimitBuckets
```

#### All 429s with full detail, ordered by timestamp

```kusto
| order by timestamp desc
```

#### Attempts per limiting environment, region, and cluster

```kusto
| summarize Attempts = count(), FirstSeen = min(timestamp), LastSeen = max(timestamp)
        by environment, region, cluster
| order by Attempts desc
```

#### Attempts per limiting environment, region, limiting scope and ID

```kusto
| summarize Attempts = count(), FirstSeen = min(timestamp), LastSeen = max(timestamp)
        by environment, region, LimitScope, LimitId
| order by Attempts desc
```

#### Attempts per limiting environment, region, limiting scope and ID - in 5 min bins

Note: the 5m bins do not correspond to the bucket refresh rate, as those differ - see [Throttling FAQs | Azure Resource Manager (ARM)](https://eng.ms/docs/products/arm/faqs_howtos/faqs/throttling).

```kusto
| summarize EventCount = count(), FirstSeen = min(timestamp), LastSeen = max(timestamp) by bin(timestamp, 5m),
        environment, region, LimitScope, LimitId
| order by FirstSeen desc
```

#### Attempts per limiting scope, ID, call origin and Azure resource type

```kusto
| summarize Attempts = count(), FirstSeen = min(timestamp), LastSeen = max(timestamp)
        by LimitScope, LimitId, CallOrigin, TargetResourceType
| order by Attempts desc
```

## Microsoft Documentation

- [Throttling FAQs | Azure Resource Manager (ARM)](https://eng.ms/docs/products/arm/faqs_howtos/faqs/throttling) -> contains a lot of helpful insights & tips on how to approach an analysis
- [Understand how Azure Resource Manager throttles requests - Azure Resource Manager | Microsoft Learn](https://learn.microsoft.com/en-us/azure/azure-resource-manager/management/request-limits-and-throttling) -> including limit types, limits & refill rate
- [Azure Resource Manager Throttling | Azure Resource Manager (ARM)](https://eng.ms/docs/products/arm/api_contracts/azureresourcemanagerthrottling) -> internal documentation, contains most of the above, but more details on different bucket sizes

## Tips

### Use `azmsidb.OperationEvent`

The table `azmsidb.OperationEvent` contains super useful information regarding ARM throttling.

```kusto
let SubscriptionId = "";
cluster("https://azmsicl.kusto.windows.net/").database("azmsidb").table("OperationEvent")
| where HttpStatusCode == 429
| where resourceId startswith strcat("/subscriptions/", SubscriptionId)
| take 10
```

