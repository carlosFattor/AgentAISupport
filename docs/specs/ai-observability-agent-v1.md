# Spec: AI Observability Agent V1 (read-only diagnosis via OpenBot + MCP)

> Issue title: `Spec: AI Observability Agent V1 (read-only diagnosis via OpenBot + MCP)`
> Label to apply: `ready-for-agent`

## Problem Statement

Engineers who support applications monitored by Dynatrace and Grafana spend a long time manually collecting metrics, logs and traces, correlating them, and guessing at root causes. There is no internal tool that does this correlation for them, keeps an auditable record of what was found, and works from the conversational tool (OpenBot) they already use. Whatever is built must never change the monitored environments, and each person must be individually authenticated and only see their own work.

## Solution

An internal platform, the **AI Observability Agent**, exposed to OpenBot as a remote MCP server. A **User** asks about an **Application** and an **Investigation** is registered and returned immediately. A background worker collects **Evidence** from Dynatrace and Grafana, derives **Findings**, formulates ranked **Hypotheses**, and writes a **Report** with **Recommendations**. The user polls status and reads the report. V1 is reactive, read-only and diagnosis-only, with per-user authentication via Google OIDC and platform-issued OAuth tokens.

Domain vocabulary is defined in `CONTEXT.md`; decisions are recorded in `docs/adr/0001`–`0007`.

## User Stories

1. As a User, I want to connect OpenBot to the remote MCP endpoint over HTTPS, so that I can use the agent from my own machine.
2. As a User, I want to sign in with my Google account, so that I do not need a separate credential.
3. As a User, I want my identity to be tied to my own tokens, so that no one else can act as me.
4. As a User, I want expired or invalid tokens to be rejected with a clear error, so that I know when to re-authenticate.
5. As a User, I want my access token to renew via refresh without logging in again, so that long sessions are not interrupted.
6. As a User, I want refresh tokens to rotate on use, so that a leaked token has limited value.
7. As a User, I want a deactivated account to lose access immediately, so that departed colleagues cannot use the platform.
8. As a User, I want to list the Applications assigned to me, so that I know what I can investigate.
9. As a User, I want to see only my assigned Applications, so that I am not exposed to other teams' systems.
10. As a User, I want to check an Application's overall health, so that I can decide whether an Investigation is needed.
11. As a User, I want to start an Investigation by naming an Application, a description and a time window, so that the agent focuses on my problem.
12. As a User, I want `start_investigation` to return an identifier and initial status quickly, so that OpenBot does not hang.
13. As a User, I want to be rejected with a clear message when my time window exceeds the maximum lookback (7 days), so that I can correct it.
14. As a User, I want to be rejected when I start more than one Investigation every 30 seconds, so that accidental spam does not burn LLM budget.
15. As a User, I want to be rejected when I already have 5 concurrent Investigations, so that the system stays fair.
16. As a User, I want to be told when the global queue (50) is full, so that I know to retry later.
17. As a User, I want to poll `get_investigation_status` and see pending, running, completed, failed or timeout, so that I can follow progress.
18. As a User, I want an Investigation that exceeds 10 minutes to end as timeout with best-effort results, so that I still get something useful.
19. As a User, I want the final Report as structured data plus narrative summaries, so that OpenBot can render it well.
20. As a User, I want the Report to separate Evidence, Findings, Hypotheses and Recommendations, so that I can tell fact from interpretation.
21. As a User, I want multiple Hypotheses with confidence scores, so that I can judge alternatives myself.
22. As a User, I want each Finding and Hypothesis to point to the Evidence supporting it, so that I can verify the conclusion.
23. As a User, I want each Hypothesis labelled application, infrastructure or configuration, so that I route it to the right team.
24. As a User, I want Recommendations to be specific when the data allows and to admit uncertainty when it does not, so that I am not misled.
25. As a User, I want the Report to say when data was insufficient or the window was quiet, so that "no anomalies" is not read as "healthy".
26. As a User, I want the Report to flag when Dynatrace or Grafana was unavailable, so that I understand its limits.
27. As a User, I want confidence reduced and sampling stated when trace sampling exceeds 10%, so that I do not over-trust sparse data.
28. As a User, I want sensitive values (customer ids, tokens) redacted in my Report, so that I do not leak PII.
29. As a User, I want to list my Investigations filtered by Application, status and date range, newest first and paginated, so that I can find past work.
30. As a User, I want to be denied access to other users' Investigations, so that my work stays private.
31. As a User, I want to start a new Investigation to re-check a problem, so that earlier Reports remain a faithful snapshot (ADR-0001).
32. As an ADMIN, I want to create Applications and assign them to Users, so that access is controlled centrally.
33. As an ADMIN, I want to configure per-Application Dynatrace and Grafana credentials, so that connectors use least-privilege read-only access.
34. As an ADMIN, I want credentials stored encrypted and never logged, so that a database or log leak does not expose them.
35. As an ADMIN, I want to update an Application's integration credentials, with past Investigations unchanged, so that rotation does not rewrite history.
36. As an ADMIN, I want to map an Application to its services, so that diagnosis is scoped correctly.
37. As an ADMIN, I want to see all Investigations, so that I can review quality and usage.
38. As an ADMIN, I want to see unredacted Evidence, so that I can audit what was collected.
39. As an ADMIN, I want ADMIN role granted only through secure configuration, so that the first user to log in is not automatically privileged.
40. As an ADMIN, I want new Google users auto-provisioned as USER, so that onboarding needs no manual step.
41. As an ADMIN, I want identities keyed by provider and subject rather than email, so that email changes do not break accounts.
42. As an ADMIN, I want authentication events and state-changing actions audited (retained 1 year), so that I can trace who did what.
43. As an operator, I want Investigations and their job created in one transaction, so that no Investigation exists without a job.
44. As an operator, I want multiple workers to acquire jobs concurrently with leases, so that no job is processed twice.
45. As an operator, I want abandoned jobs to be re-acquired after the lease expires, so that crashes do not strand work.
46. As an operator, I want failed jobs retried up to 3 times with 10s, 30s and 90s backoff, restarting from scratch, so that transient errors self-heal.
47. As an operator, I want an Investigation marked failed with a reason after retries are exhausted, so that failures are visible and persisted.
48. As an operator, I want a failed connector retried once, then the Investigation to continue with the other platform, so that one outage does not block diagnosis.
49. As an operator, I want an Investigation to fail clearly when both platforms are unavailable, so that users are not given an empty Report.
50. As an operator, I want a 50,000-token budget and a duration limit per Investigation, with usage recorded, so that LLM cost is bounded and attributable.
51. As an operator, I want no tool to be able to modify monitored environments, so that V1 stays strictly read-only.
52. As an operator, I want traces, metrics and structured logs correlated by request, job and Investigation id, so that I can debug the platform itself.
53. As an operator, I want Investigations and Evidence soft-deleted after 90 days, so that storage is bounded but recoverable by an ADMIN (ADR-0005).
54. As an operator, I want deploy, backup, restore and rollback documented and tested, so that the platform can be recovered.

## Implementation Decisions

- **Shape:** modular monolith in Go (Gin), PostgreSQL for persistence and the job queue, Eino for the investigation workflow, an LLM reached through Eino's chat model interface, with the provider (OpenAI, Anthropic or Google) chosen by configuration (ADR-0007, which supersedes the hardcoded GPT-4 of ADR-0003), OpenTelemetry plus `log/slog` for platform observability.
- **Modules:** MCP Server (tool surface only), Application Services (all business rules and authorization), Identity & OAuth (Google OIDC with Authorization Code + PKCE; platform-issued short-lived access tokens; rotating refresh tokens stored as hashes), Catalog (Applications, Environments, Services, Integrations), Investigation (lifecycle, Evidence, Findings, Hypotheses, Recommendations, Report), Worker/Queue (PostgreSQL-backed, leases, retries, backoff), Connectors (Dynatrace, Grafana; read-only, normalise to Evidence), Audit.
- **MCP tools (V1):** `list_applications`, `get_application_health`, `start_investigation`, `get_investigation_status`, `get_investigation_report`, `list_investigations`. Later: `get_application_metrics`, `get_investigation_evidence`. Errors are returned as a machine-readable code plus a human-readable message.
- **Tokens:** the Google token is never used as an MCP token. No `revoked_at`, `last_used_at` or session-history fields in V1; invalidate by deleting records. Validate issuer, audience, signature and expiry.
- **Authorization:** RBAC with ADMIN and USER, plus ownership. USER sees only their own Investigations and assigned Applications; ADMIN sees all (ADR-0006). Enforced server-side in Application Services, never only in the tool layer.
- **Investigation lifecycle (validated in the prototype):** `pending → running → completed | failed | timeout`. Investigations are immutable once terminal; re-running creates a new Investigation (ADR-0001). Reactive only (ADR-0002).
- **Investigation flow:** identify Application, Environment and services → confirm time window → collect metrics, logs, traces in parallel from both platforms (ADR-0004) → normalise to Evidence (source, query, time window, sampling rate, collected-at) → detect anomalies with rules → LLM correlates, forms Hypotheses and Recommendations → persist Report. Rules detect; the LLM explains and ranks.
- **Degraded mode:** one platform down means continue and flag, with lowered confidence; both down means fail.
- **Limits:** 10-minute Investigation timeout; 50,000 tokens per Investigation; 5 concurrent per User; global queue cap 50; `start_investigation` rate limit of 1 per 30 s per User; 7-day max lookback; 3 job attempts with 10/30/90 s backoff.
- **Data model groups:** identity and security (`users`, `user_identities`, `user_roles`, `oauth_clients`, `oauth_authorizations`, `oauth_tokens`, `audit_logs`); catalog (`applications`, `integrations`); investigation (`investigations`, `investigation_jobs`, `investigation_steps`, `tool_executions`, `evidence`, `findings`, `recommendations`). Investigations record `created_by`. No organisation or tenant entities. Add indexes and constraints that support the queue (lease and status) and listing filters.
- **Redaction:** Evidence stored raw; Reports redact for USER and show unredacted to ADMIN.
- **Retention:** Investigations and Evidence 90 days, then soft-deleted (ADR-0005); audit logs 1 year.
- **Application access:** only an ADMIN creates Applications and assigns them to Users; a User reaches only assigned Applications, with no self-service sharing. This extends the roadmap, which does not describe assignment, and was agreed during design.
- **Integration credentials:** held per Application and per Integration, entered by an ADMIN and stored encrypted. An ADMIN can replace them at any time; only future Investigations use the new credentials. An Investigation records which Integration it used, never the credential itself, so past Investigations stay intact and no secret is copied into investigation data.
- **Delivery order (roadmap gates):** Etapa 1 POC (OpenBot + MCP + Google OIDC with at least two distinct users) is a hard gate before the rest; then backend foundation, connectors, Eino workflow, full MCP tools, production readiness.

## Testing Decisions

- **Single seam:** the MCP tool contract over Streamable HTTP. Tests act as OpenBot would and assert only external behaviour: tool responses, error codes, persisted outcomes visible through the tools, and audit entries. Not internal functions, SQL or prompt text.
- **Real:** PostgreSQL (job queue, leases, retries, RBAC, audit all exercised for real).
- **Faked at the boundary:** Google OIDC (fake IdP), Dynatrace and Grafana (fakes that can time out, return 401/403, paginate, sample), and the LLM (scripted responses, token counts, timeouts). The worker is driven explicitly (one poll cycle) with an injectable clock, so tests need no sleeps.
- **Behaviours to cover:** two-user isolation and token non-sharing; expired/invalid token; inactive user; role and ownership enforcement; fast return from `start_investigation`; atomic Investigation+job creation; concurrent workers not double-processing; lease recovery; retry and backoff then failure; degraded mode and both-down failure; timeout with partial results; insufficient-data reporting; every Finding/Hypothesis linking to stored Evidence; rate and concurrency limits; redaction by role; retention soft-delete; no write path to monitored systems.
- **Prior art:** none in the repo yet. `PROTOTYPE-investigation-state-machine.html` is a throwaway walkthrough of the lifecycle, isolation, degradation, polling and retry scenarios, useful as a scenario checklist.

## Out of Scope

Web frontend; Kafka; Redis; Kubernetes; RAG and pgvector; multi-agent architecture; Slack/Teams; automatic remediation; multi-tenancy and organisations; proactive monitoring; LLM provider abstraction; cross-user sharing of Investigations; Investigation cancellation, priorities and cross-Investigation pattern detection; response caching or deduplication across users; push notifications (polling only).

## Further Notes

- **Open risks from the roadmap:** OpenBot's OAuth-per-user and shared MCP configuration behaviour (Etapa 1), OpenBot's PolyForm Noncommercial licence for the intended use, Grafana data-source access, Dynatrace API coverage, and the telemetry correlation strategy. Etapa 1 must resolve the first two before further investment.
- **Roadmap gap:** Application-to-User assignment and per-Application credentials are decisions made outside the roadmap document (see Implementation Decisions). Consider adding them to the roadmap's scope table.
- **Not yet decided:** hosting target (VPS vs managed cloud), secrets store, and effort estimates, which the roadmap defers until after the POC.
