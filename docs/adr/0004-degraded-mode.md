# ADR-0004: Degraded Mode with Parallel Integrations (Not Sequential Fallback)

**Date:** 2026-12-04  
**Status:** Accepted (V1)

## Context

Investigations depend on Dynatrace and Grafana for telemetry. Both may not always be available:

- Dynatrace API is down (maintenance, outage)
- Grafana is offline (misconfiguration, network issues)
- Credentials are invalid or permissions have changed
- One platform is intentionally not configured for this app

We considered two resilience strategies:

1. **Sequential fallback:** Try Dynatrace first. If it fails, try Grafana. If both fail, error out.
2. **Parallel degraded mode:** Query both simultaneously. Continue investigation with whichever integrations succeed. Flag unavailable ones in the report.

## Decision

**Parallel degraded mode.** The agent queries both Dynatrace and Grafana concurrently. If one fails, the investigation continues with available data.

## Rationale

- **Richer evidence:** Both Dynatrace and Grafana have complementary strengths (Dynatrace: traces + RUM; Grafana: unified metrics + logs across stacks). Querying both produces better diagnosis.
- **Resilience:** A temporary API outage on one platform does not block investigation. User gets degraded but useful results.
- **User awareness:** Report clearly flags which integrations were unavailable or degraded (sampling rate, timeout). User understands the analysis was based on incomplete data.
- **Fault isolation:** If Dynatrace is flaky today but Grafana is solid, the agent delivers value from Grafana while Dynatrace is unreliable.

## Consequences

- **Partial results:** Investigation may complete with only 50% of expected evidence. Confidence scores must be adjusted accordingly.
- **Complexity in connectors:** Each connector must handle failures gracefully (timeout, auth error, rate limit) without blocking the other. Requires concurrent error handling.
- **User confusion risk:** If investigation succeeds with degraded data, user might not realize they're missing Dynatrace traces. Mitigated by clear reporting.

## Example Scenarios

### Scenario 1: Dynatrace misconfigured, Grafana works
Investigation proceeds with Grafana metrics + logs. Report flags: "Dynatrace auth failed (401). Analysis based on Grafana data only; traces unavailable."

### Scenario 2: Dynatrace times out, Grafana fast
Agent continues. Report flags: "Dynatrace timed out after 30s. Analysis based on Grafana data."

### Scenario 3: Both unavailable
Investigation fails immediately with clear error: "Cannot proceed; no integrations available."

## Alternatives Rejected

- **Sequential fallback:** "Try Dynatrace, then Grafana" is simpler to implement but loses the value of both platforms. If Dynatrace is slow (30s timeout), user waits 30s before Grafana kicks in. And Dynatrace often gives traces that Grafana cannot match.
- **Fail-fast:** Require both integrations to succeed. Inflexible; any single platform issue blocks diagnosis.

## Revisit

If operational data shows:
- One integration is reliably available (99.99% uptime), the other flaky: could optimize to prefer the reliable one
- Concurrent querying causes resource exhaustion: could switch to sequential + timeout fallback
- Users consistently ignore degradation warnings: could make warnings more prominent or fail faster

For V1, assume both integrations are reasonably available; optimize for richness over speed.

