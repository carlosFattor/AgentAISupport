# Etapa 2 (slice 1): PostgreSQL-backed identity, tokens and RBAC

Spec: #3. It replaces the in-memory stores of the Etapa 1 POC (`docs/poc-etapa-1.md`): users, Google identities, roles, OAuth clients, login attempts, authorization codes and refresh tokens now live in PostgreSQL, so sessions survive restarts and several instances can share one database.

## Run

1. Start PostgreSQL (any 13+; the tests use `postgres:18`):
   ```
   docker run -d --name agent-postgres -e POSTGRES_PASSWORD=agent -e POSTGRES_DB=agent -p 5432:5432 postgres:18
   ```
2. Copy `.env.example` to `.env`, fill in `DATABASE_URL`, the Google client and a `SIGNING_KEY` of at least 32 characters, then:
   ```
   set -a; source .env; set +a; go run ./cmd/server
   ```
   Migrations are applied at startup and are safe to run again. The server refuses to start without a valid signing key or database URL.

| Variable | Required | Meaning |
| --- | --- | --- |
| `BASE_URL` | yes | Public URL; HTTPS unless loopback. |
| `DATABASE_URL` | yes | PostgreSQL connection string. |
| `SIGNING_KEY` | yes | Access-token secret, 32+ bytes, kept fixed across restarts. |
| `ENCRYPTION_KEY` | yes | Key for integration credentials, base64 or hex of 32+ bytes (`openssl rand -base64 32`), kept fixed. See [Etapa 3 catalog](./etapa-3-catalog.md). |
| `GOOGLE_CLIENT_ID` / `GOOGLE_CLIENT_SECRET` | yes | Google OAuth client. |
| `GOOGLE_ISSUER` | no | Defaults to `https://accounts.google.com`. |
| `ADMIN_SUBJECTS` | no | Google `sub` values that are ADMIN at every login (read the `sub` from the `user signed in` log line). |
| `ACCESS_TOKEN_TTL` / `REFRESH_TOKEN_TTL` | no | Go durations; defaults `1h` and `168h`. |
| `DB_TIMEOUT` | no | Timeout of each database operation, default `5s`. |
| `LISTEN_ADDR` | no | Defaults to `:8080`. |

## Endpoints

- `GET /healthz`: liveness, never touches the database.
- `GET /readyz`: readiness, `503` while the database is unreachable.
- OAuth and MCP endpoints as in the POC (`/.well-known/*`, `/register`, `/authorize`, `/token`, `/mcp`).

## Database

The schema lives in `internal/store/migrations` and is applied at startup. Secrets are never stored in clear text: `token_hash` columns hold a SHA-256 of the authorization code, login attempt id or refresh token.

```mermaid
erDiagram
    users ||--o{ user_identities : "has"
    users ||--|| user_roles : "has one"
    users ||--o{ oauth_authorizations : "owns codes"
    users ||--o{ oauth_tokens : "owns refresh tokens"
    users ||--o{ audit_logs : "acts in"
    oauth_clients ||--o{ oauth_authorizations : "starts"
    oauth_clients ||--o{ oauth_tokens : "holds"

    users {
        uuid id PK
        text display_name
        text email "attribute, not a key"
        boolean active
        timestamptz created_at
        timestamptz updated_at
    }
    user_identities {
        text provider PK "e.g. google"
        text subject PK "Google sub"
        uuid user_id FK
    }
    user_roles {
        uuid user_id PK, FK
        text role "ADMIN or USER"
    }
    oauth_clients {
        uuid id PK
        text name
        text_array redirect_uris
        timestamptz created_at
    }
    oauth_authorizations {
        text token_hash PK "hash of login id or code"
        text kind "login or code"
        uuid client_id FK
        text redirect_uri
        text state
        text code_challenge "PKCE"
        text nonce
        uuid user_id FK "set for codes"
        timestamptz expires_at
    }
    oauth_tokens {
        text token_hash PK "hash of refresh token"
        uuid client_id FK
        uuid user_id FK
        timestamptz expires_at
    }
    audit_logs {
        uuid id PK
        bigint seq "insertion order, breaks time ties"
        timestamptz occurred_at
        uuid actor_user_id FK "empty for the system or anonymous callers"
        text action "login, change_role, ..."
        text resource_type "user, oauth_client, login_attempt"
        text resource_id
        jsonb details "ids and reasons only"
    }
    schema_migrations {
        text version PK
        timestamptz applied_at
    }
```

- A person is identified by `provider` + `subject` in `user_identities`; the email on `users` is only an attribute and can change.
- `user_roles` holds exactly one role per user. It is read on every request, never copied into a token.
- `oauth_authorizations` holds two short-lived kinds of row: a pending Google login (`login`) and an issued authorization code (`code`). Both are deleted when consumed.
- `oauth_tokens` holds refresh tokens. Rotation deletes the old row and inserts a new one; there is no revoked flag, invalidation is deletion.
- Deleting a `users` row or an `oauth_clients` row cascades to the rows that reference it. Rows past `expires_at` are purged whenever new credentials are written.
- `audit_logs` is append-only: the application has no update or delete path. See [Audit log](#audit-log).
- `schema_migrations` records which migration files have been applied. Access tokens are signed JWTs and are not stored.

## Roles and tools

Everyone who signs in with Google is a USER, except the subjects in `ADMIN_SUBJECTS`, who are ADMIN at every login. The role and the active flag are read from the database on every request.

| Tool | Who | What |
| --- | --- | --- |
| `whoami` | everyone | Your identity and role. |
| `list_users` | ADMIN | All users with role and status. |
| `set_user_role` | ADMIN | Promote or demote another user (`ADMIN` or `USER`). |
| `set_user_active` | ADMIN | Activate or deactivate another user; deactivation applies at once. |
| `list_audit_logs` | ADMIN | Read the audit log, newest first, with filters and pagination. |

USERs do not see the admin tools in the tool list, and calling them by name fails with code `forbidden`. Failed tool calls return JSON with a machine-readable `code` (`forbidden`, `not_found`, `invalid_argument`, `conflict`, `access_denied`) and a `message`. `set_user_role` and `set_user_active` return the user as it is after the change. An ADMIN cannot change their own role or status. A configured ADMIN who is demoted through a tool becomes ADMIN again at the next login, by design.

## Audit log

Spec: #4. Significant identity events are written to an append-only log in PostgreSQL and an ADMIN reads them with `list_audit_logs`.

| Action | Recorded when | Actor |
| --- | --- | --- |
| `create_user` | A person signs in for the first time. | system |
| `login` | A sign-in succeeds. | the user |
| `token_refresh` | A refresh token is exchanged. | the user |
| `login_refused`, `token_refresh_refused`, `request_refused` | A deactivated user tries to sign in, renew a token or call the MCP endpoint. | the user |
| `login_failed` | The Google verification of a real login attempt fails. | none |
| `change_role` | An ADMIN changes a role, or configuration grants ADMIN at sign-in (`details.source` is `configuration`). | the ADMIN, or none |
| `activate_user`, `deactivate_user` | An ADMIN changes a user's status. | the ADMIN |
| `register_client` | An OAuth client registers. | none |

- **Content.** Details hold identifiers, roles, statuses and short reasons: never tokens, codes, secrets or email addresses.
- **Reading.** `list_audit_logs` takes optional `user_id` (entries the user acted in or that were done to them), `action`, `from` and `to` (RFC 3339, inclusive), `limit` (1 to 200, default 50) and `cursor` (the `next_cursor` of the previous page). Invalid input fails with `invalid_argument`. Reading is not audited.
- **Atomicity.** Administrative changes, account creation and configured role grants are recorded in the same transaction as the change, so they cannot exist without their entry. This is stricter than the spec, which lists provisioning among the best-effort events: it was chosen because an unaudited account creation or privilege grant should fail closed, at the cost that a broken audit table also blocks a first sign-in and any sign-in that changes a role. All other authentication events (sign-in, renewal, refusals, client registration) are best effort: a failure to record is logged and does not block the user.
- **Append-only.** The application has no update or delete path, and the database rejects `UPDATE` on `audit_logs` with a trigger. A user with audit history cannot be deleted (the actor foreign key has no `ON DELETE` action). Deleting rows is left open for the retention purge a later slice will add.
- **Anonymous callers.** Unknown refresh tokens, forged or malformed bearer tokens and bad authorization requests are not audited and stay in the structured logs. Two events can still be triggered without a token: `register_client` (bounded by the client cap) and `login_failed` (needs a pending login attempt). Without rate limiting they are not bounded per caller, see the known gaps.
- **Retention.** Entries older than one year (ADR-0005) are never returned. Rows are not physically deleted until a worker can purge them.

## Known gaps in this slice

- **Cursor ordering race.** Pages are ordered by time and insertion sequence, and the sequence is assigned at insert, not at commit. A transaction that commits late can land behind a cursor already handed out, so a reader paging at that exact moment can miss that one entry. A later read still returns it.
- **A cursor is not bound to its filters**: reusing one with different filters is accepted.
- `limit: 0` is treated as "not given" and uses the default of 50.
- `request_refused` repeats on every call by a deactivated user holding a valid token.
- **Expired credentials are purged when new ones are written**, not on a schedule, because there is no worker yet.
- **No rate limiting** on `/register`, `/authorize` or `/token`, and the number of registered OAuth clients is capped at 1000 with no expiry, so a hostile caller can exhaust it. Both belong with the production-readiness stage.
- **A deactivated user's refresh token is consumed** when it is presented, so after reactivation they sign in again.
- Two ADMINs deactivating or demoting each other at the same moment could leave no active ADMIN; a configured ADMIN is restored at their next login.

## Tests

`go test ./...` needs Docker: a PostgreSQL container is started once and each test gets its own database. Tests are skipped, with a message, when Docker is unavailable.
