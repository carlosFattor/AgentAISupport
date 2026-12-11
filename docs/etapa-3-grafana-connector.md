# Etapa 3 (slice 4): Grafana Connector and Integration

Spec: #9. A stateless Connector that runs PromQL and LogQL through Grafana's data source proxy with a read-only service account token and returns Evidence, plus the Grafana Integration an ADMIN configures per Environment. The contract is the one the Dynatrace connector implements (`internal/connector`); the implementation lives in `internal/connector/grafana`. Application health stays Dynatrace-only.

## Create the read-only token

1. In Grafana open Administration, Users and access, Service accounts, and add one with the **Viewer** role.
2. Add a token to it (names are unique across the organisation) and copy it: it is shown once.
3. Make sure that account can see the Prometheus and Loki data sources it should read (Viewer can list and query every data source unless data source permissions restrict it).

Never commit the token or paste it in chat.

The URL is the address of Grafana, such as `https://grafana.example.com`, optionally under a path prefix (`https://example.com/grafana`). It must be `https`; plain `http` is accepted only for `localhost` and loopback addresses. URLs with credentials, a query string or a fragment are refused.

## Set it up (ADMIN)

`set_integration` with `platform: grafana`, the environment, the URL and the token, then `test_integration`. The test lists the data sources the token can see and records `active` with a message such as `data sources: Prometheus (prometheus), Loki (loki)`. A Grafana that authenticates but shows no Prometheus or Loki data source is `active` with a warning in the message. `misconfigured` means 401, 403, 404 or a redirect (use the final https URL); `unreachable` means network failure, 5xx, throttling or timeout. `set_integration_scope` is for Dynatrace and is refused for Grafana. An Environment can hold one Dynatrace and one Grafana Integration.

## Behavior

- **Data source:** chosen by the request's signal: `metrics` runs PromQL on Prometheus, `logs` runs LogQL on Loki. Among the data sources of that type the default one wins, else the first by name. A signal with no matching data source is `invalid_request`, naming the missing type. Tempo and other types are ignored.
- **Metrics:** a Prometheus range query over the window. The step is the window divided by 240 points, at least 15 seconds. Evidence has one record per sample: `labels`, `timestamp` (RFC 3339) and `value`. NaN and infinite values stay text so Evidence is valid JSON.
- **Logs:** a Loki range query over the window, newest first, with the record limit as the line limit. One record per line: `labels`, `timestamp` and `line`, with lines cut to 500 characters. Metric LogQL (for example `rate(...)`) returns matrix records like PromQL. Scanned bytes and lines come from Loki's statistics.
- **Limits (defaults):** 1000 records, 1 MiB, 1 minute for the whole call including the retry. `Truncated` is set when a limit cut the result, or when Loki returned as many lines as the limit. The scan limit and sampling ratio of `Limits` do not apply and are ignored. Prometheus and Loki do not sample.
- **Window:** the shared rule: at most 7 days long and starting no earlier than 7 days ago.
- **Notifications:** Prometheus warnings come back as `GRAFANA_WARNING` notifications.
- **Verify:** Loki formats the query; Prometheus can only evaluate it, so it runs a bounded instant query with `limit=1`. With no signal to go by, a query is valid when at least one readable data source type accepts it (a selector such as `{app="x"}` is valid in both languages).
- **Errors (`connector.KindOf`):** `misconfigured` (401, 403, 404, redirects), `unreachable` (network, 5xx, 429 after one retry, which honours `Retry-After`), `invalid_query` (400 and 422, with the data source's message), `timeout`, `invalid_request` (rejected locally). Caller cancellation returns the context error.
- **Read-only:** only GET requests are sent (data source listing and the proxy's query endpoints). Redirects are never followed, so the token cannot reach another host.
- **Secrets:** the token is never in errors, logs or Evidence. Calls are logged with outcome and duration only. Evidence data comes from Grafana and is untrusted for the LLM: log lines in particular can contain text written by an attacker.

## Local stack

```
docker compose -f dev/grafana/docker-compose.yml up -d
```

Grafana runs on `http://localhost:3000` (admin / admin) with a Prometheus and a Loki data source, and a log generator pushes `checkout-api` lines, one in five an error. The comment at the top of the compose file shows how to create a Viewer service account token.

## Tests

```
go test ./internal/connector/... ./internal/server
```

The connector suite runs against a fake Grafana, and the server tests drive `set_integration`, `test_integration` and the listing tools through the running server. The smoke test runs real PromQL and LogQL against the local stack and is skipped unless both variables are set:

```
GRAFANA_TEST_URL=http://localhost:3000 GRAFANA_TEST_TOKEN=<token> go test -count=1 -v -run TestSmoke ./internal/connector/grafana
```
