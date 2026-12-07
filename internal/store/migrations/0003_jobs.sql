-- Generic job queue. Workers claim rows with SELECT ... FOR UPDATE SKIP LOCKED;
-- a claim holds a lease, and only the holder of the current lease token can
-- finish the job.

CREATE TABLE jobs (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    kind             text        NOT NULL,
    payload          jsonb       NOT NULL DEFAULT '{}',
    status           text        NOT NULL CHECK (status IN ('pending', 'running', 'completed', 'failed')),
    attempt          integer     NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    -- A pending job is claimable once run_after has passed; retries push it forward.
    run_after        timestamptz NOT NULL,
    lease_expires_at timestamptz,
    -- Identifies one claim, so a worker that lost its lease cannot finish the job.
    lease_token      text,
    leased_by        text,
    started_at       timestamptz,
    completed_at     timestamptz,
    last_error       text        NOT NULL DEFAULT '',
    -- Optional: enqueueing twice with the same key returns the same job.
    idempotency_key  text        UNIQUE,
    created_at       timestamptz NOT NULL
);

CREATE INDEX jobs_claim_pending_idx ON jobs (run_after, created_at) WHERE status = 'pending';
CREATE INDEX jobs_claim_running_idx ON jobs (lease_expires_at) WHERE status = 'running';
CREATE INDEX jobs_kind_idx ON jobs (kind, status);
