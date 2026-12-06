# Etapa 1 POC: OpenBot + remote MCP + per-user Google OIDC

Spec: #2 (parent: #1). This is the mandatory gate from the roadmap: Etapa 2 does not start until the manual acceptance below passes.

The service in `cmd/server` is a minimal remote MCP server with one tool, `whoami`. It is its own OAuth authorization server toward OpenBot (Authorization Code + PKCE, dynamic client registration) and an OIDC client toward Google. This document describes the Etapa 1 POC, whose users and tokens lived in memory; Etapa 2 moved them to PostgreSQL, see [etapa-2-identity.md](./etapa-2-identity.md) for how to run and configure the current server.

## Run

| Variable | Required | Meaning |
| --- | --- | --- |
| `BASE_URL` | yes | Public URL, e.g. `https://agent-poc.example.com`. HTTPS unless loopback. |
| `GOOGLE_CLIENT_ID` / `GOOGLE_CLIENT_SECRET` | yes | OAuth client of type "Web application" in Google Cloud. |
| `GOOGLE_ISSUER` | no | Defaults to `https://accounts.google.com`. |
| `ADMIN_SUBJECTS` | no | Comma-separated Google `sub` values that get ADMIN. Everyone else is USER. |
| `SIGNING_KEY` | no | Access-token signing secret. Random per start when empty. |
| `LISTEN_ADDR` | no | Defaults to `:8080`. |
| `ACCESS_TOKEN_TTL` | no | Access-token lifetime as a Go duration, default `1h`. Use e.g. `60s` to watch OpenBot renew its token. |

TLS is terminated in front of the process (reverse proxy or platform ingress). Register `BASE_URL/oauth/google/callback` as an authorized redirect URI of the Google OAuth client.

Copy `.env.example` to `.env` (git-ignored), fill it in, then:

```
set -a; source .env; set +a; go run ./cmd/server
```

The OpenBot MCP server URL is `BASE_URL/mcp`. OpenBot discovers the authorization server from the `WWW-Authenticate` challenge and the `/.well-known/oauth-protected-resource` and `/.well-known/oauth-authorization-server` documents.

## Adding a user

There is no manual step: any Google account that signs in is provisioned as USER, keyed by Google subject (not email). To make someone ADMIN, add their Google `sub` to `ADMIN_SUBJECTS` and restart; the `sub` is logged on every login (`msg="user signed in" ... google_sub=...`), so the person can sign in once and you read it from the logs. To cut a user off, deactivate them (`Server.DeactivateUser`; no admin endpoint exists in the POC).

## Automated coverage

`go test ./...` exercises the seam OpenBot uses (MCP over Streamable HTTP plus the OAuth endpoints) against a fake Google: the full PKCE flow, two-user isolation, expired/forged/wrong-audience tokens, refresh rotation and reuse, deactivation, provisioning rules and secret-free logs.

## Running OpenBot in Docker (findings from the OpenBot source, unverified end to end)

- OpenBot only accepts OAuth endpoints over HTTPS or `http://` on loopback. Inside a bridge-network container `localhost` is the container, and `host.docker.internal` or a LAN IP is refused. For a localhost test use `docker run --network host ...` (Linux), or use a public HTTPS tunnel for `BASE_URL`.
- The container has no screen and publishes no port; sign-in needs a browser, so the desktop app on the same machine is the simplest route for the first test.
- OpenBot uses a loopback redirect URI with an ephemeral port. The server matches loopback redirects ignoring port and loopback host name (RFC 8252 section 7.3).

## Manual acceptance (requires the real OpenBot and two real people)

- [ ] OpenBot connects to `BASE_URL/mcp` over HTTPS. *(Skipped by the owner's decision on 2026-12-05; only validated on `http://localhost:8080`. To be exercised when the platform is first deployed.)*
- [x] `whoami` is discovered and runs. *(2026-12-05, OpenBot desktop v0.85.0 on Linux, one user.)*
- [x] Two different people sign in with their own Google accounts and `whoami` returns each one's own identity. *(2026-12-05, localhost: two users signed in via Google, dynamic client registration and PKCE, and each got their own identity.)*
- [x] Neither can act with the other's identity or tokens, including on a shared OpenBot installation. *(2026-12-05: after switching accounts on the same OpenBot installation, `whoami` returned the second user's own identity and a different platform id, with no trace of the first. Token-level isolation is also covered by automated tests.)*
- [x] An expired access token is rejected and OpenBot refreshes without a new login. *(2026-12-05, localhost with `ACCESS_TOKEN_TTL=60s`: after the access token expired, OpenBot renewed it and `whoami` kept working.)*
- [x] Review of the OpenBot PolyForm Noncommercial license against the intended use. *(Owner's decision, 2026-12-05: the project is personal development and will not be commercialized, so the noncommercial license is accepted. Revisit if that ever changes.)*

## POC report (fill in after the manual run)

Partial, from the local run on 2026-12-05:

- OpenBot desktop v0.85.0 (AppImage) discovered the OAuth server from the 401 challenge, registered itself dynamically and completed Authorization Code + PKCE with a loopback redirect. The server had to accept loopback redirects ignoring the port (RFC 8252 section 7.3).
- OpenBot only accepts OAuth endpoints over HTTPS or loopback HTTP, so Docker with the default bridge network cannot reach `localhost` on the host; `--network host` fails on a desktop host that already has display `:0`.

- OpenBot version and how its MCP/OAuth configuration is stored and shared between users: v0.85.0 desktop. The MCP server is added per OpenBot installation (Settings, custom MCP, HTTP transport) and each sign-in belongs to the account that signed in; switching accounts on the same installation gave the new user's own identity.
- Limitations found: HTTPS not exercised (see checklist); the OpenBot Docker image cannot reach a host `localhost` server without `--network host`, which fails on a desktop host with display `:0`; users and tokens are in memory, so a restart logs everyone out; no admin endpoint to deactivate a user.
- License conclusion: personal, non-commercial use; accepted by the owner (see the checklist).
- **Gate decision (go / no-go):** **GO** for Etapa 2 (2026-12-05). Per-user Google sign-in, OpenBot MCP discovery and OAuth, two-user isolation and token renewal all worked end to end locally. The HTTPS check was knowingly deferred.
