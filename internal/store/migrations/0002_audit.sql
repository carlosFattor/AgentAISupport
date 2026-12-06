-- Append-only audit log. The application has no update or delete path for it.
-- Details hold identifiers and reasons, never tokens, secrets or email addresses.

CREATE TABLE audit_logs (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Insertion order: breaks ties between entries with the same timestamp so
    -- the newest-first order is stable and a cursor is a precise position.
    seq           bigint      GENERATED ALWAYS AS IDENTITY,
    occurred_at   timestamptz NOT NULL,
    -- Empty for the system and for unauthenticated actors such as client
    -- registration. No ON DELETE action: a user with audit history cannot be
    -- deleted, so deleting never rewrites or erases history.
    actor_user_id uuid        REFERENCES users (id),
    action        text        NOT NULL,
    resource_type text        NOT NULL,
    resource_id   text        NOT NULL DEFAULT '',
    details       jsonb       NOT NULL DEFAULT '{}'
);

CREATE INDEX audit_logs_occurred_at_idx ON audit_logs (occurred_at DESC, seq DESC);
CREATE INDEX audit_logs_actor_idx       ON audit_logs (actor_user_id, occurred_at DESC);
CREATE INDEX audit_logs_resource_idx    ON audit_logs (resource_type, resource_id, occurred_at DESC);
CREATE INDEX audit_logs_action_idx      ON audit_logs (action, occurred_at DESC);

-- Entries are append-only: the database itself refuses to rewrite one. Deleting
-- is left open for the retention purge that a later slice will add.
CREATE FUNCTION audit_logs_reject_update() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit_logs entries are append-only';
END;
$$;

CREATE TRIGGER audit_logs_no_update
    BEFORE UPDATE ON audit_logs
    FOR EACH ROW EXECUTE FUNCTION audit_logs_reject_update();
