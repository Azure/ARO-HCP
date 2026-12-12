# Investigating ARM throttling

Look for `msg = arm_request_throttled` in the backend logs. Each entry is one outbound Azure SDK HTTP attempt that received a 429, even if a retry succeeded. A `429 → 429 → 200` sequence produces two entries. Use the event count directly: counting reconciliation errors as well would double-count some failures and miss others. These logs have no success denominator.

Here's an overview of the fields of the log event:

| Field | Optional | Description | Source |
|---|---|---|---|
| `attempt` | no | One-based attempt number; each SDK page fetch or long-running operation poll is its own request. | [SDK pipeline](../../internal/azsdk/arm_throttling.go) |
| `method` | no | HTTP method of the attempt. | Request |
| `url` | no | Lowercased ARM endpoint and decoded path, without userinfo, query parameters, or fragment. | Request URL |
| `status_code` | no | HTTP status (always 429 for a logged event). | Response |
| `target_subscription_id` | no | Subscription the request targeted; empty on routes without a subscription (the throttled subscription from the error is not substituted here). | Request URL |
| `target_resource_type` | no | Resource type inferred from the route; empty when unavailable. | Request URL |
| `error_message` | no | Azure error text, bounded and sanitized, including explanations in nested Network RP details; empty when unavailable. | Error body |
| `retry_after_seconds` | yes | Server-advised delay, rounded up to whole seconds, from the first valid header in SDK precedence (`Retry-After-Ms`, `x-ms-retry-after-ms`, then `Retry-After`); never parsed from the message. | Response headers |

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

The extended query adds `LimitScope` (e.g. `subscription`) and LimitId (e.g. a subscription id) parsed from the error message.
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
    @"\b(subscription) ", QuotedGuid,
    @" was used to perform too many calls within last \d+ minutes?\. the number of calls exceeds microsoft\.network throttling limit\b");
let Throttled =
    backendLogs
    | where timestamp >= Start and timestamp < End
    | where msg contains "arm_request_throttled"
    | extend
        CallOrigin = coalesce(tostring(log.arm_call_origin), controller_name, "unknown"),
        TargetResourceType = coalesce(tostring(log.arm.target_resource_type), "unknown")
    | extend MessageLower = tolower(tostring(log.arm.error_message))
    | extend LimitBuckets = set_union(
        coalesce(extract_all(Issued, MessageLower), dynamic([])),
        coalesce(extract_all(Actor, MessageLower), dynamic([])),
        coalesce(extract_all(Network, MessageLower), dynamic([])))
    | extend
        LimitScope = iff(array_length(LimitBuckets) == 1, tostring(LimitBuckets[0][0]), "unknown"),
        LimitId    = iff(array_length(LimitBuckets) == 1, tostring(LimitBuckets[0][1]), "unknown")
    | project-away MessageLower, LimitBuckets;
```

#### All 429s with full detail

```kusto
Throttled
| order by timestamp desc
```

#### Attempts per limiting scope and ID

```kusto
Throttled
| summarize Attempts = count(), FirstSeen = min(timestamp), LastSeen = max(timestamp)
        by LimitScope, LimitId
| order by Attempts desc
```

#### Attempts per limiting scope, ID, call origin and Azure resource type

```kusto
Throttled
| summarize Attempts = count(), FirstSeen = min(timestamp), LastSeen = max(timestamp)
        by LimitScope, LimitId, CallOrigin, TargetResourceType
| order by Attempts desc
```
