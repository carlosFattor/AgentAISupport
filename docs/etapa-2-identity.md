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

## Roles and tools

Everyone who signs in with Google is a USER, except the subjects in `ADMIN_SUBJECTS`, who are ADMIN at every login. The role and the active flag are read from the database on every request.

| Tool | Who | What |
| --- | --- | --- |
| `whoami` | everyone | Your identity and role. |
| `list_users` | ADMIN | All users with role and status. |
| `set_user_role` | ADMIN | Promote or demote another user (`ADMIN` or `USER`). |
| `set_user_active` | ADMIN | Activate or deactivate another user; deactivation applies at once. |

USERs do not see the admin tools in the tool list, and calling them by name fails with code `forbidden`. Failed tool calls return JSON with a machine-readable `code` (`forbidden`, `not_found`, `invalid_argument`, `conflict`, `access_denied`) and a `message`. An ADMIN cannot change their own role or status. A configured ADMIN who is demoted through a tool becomes ADMIN again at the next login, by design.

## Known gaps in this slice

- **No audit log yet.** CONTEXT.md and ADR-0005 call for an Audit Log (logins, token refresh, role changes; one year retention). It is deliberately deferred to a later slice of Etapa 2, so these events only appear in the structured logs for now.
- **Expired credentials are purged when new ones are written**, not on a schedule, because there is no worker yet.
- **No rate limiting** on `/register`, `/authorize` or `/token`, and the number of registered OAuth clients is capped at 1000 with no expiry, so a hostile caller can exhaust it. Both belong with the production-readiness stage.
- **A deactivated user's refresh token is consumed** when it is presented, so after reactivation they sign in again.
- Two ADMINs deactivating or demoting each other at the same moment could leave no active ADMIN; a configured ADMIN is restored at their next login.

## Tests

`go test ./...` needs Docker: a PostgreSQL container is started once and each test gets its own database. Tests are skipped, with a message, when Docker is unavailable.
