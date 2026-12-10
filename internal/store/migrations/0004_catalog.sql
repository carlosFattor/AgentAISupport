-- Catalog: applications, their environments, who may investigate them, and the
-- integrations (credentials for an observability platform) per environment.

CREATE TABLE applications (
    id         uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    seq        bigint      GENERATED ALWAYS AS IDENTITY,
    name       text        NOT NULL CHECK (name = btrim(name) AND length(name) BETWEEN 1 AND 100),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX applications_name_idx ON applications (lower(name));

CREATE TABLE environments (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    seq            bigint      GENERATED ALWAYS AS IDENTITY,
    application_id uuid        NOT NULL REFERENCES applications (id),
    name           text        NOT NULL CHECK (name = btrim(name) AND length(name) BETWEEN 1 AND 100),
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX environments_name_idx ON environments (application_id, lower(name));

-- A user reaches an application only through an assignment made by an ADMIN.
-- No ON DELETE action: a user with assignments cannot be deleted, like audit history.
CREATE TABLE application_users (
    application_id uuid        NOT NULL REFERENCES applications (id),
    user_id        uuid        NOT NULL REFERENCES users (id),
    assigned_at    timestamptz NOT NULL,
    PRIMARY KEY (application_id, user_id)
);
CREATE INDEX application_users_user_idx ON application_users (user_id);

-- The credential is sealed with AES-256-GCM using the environment id and the
-- platform as additional authenticated data, so a sealed value cannot be moved
-- to another environment or platform. credentials_version changes on every
-- replacement so a health check that started before a replacement cannot write
-- its result over the new credentials.
CREATE TABLE integrations (
    id                  uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    application_id      uuid        NOT NULL REFERENCES applications (id),
    environment_id      uuid        NOT NULL REFERENCES environments (id),
    platform            text        NOT NULL CHECK (platform IN ('dynatrace')),
    url                 text        NOT NULL,
    sealed_token        bytea       NOT NULL,
    nonce               bytea       NOT NULL,
    key_version         integer     NOT NULL DEFAULT 1,
    credentials_version integer     NOT NULL DEFAULT 1,
    status              text        NOT NULL DEFAULT 'unverified'
                                    CHECK (status IN ('unverified', 'active', 'misconfigured', 'unreachable')),
    status_message      text        NOT NULL DEFAULT '',
    last_verified_at    timestamptz,
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    removed_at          timestamptz
);
CREATE UNIQUE INDEX integrations_environment_platform_idx
    ON integrations (environment_id, platform) WHERE removed_at IS NULL;
