# Etapa 3 (slice 3): Application health from Dynatrace

Spec: #8. A user asks whether an Application Environment is healthy and gets one status plus the evidence behind it, read from Dynatrace at request time. The status comes from fixed rules, not from an LLM, so the same data always gives the same answer.

## Set it up (ADMIN)

1. Create and test the Integration as described in [Etapa 3 catalog](./etapa-3-catalog.md).
2. `set_integration_scope` with the Integration and the name of the Dynatrace **management zone** whose services make up the environment (for example `126-Figital Via+ Mobile 2.0 - Checkout Prd`). An empty name clears it. Changing the scope does not touch the token or the Integration status; replacing the token keeps the scope. Names with quotes, backslashes, braces, `$` or control characters are refused.
3. `test_integration` now also says how many services the scope matches ("the scope matches 19 services"). A zone that matches none is a warning in the message, not a failed integration.

## Ask (USER or ADMIN)

`get_application_health` with the application, the environment (optional when the application has only one) and `window_minutes` (default 60, from 5 to 1440). The caller must be an active ADMIN or assigned to the application, and the Integration must be `active` (otherwise `integration_unavailable`) and scoped (otherwise `conflict`).

The answer has the overall `status`, the signal that drove it (`driven_by`) and why, the window and the preceding baseline window, the Integration used, and one entry per signal with its status, reason, summary data and Evidence (platform, exact query, window, sampling, truncation, scanned volume, collection time). Evidence carries no raw rows.

## Signals and rules

| Signal | What is read | Unhealthy | Degraded |
| --- | --- | --- | --- |
| `scope` | Services of the management zone (and their process groups) | | |
| `problems` | Open Davis problems affecting those services or process groups | open problem of category ERROR or AVAILABILITY | any other open problem |
| `failure_rate` | Failed over total requests, per service and overall | 5% or more | 1% or more |
| `latency` | Response time p95 against the preceding window of the same length | | 2x the baseline or more |
| `failed_spans` | Failed spans and their top exceptions | | 10 or more |
| `error_logs` | ERROR, FATAL and SEVERE logs of the workloads that served the scope, grouped and masked | | 10 or more |

- Rates and latency only count with at least 50 requests; a service cannot hide behind the scope average, so every service with enough traffic is judged on its own as well, and the busiest offenders are listed. Services with fewer requests are neither judged nor listed.
- The overall status is the worst signal. It is `healthy` only when both the failure rate (with enough volume) and the open problems were read and nothing triggered a rule; with no volume, an empty scope or either of those two unreadable it is `unknown`, never `healthy`. Other unreadable signals are reported as `unavailable` next to a status that is `healthy`.
- Each signal has a `confidence`: `reduced` when its evidence is sampled or truncated, `high` otherwise.
- A signal Dynatrace could not provide is `unavailable` with the connector's classification, and the others are still returned. If the scope itself cannot be read, or no signal could, the call fails with `misconfigured`, `unreachable` or `timeout`.
- Latency is the request-weighted mean of the p95 of each interval, which is an approximation (said in the signal). Values are in milliseconds.
- Thresholds are constants in one place (`internal/health/rules.go`), starting points to tune.

## Limits worth knowing

- Open problems are matched through the ids of the scope's services and process groups, because a problem's own management zone is not reliably set. A problem raised only on a workload (Kubernetes application) is not matched yet.
- The Evidence queries show the management zone name to whoever asks; only the dedicated `management_zone` field is limited to ADMINs.
- Logs do not carry the service id. They are tied to the scope through the workload instances seen in the scope's spans in the window. With no such instance the signal is `not_correlated` and no log is read.
- Log lines and exception text are cut to 200 characters and common secrets (tokens, passwords, bearer headers, emails) are masked. It is a safety net, not a guarantee.
- The check runs up to about ten queries in parallel under a 30 second limit, 20 seconds each.

## Tests

`go test ./internal/server ./internal/health ./internal/dql` drives the tool through the running server against a fake Dynatrace tenant. The smoke test reads a real zone and is skipped unless the variables are set:

```
set -a; source .env; set +a
DYNATRACE_TEST_MANAGEMENT_ZONE='<zone name>' go test -count=1 -v -run TestSmokeAgainstTenant ./internal/health
```
