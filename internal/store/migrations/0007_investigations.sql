-- Investigations and what supports their reports. An investigation is
-- immutable once it is completed, failed or timed out: only the worker's
-- finish operation moves it out of pending or running, and it does so exactly
-- once. Evidence, findings, hypotheses and recommendations are written in the
-- same transaction as that final transition, so a retried job can never
-- duplicate them. deleted_at is the soft delete of the retention policy.

CREATE TABLE investigations (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    application_id uuid        NOT NULL REFERENCES applications (id),
    environment_id uuid        NOT NULL REFERENCES environments (id),
    -- No ON DELETE action: a user with investigations cannot be deleted.
    created_by     uuid        NOT NULL REFERENCES users (id),
    description    text        NOT NULL,
    window_start   timestamptz NOT NULL,
    window_end     timestamptz NOT NULL,
    status         text        NOT NULL DEFAULT 'pending'
                               CHECK (status IN ('pending', 'running', 'completed', 'failed', 'timeout')),
    -- Why the investigation failed or timed out; never holds secrets.
    reason         text        NOT NULL DEFAULT '',
    job_id         uuid        NOT NULL,
    created_at     timestamptz NOT NULL,
    started_at     timestamptz,
    completed_at   timestamptz,
    -- Narrative and quality of the report; its parts live in the tables below.
    summary        text        NOT NULL DEFAULT '',
    data_quality   jsonb       NOT NULL DEFAULT '[]',
    partial        boolean     NOT NULL DEFAULT false,
    token_usage    jsonb       NOT NULL DEFAULT '{}',
    deleted_at     timestamptz,
    CHECK (window_end > window_start)
);
CREATE INDEX investigations_user_idx   ON investigations (created_by, created_at DESC);
CREATE INDEX investigations_active_idx ON investigations (status) WHERE status IN ('pending', 'running');

CREATE TABLE investigation_evidence (
    id               uuid        PRIMARY KEY,
    investigation_id uuid        NOT NULL REFERENCES investigations (id),
    seq              integer     NOT NULL,
    integration_id   text        NOT NULL DEFAULT '',
    platform         text        NOT NULL,
    signal           text        NOT NULL,
    query            text        NOT NULL,
    window_start     timestamptz NOT NULL,
    window_end       timestamptz NOT NULL,
    data             jsonb       NOT NULL,
    quality          jsonb       NOT NULL,
    collected_at     timestamptz NOT NULL
);
CREATE INDEX investigation_evidence_idx ON investigation_evidence (investigation_id, seq);

CREATE TABLE investigation_findings (
    id               uuid        PRIMARY KEY,
    investigation_id uuid        NOT NULL REFERENCES investigations (id),
    seq              integer     NOT NULL,
    type             text        NOT NULL,
    description      text        NOT NULL,
    services         jsonb       NOT NULL DEFAULT '[]',
    evidence_ids     uuid[]      NOT NULL,
    confidence       integer     NOT NULL CHECK (confidence BETWEEN 0 AND 100),
    window_start     timestamptz NOT NULL,
    window_end       timestamptz NOT NULL,
    CHECK (cardinality(evidence_ids) > 0)
);
CREATE INDEX investigation_findings_idx ON investigation_findings (investigation_id, seq);

CREATE TABLE investigation_hypotheses (
    id               uuid        PRIMARY KEY,
    investigation_id uuid        NOT NULL REFERENCES investigations (id),
    seq              integer     NOT NULL,
    description      text        NOT NULL,
    layer            text        NOT NULL CHECK (layer IN ('application', 'infrastructure', 'configuration')),
    confidence       integer     NOT NULL CHECK (confidence BETWEEN 0 AND 100),
    finding_ids      uuid[]      NOT NULL,
    reasoning        text        NOT NULL,
    limitations      jsonb       NOT NULL DEFAULT '[]',
    CHECK (cardinality(finding_ids) > 0)
);
CREATE INDEX investigation_hypotheses_idx ON investigation_hypotheses (investigation_id, seq);

CREATE TABLE investigation_recommendations (
    id               uuid        PRIMARY KEY,
    investigation_id uuid        NOT NULL REFERENCES investigations (id),
    seq              integer     NOT NULL,
    hypothesis_id    uuid        NOT NULL,
    layer            text        NOT NULL CHECK (layer IN ('application', 'infrastructure', 'configuration')),
    description      text        NOT NULL,
    severity         text        NOT NULL CHECK (severity IN ('info', 'warning', 'critical')),
    audience         text        NOT NULL CHECK (audience IN ('dev', 'ops', 'devops')),
    confidence       integer     NOT NULL CHECK (confidence BETWEEN 0 AND 100)
);
CREATE INDEX investigation_recommendations_idx ON investigation_recommendations (investigation_id, seq);

-- The workflow's own record of what it did, one row per step and attempt.
CREATE TABLE investigation_steps (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    investigation_id uuid        NOT NULL REFERENCES investigations (id),
    seq              integer     NOT NULL,
    attempt          integer     NOT NULL,
    name             text        NOT NULL,
    outcome          text        NOT NULL CHECK (outcome IN ('ok', 'degraded', 'failed', 'skipped')),
    detail           text        NOT NULL DEFAULT '',
    started_at       timestamptz NOT NULL,
    finished_at      timestamptz NOT NULL
);
CREATE INDEX investigation_steps_idx ON investigation_steps (investigation_id, seq);
