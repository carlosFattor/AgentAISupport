# ADR-0001: Immutable Investigations with Independent Re-runs

**Date:** 2026-12-04  
**Status:** Accepted (V1)

## Context

Investigations collect telemetry from Dynatrace and Grafana at a point in time, formulate hypotheses, and produce a diagnostic report. As systems change and new data arrives, users may want to re-investigate the same problem.

We considered three models:

1. **Mutable investigations** (investigation record is updated when user triggers re-run)
2. **Immutable with follow-up mode** (special "re-investigate" action that updates the same investigation record)
3. **Immutable with independent re-runs** (each re-investigation is a separate investigation record)

## Decision

**Immutable investigations. Each new investigation is independent.**

When a user suspects a problem has recurred or wants to re-diagnose with updated integrations, they create a new investigation. The old investigation remains in the report history.

## Rationale

- **Simpler data model:** No update-in-place logic; investigations are write-once. Audit trail is natural (each investigation is a snapshot).
- **Historical accuracy:** Each investigation captures the evidence, integrations, and agent reasoning at that moment. Useful for "what was the diagnosis on Dec 1?" queries.
- **Clear causality:** User can trace which investigation led to which action (fix deployed, etc.) without confusion from updates.

## Consequences

- **User inconvenience:** Re-investigating the same app requires creating a new investigation. No "click to re-run" button on the report.
- **Storage:** Multiple investigations for the same app create redundant evidence records. Mitigated by 90-day retention policy.
- **UX opportunity:** OpenBot can offer quick shortcuts ("Re-investigate this app?") to reduce friction.

## Alternatives Rejected

- **Mutable investigations:** Complicates schema (audit trail, versioning). Re-running updates the report in-place, losing the original diagnosis if conditions have changed. Harder to trace causality.
- **Follow-up mode:** Adds special-case logic without solving the core problem (old diagnosis is lost anyway). Extra complexity for minimal UX gain.

## Revisit

This decision is revisable if users strongly prefer stateful updates or if storage becomes a bottleneck (unlikely in V1). Soft-delete retention (90 days) can be extended if historical continuity is later desired.

