# Project status

AI Observability Agent V1, as of 2026-12-10. Roadmap: [ai-observability-agent-roadmap-v1.md](./ai-observability-agent-roadmap-v1.md). Specs: #1 (V1), #2 (Etapa 1), #3, #4 and #5 (Etapa 2), #6, #7, #8 and #9 (Etapa 3), #10 (Etapa 4).

## Roadmap progress

```mermaid
flowchart LR
    E1["Etapa 1<br/>POC OpenBot + MCP + Google auth<br/>DONE, GO decision"]:::done
    E2["Etapa 2<br/>Backend foundation<br/>DONE, 3 slices"]:::done
    E3["Etapa 3<br/>Dynatrace and Grafana connectors<br/>DONE: Grafana connector and Integration added"]:::done
    E4["Etapa 4<br/>Investigation agent with Eino<br/>DONE: workflow and Report, not on MCP yet"]:::done
    E5["Etapa 5<br/>Full OpenBot integration<br/>NOT STARTED"]:::todo
    E6["Etapa 6<br/>Production readiness<br/>NOT STARTED"]:::todo

    E1 --> E2 --> E3 --> E4 --> E5 --> E6

    classDef done fill:#d4edda,stroke:#2e7d32,color:#000
    classDef partial fill:#fff3cd,stroke:#b8860b,color:#000
    classDef todo fill:#f5f5f5,stroke:#9e9e9e,color:#000
```

| Stage | What exists | Open points |
| --- | --- | --- |
| 1. POC | Remote MCP over Streamable HTTP, OAuth for OpenBot, Google sign-in, two-user isolation, token renewal, all validated with the real OpenBot desktop app | HTTPS not exercised (only `localhost`); PolyForm license accepted for personal use |
| 2. Foundation | PostgreSQL identity and tokens, RBAC (ADMIN and USER) with admin tools, append-only audit log with a read tool, generic job queue and worker | No job handler yet; no rate limiting; see the known gaps in the Etapa 2 docs |
| 3. Connectors | Dynatrace connector (DQL, read-only token, Evidence), Applications and Environments with user assignment, Dynatrace Integrations with encrypted tokens and a tested status, management zone scope, `get_application_health` with fixed rules, all verified against the Dynatrace trial tenant. Grafana connector (PromQL and LogQL through the data source proxy, service account token) and Grafana Integrations, verified against the local stack in `dev/grafana` | Grafana in application health and Grafana traces (Tempo); services and dependency mapping; problems raised only on a workload are not matched; no rate limit across health requests; no tool to remove Applications or Environments; no encryption key rotation |
| 4. Investigation agent | `internal/investigation`: an Eino workflow run by the worker. It reads Dynatrace and Grafana in parallel, derives Findings with fixed rules, asks the configured LLM for Hypotheses and Recommendations and stores a Report where each conclusion cites stored Evidence. Degraded mode, retries, token budget, timeout with partial results and immutability are tested against real PostgreSQL | Not exposed over MCP (Etapa 5), so the concurrency limits and rate limit are not enforced; Grafana is selected by Application name; the OpenAI analyst has only run against a fake endpoint. See [Etapa 4](./etapa-4-investigation.md) |
| 5 and 6 | Nothing yet | The OpenBot tools for Investigations, and a deployment target |

## What the running system looks like today

```mermaid
flowchart TD
    User(["User"]) --> OpenBot["OpenBot desktop app"]
    OpenBot -->|"MCP over Streamable HTTP, bearer token"| MCP
    OpenBot -->|"OAuth: discovery, register, authorize, token"| OAuth
    OpenBot -.->|"browser sign-in"| Google[("Google OIDC")]
    OAuth -->|"authorization code and ID token"| Google

    subgraph Server["Go server: cmd/server, Gin router"]
        direction TB
        Ops["/healthz and /readyz"]
        OAuth["OAuth endpoints<br/>PKCE, dynamic client registration,<br/>rotating refresh tokens"]
        MCP["MCP endpoint /mcp<br/>whoami, list_my_applications,<br/>get_application_health for everyone<br/>user, audit and catalog tools for ADMIN only"]
        Identity["identity service<br/>users, roles, active status"]
        Audit["audit service<br/>append-only log, one year visibility"]
        Catalog["catalog service<br/>applications, environments, assignments,<br/>integrations (token sealed with AES-GCM)"]
        Health["health service<br/>signals and fixed rules"]
        Conn["Dynatrace connector<br/>DQL, retry, Evidence"]
        Queue["job queue<br/>enqueue, claim, lease, retry"]
        Worker["worker<br/>idle: no handler registered yet"]:::idle

        OAuth --> Identity
        MCP --> Identity
        MCP --> Audit
        OAuth --> Audit
        Identity --> Audit
        MCP --> Catalog
        MCP --> Health
        Catalog --> Audit
        Catalog --> Conn
        Health --> Catalog
        Health --> Conn
        Worker --> Queue
    end

    Conn -->|"DQL over HTTPS, read-only platform token"| Dynatrace[("Dynatrace Grail")]
    Catalog --> DB
    Identity --> DB
    Audit --> DB
    OAuth --> DB
    Queue --> DB
    DB[("PostgreSQL<br/>users, user_identities, user_roles,<br/>oauth_clients, oauth_authorizations,<br/>oauth_tokens, audit_logs, jobs,<br/>applications, environments,<br/>application_users, integrations")]

    Future["Grafana connector, investigation tools and agent<br/>Etapas 3 to 5"]:::todo -.->|"will register a handler and enqueue jobs"| Queue

    classDef idle fill:#fff3cd,stroke:#b8860b,color:#000
    classDef todo fill:#f5f5f5,stroke:#9e9e9e,color:#000,stroke-dasharray: 4 3
```

## Sign-in and a tool call

```mermaid
sequenceDiagram
    autonumber
    participant B as OpenBot
    participant S as Server
    participant G as Google
    participant D as PostgreSQL

    B->>S: POST /mcp without a token
    S-->>B: 401 with the OAuth metadata location
    B->>S: GET /.well-known/*, POST /register
    S->>D: store the OAuth client
    B->>S: GET /authorize with PKCE
    S->>D: store the pending login, hashed
    S-->>B: redirect to Google
    B->>G: user signs in
    G-->>S: callback with a code
    S->>G: exchange the code, verify the ID token
    S->>D: create or refresh the user and role, audit entries
    S-->>B: redirect with a platform authorization code
    B->>S: POST /token with the PKCE verifier
    S->>D: consume the code, store the hashed refresh token
    S-->>B: access token, 1 hour, and refresh token
    B->>S: POST /mcp with the access token
    S->>D: read the user, role and active flag
    S-->>B: tool result
    Note over B,S: When the access token expires, OpenBot sends the refresh token.<br/>It is consumed and replaced, so a replay is rejected.
```

## Asking for the health of an application

```mermaid
sequenceDiagram
    autonumber
    participant B as OpenBot
    participant S as Server
    participant D as PostgreSQL
    participant T as Dynatrace

    B->>S: get_application_health(application, environment, window)
    S->>D: read the user, check the assignment, find the environment
    S->>D: read the active integration and its scope, unseal the token
    S->>T: services of the management zone
    par open problems
        S->>T: open Davis problems
    and requests
        S->>T: failure rate, latency, failed spans
    and logs
        S->>T: error logs of the workloads that served the scope
    end
    S->>S: apply the rules, worst signal wins, unknown without data
    S-->>B: status, driving signal, per-signal data and Evidence
    Note over S,T: A signal that fails is marked unavailable and the rest are returned.<br/>The token is never in the answer, the logs or the audit log.
```

## How a job will move

The queue and worker exist and are tested; nothing enqueues jobs until investigations exist.

```mermaid
stateDiagram-v2
    [*] --> pending: enqueue
    pending --> running: claimed, lease 10 min
    running --> completed: handler succeeds
    running --> pending: transient failure, retry after 10 s then 30 s
    running --> failed: permanent failure or third failed attempt
    running --> running: lease expired, taken over as a new attempt
    running --> failed: lease expired on the last attempt
    completed --> [*]
    failed --> [*]
```

## Code and branches

| Area | Package | Docs |
| --- | --- | --- |
| HTTP, OAuth, MCP tools | `internal/server` | [Etapa 2 identity](./etapa-2-identity.md) |
| Users and roles (RBAC rules) | `internal/identity` | same |
| Audit log | `internal/audit` | same |
| Job queue and worker | `internal/queue` | [Etapa 2 job queue](./etapa-2-job-queue.md) |
| Applications, environments, assignments, integrations | `internal/catalog`, `internal/secrets` | [Etapa 3 catalog](./etapa-3-catalog.md) |
| Dynatrace connector | `internal/connector` | [Etapa 3 Dynatrace connector](./etapa-3-dynatrace-connector.md) |
| Application health | `internal/health`, `internal/dql` | [Etapa 3 health](./etapa-3-health.md) |
| Investigations | `internal/investigation` | [Etapa 4](./etapa-4-investigation.md) |
| PostgreSQL access and migrations | `internal/store` | database diagram in the identity doc |
| Test helpers | `internal/testkit` | |
| POC report | | [POC Etapa 1](./poc-etapa-1.md) |

The work is on branches stacked on each other. The two Etapa 3 branches are local only, not pushed yet:

```mermaid
gitGraph
    commit id: "docs and skills (origin/main)"
    branch feat/etapa-1-poc
    commit id: "POC and report"
    branch feat/etapa-2-identity-rbac
    commit id: "PostgreSQL, tokens, RBAC"
    branch feat/etapa-2-audit-log
    commit id: "audit log"
    branch feat/etapa-2-job-queue
    commit id: "job queue and worker"
    commit id: "Dynatrace connector (#6)"
    branch feat/etapa-3-catalog-integrations
    commit id: "catalog and integrations (#7)"
    branch feat/etapa-3-application-health
    commit id: "scope and application health (#8)"
```

## Next step

Etapa 5, the OpenBot integration: MCP tools `start_investigation`, `get_investigation_status`, `get_investigation_report` and `list_investigations` over the Investigation service, with the per-user concurrency limit, the global queue cap and the start rate limit. Before that, run the OpenAI analyst against the real API and confirm access to the company's real Grafana, its data sources and the labels that identify an Application there.
