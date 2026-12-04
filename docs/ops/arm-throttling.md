# Investigating ARM throttling

Look for `msg = arm_request_throttled` in the backend logs. Each entry is one outbound Azure SDK HTTP attempt that received a 429, even if a retry succeeded. A `429 → 429 → 200` sequence produces two entries. Use the event count directly: counting reconciliation errors as well would double-count some failures and miss others. These logs have no success denominator.

Here's an overview of the fields of the log event:

| Field | Optional | Description | Source |
|---|---|---|---|
| `attempt` | no | One-based attempt number; each SDK page fetch or long-running operation poll is its own request. | [SDK pipeline](../../internal/azsdk/arm_throttling.go) |
| `method` | no | HTTP method of the attempt. | Request |
| `status_code` | no | HTTP status (always 429 for a logged event). | Response |
| `targetUrl` | yes | ARM endpoint and escaped path, without credentials, query parameters, or fragment. | Request URL |
| `target_subscription_id` | yes | Subscription the request targeted; absent on routes without a subscription (the throttled subscription from the error is not substituted here). | Request URL |
| `target_resource_type` | yes | Resource type of the observed route, when identifiable. | Request URL |
| `target_resource_id` | yes | Resource ID when the route names one; a poll may give the operation-status resource, not the resource that started it. | Request URL |
| `error_code` | yes | Azure error code, bounded and sanitized. | Error body |
| `error_message` | yes | Azure error text, bounded and sanitized, including explanations in nested Network RP details. | Error body |
| `error_message_throttle_scope` | no | Exhausted quota scope (`subscription`, `tenant`, or `unknown`) only when the message explicitly names one; a Storage observation window or reference-only 429 stays `unknown`. | Error message |
| `error_message_throttle_scope_id` | yes | ID of the exhausted subscription or tenant; for a subscription-and-actor limit this is the subscription, with the actor left in the message. | Error message |
| `retry_after_seconds` | yes | Server-advised delay, rounded up to whole seconds, from the first valid header in SDK precedence (`Retry-After-Ms`, `x-ms-retry-after-ms`, then `Retry-After`); never parsed from the message. | Response headers |
| `client_request_id` | yes | Correlates with the outbound request in Azure telemetry. | Request header |
| `request_id` | yes | Azure's request ID for the response. | Response header |
| `correlation_request_id` | yes | Azure's correlation ID for the response. | Response header |
| `source_file` | yes | Repo-relative file of the calling code in the deployed revision; detached work may only have a current call site. | Call stack |
| `source_line` | yes | Line of the calling code. | Call stack |

The surrounding logger's contextual `controller_name` (where available), outside the `arm` object, also helps locate the caller.

Only requests through the backend's ARM client factory are counted. The Check Access V2 API, Managed Identity data-plane API, token endpoints, Cosmos data plane, and other processes are outside that coverage. If token acquisition is throttled, the ARM request may never be sent; absence of an ARM event does not rule that out. Managed Identity `OperationEvent` records are service-side evidence, not a count of all backend traffic. Covering token acquisition is proposed as follow-up work.

## Queries

Run these in the region's `ServiceLogs` database and adjust `Start` and `End` for the interval you need.

### Shared preamble

Each query below starts with this block.

```kusto
let Start = ago(24h);
let End = now();
let Throttled =
    backendLogs
    | where timestamp between (Start .. End)
    | where msg == "arm_request_throttled"
    | extend arm = log.arm
    | extend
        Attempt            = toint(arm.attempt),
        Method             = tostring(arm.method),
        TargetUrl          = tostring(arm.targetUrl),
        TargetSubscription = tostring(arm.target_subscription_id),
        TargetResourceId   = tostring(arm.target_resource_id),
        ErrorCode          = tostring(arm.error_code),
        ErrorMessage       = tostring(arm.error_message),
        ClientRequestId    = tostring(arm.client_request_id),
        AzureRequestId     = tostring(arm.request_id),
        CorrelationId      = tostring(arm.correlation_request_id),
        RetryAfterSeconds  = tolong(arm.retry_after_seconds),
        SourceFile         = tostring(arm.source_file),
        SourceLine         = toint(arm.source_line)
    // An absent dynamic field stringifies to "", not null, so coalesce would keep it.
    | extend
        ResourceType = iff(isempty(tostring(arm.target_resource_type)), "unknown", tostring(arm.target_resource_type)),
        LimitScope   = iff(isempty(tostring(arm.error_message_throttle_scope)), "unknown", tostring(arm.error_message_throttle_scope)),
        LimitId      = iff(isempty(tostring(arm.error_message_throttle_scope_id)), "unknown", tostring(arm.error_message_throttle_scope_id));
```

### All 429s with full detail

```kusto
Throttled
| project timestamp, environment, region, cluster, controller_name,
          SourceFile, SourceLine, Method, Attempt, TargetUrl,
          TargetSubscription, ResourceType, TargetResourceId,
          LimitScope, LimitId, RetryAfterSeconds, ErrorCode, ErrorMessage,
          ClientRequestId, AzureRequestId, CorrelationId
| order by timestamp desc
```

### Attempts per limiting scope and ID

```kusto
Throttled
| summarize Attempts = count(), FirstSeen = min(timestamp), LastSeen = max(timestamp)
        by LimitScope, LimitId
| order by Attempts desc
```

### Attempts per limiting scope, ID, and calling code

`controller_name` is absent for requests made outside a controller's context, such as startup.

```kusto
Throttled
| summarize Attempts = count()
        by LimitScope, LimitId, controller_name, SourceFile, SourceLine
| order by Attempts desc
```

### Attempts per limiting scope, ID, and Azure resource type

```kusto
Throttled
| summarize Attempts = count() by LimitScope, LimitId, ResourceType
| order by Attempts desc
```
