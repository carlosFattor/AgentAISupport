# Research: Dynatrace for AI and the dtctl SDK

Date: 2026-12-07. Question: does <https://github.com/Dynatrace/dynatrace-for-ai> help with the Dynatrace connector (Etapa 3) and the investigation workflow (Etapa 4)?

Pinned versions that were reviewed:

- `Dynatrace/dynatrace-for-ai` at commit `7b281cfd442f43f9225cc8a58bdfacc561873d0a` (server.json version 11.0.0).
- `Dynatrace/dtctl` at commit `58a588332baf18fa421a2431f45c366751bf6475`, which requires `github.com/Dynatrace/dtctl/sdk` v0.49.0.

Both are Apache-2.0.

## What was and was not reviewed

Reviewed: the README, `llms.txt`, `server.json`, `mcp.json`, the `dt-investigate-error` prompt, the heading structure of the `dt-dql-essentials` and `dt-obs-problems` skills, and the dtctl SDK (`sdk/README.md`, `sdk/go.mod`, and the public API of `sdk/api/query`).

Not reviewed: the full text of each skill, the list of tools exposed by the hosted MCP server, the `httpclient`, `auth` and `inventory` packages beyond their README descriptions, and anything Grafana related.

## What the repository is

A collection of Agent Skills (portable Markdown knowledge packages), reusable prompts, and pointers to two execution tools. It is not a library. Skill content is maintained inside Dynatrace and published periodically; pull requests that change skills are not accepted.

## What can help

### 1. The dtctl Go SDK (most useful)

`github.com/Dynatrace/dtctl/sdk` is a separate Go module with typed clients for Dynatrace REST APIs and shared infrastructure.

| Package | Why it matters here |
| --- | --- |
| `api/query` | Executes DQL, handles asynchronous queries by polling, cancels, and validates a query without running it (`Verify`). A request can bound the result and the cost: `maxResultRecords`, `maxResultBytes`, `defaultScanLimitGbytes`, `defaultSamplingRatio`, default timeframe. |
| `api/query` response metadata | Returns the executed query, scanned records and bytes, `sampled`, `approximations` and notifications. This feeds the Evidence fields "query", "sampling rate" and the report's data-quality flags directly. |
| `httpclient` | Retry, rate limiting, typed errors and pagination helpers: the Connector responsibilities in the glossary (timeouts, retry once, flag 401 and 403). |
| `urls`, `auth` | Validation of the environment URL and detection of the token type. |
| `inventory` | Discovers which capabilities and data exist in an environment, through a caller-supplied query runner. |

Caveats:

- The SDK is v0 with no stability promise, and it is versioned in lockstep with the CLI.
- Its `go.mod` requires Go 1.26.11 (this project uses 1.27) and lists dependencies such as a keyring and D-Bus bindings; only the packages we import are compiled.
- It also contains write APIs (workflows, settings, IAM). V1 is read-only, so import only `api/query`, `httpclient` and `urls`, and rely on a read-only token scope as the real boundary.

### 2. Skills as reference for the DQL catalog and the prompts

Most relevant: `dt-dql-essentials` (syntax pitfalls, `samplingRatio`, time alignment, entity and Smartscape patterns), `dt-obs-problems` (root-cause patterns, evidence rules), `dt-obs-logs`, `dt-obs-tracing`, `dt-obs-services` (RED metrics), `dt-obs-hosts`, `dt-obs-kubernetes`.

Use them as input when writing our own query catalog ("Catálogo e normalização", Etapa 3) and prompt fragments (Etapa 4). The DQL skill alone is about 39 KB; with a 50,000-token budget per investigation only extracts fit, so they must be curated, not pasted whole.

### 3. Prompts as a blueprint for the investigation flow

`dt-investigate-error`, `dt-troubleshoot-problem`, `dt-incident-response`, `dt-performance-regression`. The flow "Davis problem, then logs, then traces, scoped to the problem's timeframe and entities, top three errors, then root cause and remediation" matches the Investigation workflow in the glossary and the principle "rules detect, the LLM explains".

### 4. The hosted Dynatrace MCP server (optional, later)

Endpoint pattern: `https://<environment-id>.apps.dynatrace.com/platform-reserved/mcp-gateway/v0.1/servers/dynatrace-mcp/mcp`, Streamable HTTP, `Authorization: Bearer <platform token>` with MCP gateway scopes. The backend could call it as an MCP client. The prompts mention a `root_cause_agent` tool that exposes Davis root-cause analysis (the tool list was not verified).

Recommendation: do not make it the main path. Its tools are shaped for LLMs, and Evidence needs the exact query, window and sampling of every data point, which direct DQL through the SDK provides. It could be added later as an extra source for Davis's own root-cause result.

## What does not help

Instrumentation skills (OneAgent, mobile, GenAI setup), security skills, dashboards and notebooks, platform costs, migration, and the Claude, Cursor, Antigravity and Devin plugins.

## Cautions

- Pin the commit of anything copied and keep the Apache-2.0 notice and attribution.
- Skills are written for coding agents that have tools. Adapt them; do not feed them to the investigation LLM unchanged.
- The skills and the DQL API target Dynatrace with Grail (third generation, `*.apps.dynatrace.com`). A Managed or classic tenant needs a different approach.
- Log lines, trace attributes and problem text returned by Dynatrace are untrusted input to the LLM and can carry prompt injection. This is not in the repository; it is a design consequence of using it.
- Grafana has no counterpart here and needs its own research.

## Recommendation

1. Use `sdk/api/query` as the base of the Dynatrace connector. Validate with a small spike: a Go program that authenticates with a read-only platform token and runs one DQL query against a test tenant, to confirm scopes, result shape and the sampling metadata.
2. Adapt a curated subset of the skills (DQL essentials, services, tracing, logs, problems) into the query catalog and prompt fragments, with the commit pinned.
3. Leave the hosted MCP server and `root_cause_agent` for a later phase.

## Decisions and inputs needed

- Is the tenant Grail-based (third generation)?
- Can a read-only platform token be created for a test tenant, and which scopes does the query API need? The Dynatrace MCP server documentation lists the scopes for the MCP gateway; the scopes for direct DQL still have to be confirmed (the spike is in [etapa-3-dynatrace-connector.md](./etapa-3-dynatrace-connector.md)).
- How the Dynatrace credential is stored in the Integration entity (encrypted, entered by an ADMIN): the token and the environment URL.
