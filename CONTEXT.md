# AI Observability Agent — Domain Model (V1)

A glossary of terms and concepts shared across the codebase. All terms are defined here; code and documentation use these terms consistently.

---

## Core Entities

### Investigation

A reactive, user-initiated diagnostic session that gathers evidence from integrations, formulates hypotheses, and produces a report with findings and recommendations. Investigations are immutable once completed; new evidence from integrations requires a new investigation.

**Key properties:**
- **ID**: Unique identifier (UUID)
- **Status**: One of pending, running, completed, failed, timeout
- **Created by**: The user who initiated it
- **Application**: The app being diagnosed
- **Time window**: User-specified interval for data collection (backend enforces max lookback, e.g., 7 days)
- **Started at**, **completed at**: Timestamps
- **Report**: Structured JSON containing evidence, findings, hypotheses, and recommendations
- **Job ID**: Link to the async job executing the investigation
- **Reason**: Why it failed or timed out, never holding secrets

**Lifetime:**
1. User calls `start_investigation(app_id, description, time_window)`
2. Backend creates investigation + job, returns immediately with investigation ID + status
3. Worker processes investigation asynchronously
4. User polls `get_investigation_status(investigation_id)` or waits for notification
5. When complete, user retrieves report via `get_investigation_report(investigation_id)`
6. Investigation is immutable; new evidence → new investigation

---

### Application

A logical business unit that may run across multiple environments and services. Applications are the unit of access control and investigation scope.

**Key properties:**
- **ID**: Unique identifier
- **Name**: Human-readable (e.g., "Payment Processing")
- **Environments**: One or more (prod, staging, dev)
- **Services**: Discovered from integrations; optionally mapped by admin
- **Integrations**: Dynatrace + Grafana credentials and configuration

**Authorization:** A user can only investigate and access data for applications assigned to them (ADMIN assignment). Users cannot see other users' applications.

---

### Environment

A deployment target (prod, staging, dev, etc.). One application may run across multiple environments. Environments are scoped within an application.

**Key properties:**
- **ID**: Unique identifier
- **Name**: Semantic (prod, staging, dev)
- **Application**: Parent application

**Scope:** Environment is a container; services and integrations are queried within an environment context.

---

### Service

A deployed component within an application and environment (e.g., "OrderService", "PaymentGateway", "AuthService"). Services are discovered from Dynatrace topology or manually configured by admin.

**Key properties:**
- **ID**: Unique identifier (may be a Dynatrace entity ID)
- **Name**: Semantic
- **Application**, **Environment**: Parent scopes
- **Dependencies**: Other services this service depends on (discovered from Dynatrace)

**Scope:** Services are the granularity at which anomalies are detected. During an investigation, the agent identifies which services are anomalous and focuses diagnosis on the slowest/most-failing.

---

## Evidence, Findings & Recommendations

### Evidence

Raw data points collected from integrations (Dynatrace & Grafana) during an investigation. Evidence is immutable and always references its source.

**Key properties:**
- **ID**: Unique identifier
- **Investigation ID**: Which investigation collected this
- **Source**: Integration name (dynatrace, grafana) + connector type (metrics, logs, traces)
- **Query**: The DQL / PromQL that produced this evidence
- **Time window**: Interval queried
- **Data**: The actual result (metric value, log lines, trace spans)
- **Sampling rate**: % of data captured (e.g., 1%, 100%)
- **Collected at**: Timestamp of collection

**Characteristics:**
- Never modified after creation
- Stored with enough context for audit and re-query
- May flag integrations that were offline or misconfigured
- Sampling rate is recorded; affects confidence scoring

---

### Finding

An observed pattern or anomaly derived from evidence. Findings bridge evidence (raw data) and hypotheses (explanations).

**Key properties:**
- **ID**: Unique identifier
- **Investigation ID**: Which investigation produced this
- **Type**: One of anomaly, spike, error_rate_increase, latency_increase, etc.
- **Description**: Natural language (e.g., "P99 latency increased 40% at 14:00 UTC")
- **Affected service**: Which service(s) this finding pertains to
- **Evidence IDs**: Backlinks to the evidence supporting this finding
- **Confidence**: 0–100 score
- **Time window**: When this anomaly occurred

**Characteristics:**
- Multiple findings may exist per investigation
- Each finding explicitly links to supporting evidence
- Confidence is a function of evidence quantity, quality, and sampling rate

---

### Hypothesis

A proposed root cause or explanation for the observed findings. Multiple hypotheses may coexist, ranked by confidence.

**Key properties:**
- **ID**: Unique identifier
- **Investigation ID**: Which investigation formulated this
- **Description**: Natural language (e.g., "Memory leak in OrderService")
- **Layer**: One of application, infrastructure, configuration
- **Confidence**: 0–100 score (how likely this is the root cause)
- **Finding IDs**: Which findings this hypothesis explains
- **LLM reasoning**: Structured explanation of how findings support this hypothesis
- **Limitations**: Caveats (e.g., "based on 1% sampled traces")

**Characteristics:**
- Multiple hypotheses per investigation (not a single diagnosis)
- Ranked by confidence
- Always cite supporting findings
- Acknowledge data limitations (sampling, unavailable integrations)

---

### Recommendation

An actionable suggestion based on a hypothesis. Recommendations are specific, distinguishing between application, infrastructure, and configuration issues.

**Key properties:**
- **ID**: Unique identifier
- **Investigation ID**: Which investigation produced this
- **Hypothesis ID**: Which hypothesis this addresses
- **Layer**: One of application, infrastructure, configuration
- **Description**: Specific action (e.g., "Scale database connection pool from 50 to 100")
- **Severity**: One of info, warning, critical
- **Target audience**: dev (application), ops (infrastructure), devops (configuration)
- **Confidence**: Inherited from hypothesis

**Characteristics:**
- Specific when possible (e.g., "increase pool size to X" vs. "review pool settings")
- Acknowledges uncertainty ("we cannot quantify impact" if data is sparse)
- Layer and audience guide routing (dev team vs. ops team)

---

### Report

The final deliverable of an investigation. Reports are immutable once created.

**Key properties:**
- **Investigation ID**: Which investigation this reports on
- **Summary**: One-paragraph overview
- **Evidence**: Array of evidence records (with sampling/availability notes)
- **Findings**: Array of findings with supporting evidence links
- **Hypotheses**: Array of hypotheses with confidence scores
- **Recommendations**: Array of recommendations with layer, severity, and audience
- **Data quality**: Flags (e.g., "Dynatrace unavailable", "1% trace sampling")
- **Generated at**: Timestamp

**Characteristics:**
- Structured JSON for programmatic access
- Narrative summaries for human consumption
- Distinguishes facts (evidence/findings) from interpretations (hypotheses/recommendations)
- Redacts sensitive data (PII, tokens) in user-facing views; ADMIN sees unredacted

---

## Integrations & Connectors

### Application health

The current state of an application environment, read from its Integration's platform at request time: healthy, degraded, unhealthy, or unknown when there is not enough data. It is computed by fixed rules over signals (open problems, request failure rate, response time against the preceding window, failed spans, error logs), each backed by Evidence; there is no LLM. It is not an Investigation and produces no Findings or Hypotheses.

### Integration

A configured connection to an external observability platform (Dynatrace or Grafana). Each integration belongs to an application and stores credentials and configuration.

**Key properties:**
- **ID**: Unique identifier
- **Application ID**: Which application uses this integration
- **Platform**: dynatrace or grafana
- **Credentials**: Encrypted API tokens or service account tokens
- **Status**: unverified (new or replaced credentials, not tested yet), active, misconfigured, unreachable
- **Last verified**: Timestamp of last successful health check
- **Scope**: For Dynatrace, the management zone whose services make up the application environment; empty means unscoped. Changing it does not touch credentials or status

**Characteristics:**
- Credentials belong to one application and one integration; only an ADMIN can set or replace them
- Replacing credentials affects only future investigations; past investigations are never rewritten
- An investigation records which integration it used, never the credential itself
- One app may have multiple Dynatrace integrations (e.g., one per environment)
- One app typically has one Grafana integration
- Read-only access enforced

---

### Connector

The runtime component that queries an integration. Connectors are logic, not entities; they translate investigation queries into DQL / PromQL and normalize results.

**Key responsibilities:**
- Query Dynatrace via DQL (metrics, logs, traces)
- Query Grafana via PromQL and LogQL
- Handle timeouts, retries, and authentication failures
- Normalize results into a common evidence format
- Record sampling rates and data quality flags

**Characteristics:**
- Stateless; can be called multiple times
- Retries once on transient failures; continues with available integrations
- Flags misconfiguration (401, 403) for user action
- Operates in degraded mode (one integration down = reduced coverage, not failure)

---

## Authorization & Roles

### Role

A role grants permissions to perform actions. V1 defines two roles: ADMIN and USER.

---

### ADMIN

Permissions:
- Create, read, update applications and integrations
- Assign applications to users
- Create user accounts and change roles
- Read all investigations (across users)
- Read all audit logs
- Configuration and secrets management

Limitations:
- Cannot execute application code or infrastructure changes (read-only on integrations)
- Cannot override investigation timeouts or LLM limits

---

### USER

Permissions:
- Read and investigate applications assigned to them
- Create investigations for their applications
- Read investigation reports for their own investigations
- Read investigation history (filtered to their own)

Limitations:
- Cannot see other users' investigations
- Cannot create or modify applications
- Cannot manage users or roles
- Cannot change integrations

---

## Jobs & Async Processing

### Job

An async work item, such as the execution of an investigation. Jobs are managed by a queue in PostgreSQL and processed by a worker pool. The queue is generic: a job has a **kind**, and a handler is registered per kind. Investigations will be one kind.

**Key properties:**
- **ID**: Unique identifier (UUID)
- **Kind** and **Payload**: What the job is and its structured input. A job for an investigation carries the **Investigation ID** in its payload.
- **Idempotency key** (optional): Enqueueing twice with the same key returns the same job
- **Status**: pending, running, completed, failed
- **Attempt**: Number of times the job has been claimed, 0 until first claimed, at most 3
- **Started at**, **completed at**: Timestamps
- **Error**: Last failure reason (truncated, never holds secrets)
- **Lease**: Expiry timestamp for lease-based concurrency control, plus an internal token that only the current holder of the lease can use to finish the job

**Characteristics:**
- Stateless per retry; restarted from scratch if transient failure
- Max 3 attempts; waits of 10s then 30s between them (the 90s step of the schedule is unused unless the limit is raised)
- After 3 failures, marked failed; human escalation needed
- Leased for 10 minutes; abandoned leases are picked up by another worker as a new attempt

---

## Sessions & Audit

### User Session

An authenticated session for a user interacting with the platform via OpenBot.

**Key properties:**
- **ID**: Unique session identifier
- **User ID**: Who is logged in
- **OAuth tokens**: Access token + refresh token (not stored in session, only in token store)
- **Created at**, **expires at**: Timestamps

**Characteristics:**
- Tokens are issued by the backend after Google OIDC login
- Tokens are short-lived (access: 1 hour, refresh: 7 days)
- Token rotation: each refresh issues a new refresh token

---

### Audit Log

A record of significant actions for compliance and debugging.

**Key properties:**
- **ID**: Unique identifier
- **User ID**: Who performed the action
- **Action**: One of create_investigation, login, change_role, etc.
- **Resource type**: investigation, user, application, etc.
- **Resource ID**: Which resource was affected
- **Timestamp**: When this happened
- **Details**: Structured details (e.g., changes made)

**Recorded actions:**
- Authentication (login, token refresh, auth failure)
- State-changing operations (create investigation, assign app, change role)
- Configuration changes by ADMIN

**Retention:** 1 year (soft-delete, audit-only)

---

## States & Lifecycle

### Investigation Status

An investigation's lifecycle is a state machine:

```
pending
  ↓
running
  ├→ completed (success)
  ├→ failed (unrecoverable error)
  └→ timeout (10-minute limit exceeded, best-effort results)
```

Transitions:
- **pending → running**: Worker acquires the job
- **running → completed**: All investigation steps finish; report is ready
- **running → failed**: Unrecoverable error (bad app ID, all integrations down, job max retries exceeded)
- **running → timeout**: the deadline elapsed; return partial results (evidence collected so far). The deadline is 10 minutes, or earlier when the queue would cancel the handler before that (about 9 minutes 30 seconds with the 10-minute lease), so the outcome can still be stored

---

## Data Retention

- **Investigations & Evidence**: 90 days (soft-delete; can be restored by ADMIN)
- **Audit Logs**: 1 year (compliance retention)
- **User Tokens**: Deleted on expiration or user deletion

Soft-delete allows forensic recovery if needed; hard-delete is out of scope for V1.

---

## Operational Limits

- **Investigation timeout**: 10 minutes
- **Token budget per investigation**: 50,000 tokens (input + output, whichever LLM provider is configured)
- **Concurrent investigations per user**: 5
- **Global investigation queue cap**: 50 (beyond which new requests are rejected)
- **Job retries**: Max 3 with exponential backoff (10s, 30s, 90s)
- **Rate limit on start_investigation**: 1 per 30 seconds per user
- **Max lookback for time window**: 7 days (user can specify less)
- **Sampling confidence threshold**: Confidence adjusted downward if sampling > 10%

---

## Communication Protocol

### MCP (Model Context Protocol)

The machine-readable interface between OpenBot and the backend. All tools are MCP-based, returning structured JSON.

**Initial tools (V1):**
- `list_applications()` → user's assigned applications
- `get_application_health(app_id)` → current status (optional for V1)
- `start_investigation(app_id, description, time_window)` → create investigation, return ID + initial status
- `get_investigation_status(investigation_id)` → current status + progress estimate
- `get_investigation_report(investigation_id)` → final report (once completed)
- `list_investigations(app_id, status, date_range)` → paginated list (sort by date desc)

**Future tools (V2+):**
- `get_investigation_evidence(investigation_id)` → detailed evidence retrieval
- `get_application_metrics(app_id, metric_name)` → ad-hoc metric queries

---

## Layering

Findings, hypotheses, and recommendations are categorized by layer, guiding where action is taken:

- **Application**: Code-level issues (memory leak, algorithm inefficiency, exception handling)
- **Infrastructure**: Runtime/hardware (CPU throttled, disk full, network latency to external service)
- **Configuration**: Deployment or runtime settings (connection pool size, timeout values, service account permissions)

Each layer has a different resolution path: dev teams handle application, ops handle infrastructure, DevOps handle configuration.

---

## Degradation & Resilience

The system operates in **degraded mode** when one integration is unavailable:

- If Dynatrace is offline but Grafana is available: collect metrics/logs from Grafana, flag loss of Dynatrace traces and DQL queries, continue investigation
- If Grafana is offline but Dynatrace available: collect traces/metrics/logs from Dynatrace, flag loss of Grafana dashboards, continue investigation
- If both offline: investigation fails immediately with clear error ("Cannot proceed without at least one integration")

Degraded investigations are flagged in the report; confidence scores are adjusted accordingly.

---

## Terminology Notes

- **Evidence** = observed data (what we collected)
- **Finding** = pattern detected from evidence (what we noticed)
- **Hypothesis** = proposed explanation (why we think this happened)
- **Recommendation** = actionable guidance (what to do about it)

Do not conflate these terms. A finding without evidence is speculation. A hypothesis without findings is guessing. A recommendation without a hypothesis is noise.

