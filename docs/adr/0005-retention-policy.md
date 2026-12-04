# ADR-0005: Soft-Delete with 90-Day Retention (Not Indefinite)

**Date:** 2026-12-04  
**Status:** Accepted (V1)

## Context

Investigations accumulate over time. Each investigation + evidence can be substantial (10s to 100s of KB of logs, metrics, trace data). Storage and query performance degrade if the dataset grows indefinitely.

We considered:

1. **Indefinite retention:** Keep all investigations forever. Full historical record.
2. **Hard-delete after N days:** Investigations older than 90 days are permanently deleted.
3. **Soft-delete after N days:** Investigations older than 90 days are marked deleted but can be restored by admin. (This is what we chose.)

## Decision

**Soft-delete with 90-day automatic retention for investigations and evidence.**

After 90 days, investigations are marked deleted (not shown in `list_investigations` by default), but records remain in the database. ADMIN can query deleted investigations for forensics. Audit logs are retained for 1 year.

## Rationale

- **Cost control:** Storage and query time grow linearly with investigation count. 90 days provides a reasonable window for most use cases (troubleshooting, root cause analysis, compliance audits).
- **Compliance simplicity:** Audit logs (1 year) provide compliance history without keeping full investigation data forever.
- **Forensic recovery:** Soft-delete allows ADMIN to restore investigations if needed (e.g., "What diagnosis did we give 60 days ago?"). Hard-delete is permanent; soft-delete is reversible.
- **Operational flexibility:** Can adjust retention later (increase to 6 months, decrease to 30 days) without redesigning the schema.

## Consequences

- **Data loss risk:** If 90 days passes and no one realizes they need an investigation, it's gone (after soft-delete).
- **Compliance uncertainty:** If your organization requires 2-year retention for diagnostics, 90 days is insufficient. Would require policy change.
- **Storage queries:** Soft-deleted records clutter the database; queries must exclude them. Added `is_deleted` checks in all queries.

## Examples

- **Day 1:** Investigation created. Visible in `list_investigations`.
- **Day 89:** Investigation still visible.
- **Day 91:** Investigation marked deleted; hidden from default queries. ADMIN can retrieve it with a special flag.
- **Day 365:** Audit logs for this investigation are still retained (for compliance). Investigation + evidence records may be hard-deleted (future, not in V1).

## Alternatives Rejected

- **Indefinite retention:** Storage grows without bound. Query performance degrades. Unnecessary historical data clutters the view. No clear compliance driver for keeping 2-year-old investigations.
- **Hard-delete immediately after retention:** No forensic recovery if admin realizes too late. Harder to explain to users ("your investigation disappeared").
- **Tiered storage (hot/warm/cold):** Overkill for V1. Archive old investigations to S3, recall on demand. Add this in V2 if storage is a bottleneck.

## Revisit

If operational data shows:
- Users frequently query investigations older than 90 days: extend retention to 180–365 days
- Storage is cheap; queries are still fast: consider indefinite retention
- Compliance audits require longer audit trails: extend audit log retention to 2 years or more

For V1, 90 days is a pragmatic starting point.

