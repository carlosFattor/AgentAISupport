# Etapa 3 (slice 1): Dynatrace Connector

Spec: #6. A stateless Connector that runs one DQL query against a Dynatrace Grail tenant with a read-only platform token and returns Evidence. It is not wired into the server yet: no Integration entity, MCP tool or database change. The contract lives in `internal/connector` and the Dynatrace implementation in `internal/connector/dynatrace`.

## Create the read-only token

1. Sign in at `https://myaccount.dynatrace.com`.
2. Open Identity and access management, then Platform tokens (also under Account settings in the profile menu), and generate a token. It is shown once.
3. Select read scopes only. Starting point for direct DQL: `storage:logs:read`, `storage:spans:read`, `storage:events:read`, `storage:metrics:read`, `storage:entities:read`, `storage:buckets:read`, `storage:bizevents:read`, `storage:smartscape:read`. A 403 names the missing scope. Application health (see [Etapa 3 health](./etapa-3-health.md)) also needs entities, Davis problems (events), metrics, spans and logs, all of which the trial token read on 2026-12-10. Confirmed against the trial tenant on 2026-12-10: `fetch logs` verifies and runs (5 records, 60,968 records and 3.1 MB scanned, not sampled, no notifications). The minimum scope per signal (spans, metrics, events, entities, problems) is still to be confirmed one by one; record it here as each is exercised.

A platform token inherits the permissions of the user who created it, so the effective access is the intersection of the scopes and that user's permissions. Never commit it or paste it in chat.

Only Grail tenants are supported: the URL must be an HTTPS bare origin such as `https://<environment-id>.apps.dynatrace.com`. Classic (`live`), Managed and non-Dynatrace hosts are rejected before any request is sent.

## Behavior

- **Inputs per call:** credentials (URL and token), query, signal (metrics, logs, traces), time window and limits.
- **Window:** must end after it starts, be at most 7 days long and start no earlier than 7 days ago.
- **Limits (defaults):** 1000 records, 1 MiB, 10 GB scanned, 1 minute for the whole call including polling and the retry. A sampling ratio can be set per call.
- **Evidence:** source, exact query, window, records, collection time and data quality (sampled, sampling ratio requested, truncated, approximations, scanned records and bytes, platform notifications). Truncated is set when the record cap is reached or Dynatrace reports a limit.
- **Errors (`connector.KindOf`):** `misconfigured` (401, 403, 404), `unreachable` (network, 5xx, 429 or an expired result, after one retry), `invalid_query`, `timeout`, `invalid_request` (rejected locally). Caller cancellation returns the context error and cancels the query in Dynatrace.
- **Retry:** once, after a short pause or the `Retry-After` header when it is longer. Queries are reads, so the connector retries 5xx on its own instead of using the SDK, which never resends a POST after a 5xx.
- **Secrets:** the token is never in errors, logs or Evidence. Calls are logged with outcome and duration only. Evidence data comes from Dynatrace and is untrusted for the LLM.

## Tests

```
go test ./internal/connector/...
```

The suite runs against a fake Dynatrace server. The smoke test runs one real query and is skipped unless both variables are set:

```
set -a; source .env; set +a; go test -count=1 -v -run TestSmokeAgainstTenant ./internal/connector/dynatrace
```

The Dynatrace SDK (`github.com/Dynatrace/dtctl/sdk`) is v0 with no stability promise. Only `api/query`, `httpclient` and `urls` are imported, and only behind the Connector.
