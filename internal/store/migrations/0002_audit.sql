-- Append-only audit log. The application has no update or delete path for it.
-- Details hold identifiers and reasons, never tokens, secrets or email addresses.

CREATE TABLE audit_logs (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Insertion order: breaks ties between entries with the same timestamp so
    -- the newest-first order is stable and a cursor is a precise position.
    seq           bigint      GENERATED ALWAYS AS IDENTITY,
    occurred_at   timestamptz NOT NULL,
    -- Empty for the system and for unauthenticated actors such as client registration.
    actor_user_id uuid        REFERENCES users (id) ON DELETE SET NULL,
    action        text        NOT NULL,
    resource_type text        NOT NULL,
    resource_id   text        NOT NULL DEFAULT '',
    details       jsonb       NOT NULL DEFAULT '{}'
);

CREATE INDEX audit_logs_occurred_at_idx ON audit_logs (occurred_at DESC, seq DESC);
CREATE INDEX audit_logs_actor_idx       ON audit_logs (actor_user_id, occurred_at DESC);
CREATE INDEX audit_logs_resource_idx    ON audit_logs (resource_type, resource_id, occurred_at DESC);
CREATE INDEX audit_logs_action_idx      ON audit_logs (action, occurred_at DESC);
