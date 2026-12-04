# ADR-0002: Reactive Investigations Only (No Proactive Monitoring)

**Date:** 2026-12-04  
**Status:** Accepted (V1)

## Context

Observability platforms like Dynatrace and Grafana support continuous monitoring with proactive alerting. An observability *agent* could:

1. **Reactive mode:** User reports a problem → agent investigates on-demand
2. **Proactive mode:** Agent continuously scans metrics/logs, detects anomalies, alerts users to problems

Proactive mode sounds ideal for a diagnostics agent, but it has significant infrastructure and operational implications.

## Decision

**Reactive investigations only for V1.** Users initiate investigations by describing a problem; the agent collects evidence and diagnoses.

No background monitoring, no continuous state, no proactive alerts. The agent is a *diagnostic tool* (problem-focused), not a *monitoring system* (always-on).

## Rationale

- **Scope reduction:** Eliminates continuous worker processes, state management (which anomalies have we seen?), alerting infrastructure, and threshold tuning.
- **Cost control:** No idle LLM calls or unnecessary evidence collection. Costs scale with investigation count, not system uptime.
- **Clear ownership:** Dynatrace and Grafana already do proactive alerting. The agent provides *deeper diagnosis* when users bring problems to it.
- **User control:** Users ask specific questions; agent investigates targeted problems. Reduces false positives and noise.

## Consequences

- **No automatic problem discovery:** Users must know something is wrong before the agent can help. Relies on external alerting (Dynatrace, Grafana, customer complaints).
- **Reactive only:** Agent cannot say "Hey, your payment service has been degrading for 2 hours." It can only say "Here's why your payment service is slow *right now*."

## Alternatives Rejected

- **Continuous monitoring:** Requires persistent state (which anomalies have we flagged?), threshold tuning, alert fatigue management. Doubles the infrastructure and complexity. Better handled by existing monitoring platforms.
- **Hybrid (scheduled scans):** Runs investigations on a schedule (e.g., hourly). Still has cost and state-management overhead; less useful than on-demand investigation.

## Future Work (V2+)

If users request proactive monitoring, consider:
- Scheduled investigation runs (hourly, daily) for critical apps
- Simple anomaly detection (spike in error rate, latency > baseline) without LLM
- Integration with Dynatrace's built-in anomaly detection to trigger investigations

For V1, the agent focuses on **depth of diagnosis**, not breadth of coverage.

