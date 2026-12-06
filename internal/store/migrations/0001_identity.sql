-- Identity and OAuth foundation. Secrets (authorization codes, login attempts,
-- refresh tokens) are keyed by a hash and never stored in clear text.

CREATE TABLE users (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    display_name text        NOT NULL DEFAULT '',
    email        text        NOT NULL DEFAULT '',
    active       boolean     NOT NULL DEFAULT true,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now()
);

-- An external identity is provider + subject; the email is only an attribute.
CREATE TABLE user_identities (
    provider text NOT NULL,
    subject  text NOT NULL,
    user_id  uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    PRIMARY KEY (provider, subject)
);
CREATE INDEX user_identities_user_id_idx ON user_identities (user_id);

CREATE TABLE user_roles (
    user_id uuid PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    role    text NOT NULL CHECK (role IN ('ADMIN', 'USER'))
);

CREATE TABLE oauth_clients (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name          text        NOT NULL DEFAULT '',
    redirect_uris text[]      NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now()
);

-- Pending Google login attempts and issued authorization codes.
CREATE TABLE oauth_authorizations (
    token_hash     text PRIMARY KEY,
    kind           text        NOT NULL CHECK (kind IN ('login', 'code')),
    client_id      uuid        NOT NULL REFERENCES oauth_clients (id) ON DELETE CASCADE,
    redirect_uri   text        NOT NULL,
    state          text        NOT NULL DEFAULT '',
    code_challenge text        NOT NULL,
    nonce          text        NOT NULL DEFAULT '',
    user_id        uuid        REFERENCES users (id) ON DELETE CASCADE,
    expires_at     timestamptz NOT NULL
);
CREATE INDEX oauth_authorizations_expires_at_idx ON oauth_authorizations (expires_at);

-- Refresh tokens. Invalidation is by deleting the row.
CREATE TABLE oauth_tokens (
    token_hash text PRIMARY KEY,
    client_id  uuid        NOT NULL REFERENCES oauth_clients (id) ON DELETE CASCADE,
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    expires_at timestamptz NOT NULL
);
CREATE INDEX oauth_tokens_expires_at_idx ON oauth_tokens (expires_at);
CREATE INDEX oauth_tokens_user_id_idx ON oauth_tokens (user_id);
