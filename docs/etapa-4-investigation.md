# Etapa 4: Investigation agent with Eino

Spec: #10. A background workflow that turns an Investigation request into a Report: Evidence collected from the Environment's Integrations, Findings derived by fixed rules, and Hypotheses and Recommendations proposed by GPT-4, every one of them pointing at the stored Evidence that supports it. Exposing it through MCP tools (`start_investigation`, `get_investigation_status`, `get_investigation_report`, `list_investigations`) is Etapa 5; this stage delivers the service in `internal/investigation`.

## How it runs

```mermaid
sequenceDiagram
    autonumber
    participant U as Caller (Etapa 5: MCP tool)
    participant S as Investigation service
    participant D as PostgreSQL
    participant W as Worker
    participant P as Dynatrace and Grafana
    participant L as LLM (configured provider)

    U->>S: Start(user, application, environment, description, window)
    S->>D: one transaction: investigation (pending), job, audit entry
    S-->>U: investigation, pending
    W->>S: Handle(job)
    S->>D: pending to running
    S->>S: resolve: the creator must still reach the application
    par each configured Integration
        S->>P: curated queries through the Connector
    end
    S->>S: detect: fixed rules turn Evidence into Findings
    S->>L: Findings and bounded digests of the Evidence
    L-->>S: Hypotheses and Recommendations
    S->>S: keep only what cites known Findings
    S->>D: one transaction: final status, Evidence, Findings, Hypotheses, Recommendations, steps, audit entry
    U->>S: Get(user, id)
    S-->>U: status, Report
```

The workflow is an Eino chain of four steps (resolve, gather, observe, analyze) run by the worker's job handler for the kind `investigation`. The analyst talks to any Eino chat model, so the LLM is not tied to a vendor (ADR-0007): the provider is chosen by configuration in `internal/llm` (OpenAI, Anthropic or Google), and `internal/investigation` never names one. The `Analyst` boundary also lets tests script the LLM.

## Status

`pending → running → completed | failed | timeout`, as in the glossary. Nothing leaves a terminal status: the final write happens once, in one transaction, and only from `pending` or `running`, so a retried or late job can never change a finished Investigation or duplicate its Evidence. Evidence and Findings are written only at that final write.

| Outcome | When | Job |
| --- | --- | --- |
| `completed` | The workflow ran to the end | completed |
| `timeout` | The deadline passed. The Report is partial: Evidence and Findings collected so far, no Hypotheses, flagged `partial_results` | completed (a timeout is an outcome, not a failure to retry) |
| `failed`: no usable Integration | No Integration provided any Evidence: "cannot proceed without at least one integration" plus why each failed | failed at once, no retry |
| `failed`: access lost | The user who started it no longer reaches the application | failed at once |
| `failed`: token budget | The input cannot fit the budget, or the analyst used more than the budget | failed at once |
| retried, then `failed` | The analysis service failed or answered with something unreadable. Retried by the queue (10 s, then 30 s); after the third attempt the Investigation fails with a safe reason | failed |

An Investigation whose job failed without the handler saying so (a lease that expired on the last attempt, a panic) is marked `failed` the next time it is read, with the reason "the job failed after its last attempt" (the job's error is logged, not stored).

## Inputs

`Start(userID, StartInput{ApplicationID, EnvironmentID, Description, Window})`:

- The user must be an active ADMIN or assigned to the Application, otherwise not found. The Environment may be left out when the Application has exactly one; otherwise it is required.
- `Description` is required, at most 2000 characters.
- `Window` follows the shared connector rule (at most 7 days long, starting no earlier than 7 days ago) and must not end in the future.
- Investigations need an analyst. Without `LLM_API_KEY` the server logs that Investigations are disabled, registers no handler and `Start` is refused.

`Get(userID, id)` returns the Investigation, its steps and, once it is completed or timed out, the Report. A USER reads only their own; an ADMIN reads any; anyone else gets not found. A USER who lost access to the Application no longer reads its Investigations either. Investigations older than 90 days are not returned (ADR-0005; a purge is not built yet).

## What is collected

Each configured Integration is read in parallel (ADR-0004). A Platform whose Integration is missing, not active, unscoped or failing costs coverage, never the Investigation, and is named in the Report's data quality flags.

- **Dynatrace**: the application health signals (`scope`, `problems`, `failure_rate`, `latency`, `failed_spans`, `error_logs`) for the window, with the preceding window of the same length as baseline. One Evidence per signal: its verdict, reason and summary figures, with the exact queries, window, sampling, truncation and scanned volume. The Integration needs a management zone scope, as for application health.
- **Grafana**: three queries over the window, selected by the Application name. The name is turned into a case-insensitive regular expression of its words in order, so "Checkout API" matches `checkout-api`. The label that holds it is `app` in Loki and `job` in Prometheus, changed with `GRAFANA_LOG_LABEL` and `GRAFANA_METRIC_LABEL`.
  - `error_log_rate`: error-line counts over time (`sum(count_over_time(... |~ "error|exception|fatal|panic" [step]))`)
  - `error_logs`: up to 100 matching lines, masked for secrets and email addresses
  - `availability`: `up` for the matching jobs

Records are bounded to 500 per Evidence. Connector data is untrusted: it goes to the analyst only as bounded digests inside a prompt that says so.

## Findings, Hypotheses and Recommendations

Fixed rules, no LLM, same Evidence always gives the same Findings:

| Finding | Rule | Confidence |
| --- | --- | --- |
| `open_problem`, `error_rate_increase`, `latency_increase`, `failed_spans`, `error_logs` | A Dynatrace signal that is degraded or unhealthy | 70 degraded, 85 unhealthy |
| `error_logs` | 10 or more error lines in the window | 70 |
| `error_log_rate_increase` | 10 or more error lines and the last third of the window at least 3x the first | 85 |
| `target_down` | An `up` sample of 0 | 85 |

Confidence drops by 20 for sampled and 10 for truncated Evidence, never below 10. Every Finding cites the Evidence it came from.

The analyst receives the Findings by short reference (`F1`...) and answers with Hypotheses (several, ranked, with layer, reasoning and limitations), Recommendations and any contradictions it sees. The service keeps only what is traceable:

- A Hypothesis must cite at least one known Finding, have a description and a valid layer; at most 5 are kept. A Recommendation must follow a kept Hypothesis; at most 10. Everything else is dropped and the step says what.
- A Hypothesis' confidence is capped by the strongest Finding it cites, and multiplied by 0.8 when an Integration was unavailable. Its limitations say so, and say when the data is sampled or truncated.
- The audience of a Recommendation comes from its layer: application to `dev`, infrastructure to `ops`, configuration to `devops`.
- No Findings means no call to the analyst: the Report says no anomaly was detected and that this does not prove the application is healthy. Findings that support no Hypothesis are flagged `insufficient_evidence`; contradictions the analyst reports are flagged `conflicting_evidence`.

Data quality flags: `integration_unavailable`, `integration_not_configured`, `signal_unavailable`, `sampled_data`, `truncated_data`, `insufficient_evidence`, `conflicting_evidence`, `no_anomalies_detected`, `partial_results`.

## Limits

- **Token budget**: 50,000 tokens, input and output. The analyst's input is trimmed (the largest digests are dropped, and the Report says so) to fit the budget with room for a 3,000-token answer; if it cannot fit, the Investigation fails without calling the analyst. A reported usage above the budget fails it too. Usage is stored in the Report.
- **Duration**: 10 minutes. The queue cancels a handler 10 seconds before its 10-minute lease ends, so the workflow stops at the earlier of 10 minutes and 20 seconds before that cancellation, about 9 minutes 30 seconds, leaving time to store the outcome. The Investigation then ends as `timeout`, not as a retry.
- **Read-only**: the workflow only calls the Connector's read queries.
- **Secrets**: credentials come only from `ResolveCredentials` and never reach Evidence, Reports, errors, logs or the audit log. Analyst errors never reach a Report or a job: the reason is a fixed text.

## Audit

`create_investigation` (actor: the user; application, environment and job) and `finish_investigation` (actor: the system; status and counts).

## Configuration

| Variable | Purpose |
| --- | --- |
| `LLM_API_KEY` | Enables Investigations. Never logged. |
| `LLM_PROVIDER` | `openai` (default), `anthropic` or `google` |
| `LLM_MODEL` | Required for `anthropic` and `google`; `gpt-4` by default for `openai` |
| `LLM_BASE_URL` | Optional: a gateway or a compatible endpoint |
| `GRAFANA_LOG_LABEL`, `GRAFANA_METRIC_LABEL` | Labels that hold the Application name in Loki and Prometheus (`app`, `job`) |

## Known gaps

- Not exposed over MCP yet (Etapa 5), so the per-user concurrency limit (5), the global queue cap (50) and the start rate limit (1 per 30 seconds) are not enforced.
- Grafana is selected by Application name and two label names. An Application whose streams and jobs are not labelled that way finds no Grafana data; per-Integration selectors would fix that.
- No traces (Dynatrace spans beyond failed spans, Grafana Tempo) and no service dependency mapping; the Findings are per signal, not per service graph.
- Dynatrace Evidence holds each signal's summary, not raw rows.
- The 90-day retention is a read filter; nothing purges old rows.
- The analyst is only exercised against fakes of the OpenAI, Anthropic and Google APIs; it has not been run against a real one. The prompt and the JSON answer format are the same for every provider, and a provider that follows them less well may need its own tuning.
- Adding a provider that Eino has a model for is one case in `internal/llm`. A provider without one needs its own `model.BaseChatModel`.
- Steps and token usage of an attempt that failed and was retried are not stored (only the log has them), and each attempt gets the whole token budget, so an Investigation that needed retries can spend it up to three times.
- Cross-signal temporal analysis is left to the analyst: the rules only look at the time profile of one series. Conflicts between platforms are flagged only when the analyst reports them.
- An empty result counts as Evidence: a Grafana that matches nothing for the Application yields Evidence with no records, not a failure.
- Nothing sets the soft delete flag yet; the 90-day filter applies at read time.
- An Investigation whose job failed without the handler saying so is failed when it is next read, not when it happens.

## Tests

```
go test ./internal/investigation
```

One seam: an Investigation is started through the service and run by the real worker over a real PostgreSQL database, with only the Connectors and the analyst faked. The tests cover the traceable Report, degraded and failed integrations, no anomalies, untraceable conclusions, conflicting and sampled Evidence, retries, the token budget, the timeout, immutability, access, and the audit log. The chat model analyst has its own tests against fakes of the OpenAI, Anthropic and Google APIs, and `internal/llm` tests the provider and model selection (`go test ./internal/llm ./internal/investigation`).
