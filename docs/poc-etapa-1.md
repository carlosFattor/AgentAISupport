# Etapa 1 POC: OpenBot + remote MCP + per-user Google OIDC

Spec: #2 (parent: #1). This is the mandatory gate from the roadmap: Etapa 2 does not start until the manual acceptance below passes.

The service in `cmd/server` is a minimal remote MCP server with one tool, `whoami`. It is its own OAuth authorization server toward OpenBot (Authorization Code + PKCE, dynamic client registration) and an OIDC client toward Google. Users and tokens live **in memory**: a restart logs everyone out. PostgreSQL arrives in Etapa 2.

## Run

| Variable | Required | Meaning |
| --- | --- | --- |
| `BASE_URL` | yes | Public URL, e.g. `https://agent-poc.example.com`. HTTPS unless loopback. |
| `GOOGLE_CLIENT_ID` / `GOOGLE_CLIENT_SECRET` | yes | OAuth client of type "Web application" in Google Cloud. |
| `GOOGLE_ISSUER` | no | Defaults to `https://accounts.google.com`. |
| `ADMIN_SUBJECTS` | no | Comma-separated Google `sub` values that get ADMIN. Everyone else is USER. |
| `SIGNING_KEY` | no | Access-token signing secret. Random per start when empty. |
| `LISTEN_ADDR` | no | Defaults to `:8080`. |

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

- [ ] OpenBot connects to `BASE_URL/mcp` over HTTPS.
- [ ] `whoami` is discovered and runs.
- [ ] Two different people sign in with their own Google accounts and `whoami` returns each one's own identity.
- [ ] Neither can act with the other's identity or tokens, including on a shared OpenBot installation.
- [ ] An expired access token is rejected and OpenBot refreshes without a new login.
- [ ] Review of the OpenBot PolyForm Noncommercial license against the intended internal use.

## POC report (fill in after the manual run)

- OpenBot version and how its MCP/OAuth configuration is stored and shared between users:
- Limitations found:
- License conclusion:
- **Gate decision (go / no-go):**
