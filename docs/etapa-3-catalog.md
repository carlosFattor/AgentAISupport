# Etapa 3 (slice 2): Applications, Environments and encrypted Integrations

Spec: #7. An ADMIN registers Applications and their Environments, assigns them to Users and configures a Dynatrace Integration per environment. A USER sees only the Applications assigned to them. Connectors get credentials through the catalog service, never from the database directly.

## Configuration

`ENCRYPTION_KEY` is required: base64 or hex of at least 32 bytes (`openssl rand -base64 32`). The server refuses to start without it. Keep it fixed and out of the repository. If it changes, stored credentials cannot be decrypted: their status becomes `misconfigured` the next time they are tested, and an ADMIN must enter them again. Rotating the key is out of scope for now; every stored credential records a key version so rotation can be added.

## ADMIN workflow

1. `create_application` (optionally with environments such as `prod`, `staging`), `add_environment`, `update_application`, `update_environment`.
2. `assign_application` and `unassign_application` give or remove a user's access. Both are idempotent and only active users can be assigned.
3. `set_integration` with the environment, platform (`dynatrace` or `grafana`), the URL and a read-only token (see the [Dynatrace](./etapa-3-dynatrace-connector.md) and [Grafana](./etapa-3-grafana-connector.md) connector docs to create one). The URL is the Grail environment URL for Dynatrace and the Grafana address for Grafana. The URL is validated; nothing is sent to the platform yet and the integration is `unverified`. Calling it again for the same environment replaces the credentials and resets the status.
4. `test_integration` runs a minimal query through the connector and records `active` (with the verification time), `misconfigured` (401, 403, 404, or credentials that cannot be decrypted) or `unreachable` (network, 5xx, timeout), with a short explanation. A failed test never changes the stored credentials, and a result is discarded (the test is still audited, marked `discarded`) if the credentials were replaced while the test ran. If the key was changed, the status stays as it was until the next test, which marks it `misconfigured` and logs the mismatch.
5. `remove_integration` removes it; a new one can be set afterwards. `list_applications` shows everything, including URLs, statuses and assignees.

A USER calls `list_my_applications` to see their applications, environments and, per environment, the platforms configured and their status. They never see URLs, ids of integrations or messages.

## How the token is protected

- Sealed with AES-256-GCM, a random nonce per value and the environment and platform as additional authenticated data, so a sealed value cannot be moved to another row. The AES key is derived from `ENCRYPTION_KEY`.
- Write-only: no tool, log line, error or audit entry carries it. Audit entries for integrations record the host of the URL, never the URL path or the token.
- Only `ResolveCredentials` decrypts it. It is an internal operation, not an MCP tool, for the investigation worker: it requires an active ADMIN or a user assigned to the application, refuses integrations that are not `active` (so an investigation runs in degraded mode, ADR-0004) and returns the integration id so reports record which integration was used.

## Data

`applications`, `environments`, `application_users` and `integrations` (migration `0004_catalog.sql`). An integration has a `credentials_version` that changes on every replacement, and removal is a soft state (`removed_at`). Names are unique ignoring case: applications globally, environments within their application. There is no tool to remove applications or environments yet.

## Audit

`create_application`, `update_application`, `create_environment`, `update_environment`, `assign_application`, `unassign_application`, `create_integration`, `replace_integration`, `remove_integration` and `test_integration`, recorded in the same transaction as the change.

## Tests

`go test ./internal/server ./internal/secrets` (the server tests need Docker for PostgreSQL). They drive the MCP tools through the running server with two or more users and a fake Dynatrace tenant.
