# ADR-0006: User-Siloed Authorization (No Cross-User Investigation Sharing)

**Date:** 2026-12-04  
**Status:** Accepted (V1)

## Context

The platform has multiple users (dev team, ops team, etc.). When one user runs an investigation, should other users see it?

We considered:

1. **User-siloed:** Each user sees only investigations they created. ADMIN sees all.
2. **Shared by default:** All investigations visible to all users (except sensitive data redacted).
3. **Opt-in sharing:** Investigations are private by default; creator can share with specific users.

## Decision

**User-siloed. Each USER sees only investigations they created. ADMIN sees all.**

Authorization is by ownership + role. No cross-user sharing mechanism in V1.

## Rationale

- **Simplicity:** Minimal authorization logic. Query filter: `WHERE created_by = current_user OR current_user_role = 'ADMIN'`.
- **Data isolation:** No accidental exposure of one team's diagnostics to another. Clear security boundary.
- **Privacy:** Users can be confident their investigations (which may contain performance data or patterns about their app) are not visible to peers.
- **Audit clarity:** Every investigation has a clear owner; easier to track who initiated what.

## Consequences

- **Reduced collaboration:** If a USER needs to share findings with a peer, they must screenshot or manually summarize. No programmatic sharing.
- **Duplication:** Multiple users investigating the same problem must each run their own investigation (if they don't have access to others' results).
- **Context loss:** When a USER leaves, their investigation history may be lost (unless ADMIN exports it). No institutional memory.

## Scenarios

### Scenario 1: Dev and Ops investigating the same incident
- **Dev user (Alice):** Creates investigation "Payment API latency spike"
- **Ops user (Bob):** Cannot see Alice's investigation. Must create their own.
- **Outcome:** Two investigations, possibly with conflicting diagnoses or duplicated effort.

### Scenario 2: ADMIN oversight
- **ADMIN user:** Can see all investigations across all users.
- **Use case:** Reviewing trends, ensuring quality of diagnoses, spot-checking outliers.

## Alternatives Rejected

- **Shared by default:** Useful for cross-team collaboration, but blurs data ownership. Privacy concerns if investigations reveal app internals. Requires careful redaction logic.
- **Opt-in sharing:** Better privacy than "shared by default," but adds complexity (sharing table, permissions, audit). UI for managing shares adds friction. Overkill if most investigations are created for one's own app.

## Migration Path (V2+)

If collaboration becomes a bottleneck, revisit:

1. **Investigation teams:** Group users (e.g., "Payment team"). Users in a team can see each other's investigations.
2. **Sharing by ADMIN:** ADMIN explicitly grants access to specific investigations (e.g., "share this incident report with the ops team").
3. **Public investigations:** Mark investigations as shareable (opt-in); include anonymized versions in team dashboards.

For V1, focus on individual diagnosis. Collaboration is a V2 feature.

