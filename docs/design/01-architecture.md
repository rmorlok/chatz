# 1. Architecture and authentication

[Design index](../../README.md#design) · [Conversation model](02-conversations.md) · [Agent execution](03-agent-execution.md)

**Proposed design.** Chatz is a private demo. An invited user signs in, starts a conversation, leaves while an answer streams, connects a service in the hosted AuthProxy Marketplace, and returns to the conversation. The model receives no information about the connection.

## What ships first

| Area | First working demo | Subsequent work the design accommodates |
| --- | --- | --- |
| Access | CLI invitations, one configured OIDC issuer, private accounts, logout and revocation | Additional identity configurations if needed |
| Conversations | New, list, resume, automatic titles, rename, archive, restore from archive and delete. Sidebar shows working, waiting and unread completion states | Edit and regenerate with branch navigation, file attachments |
| Responses | Markdown and code, Stop, follow-up instructions at step boundaries, saved answers and best-effort live resume across tabs and devices | Schema-driven forms and agent-composed layouts, durable approvals |
| Execution | One Go assistant, one Temporal workflow per conversation, a real streaming model and a deterministic development substitute | Agent continuations, timers and recurring tasks in the originating conversation |
| Plugins | A direct, signed launch into the hosted Marketplace. Users can establish and manage real connections | Replace the launch surface with a widget when available |
| Operations | Local Compose, diagnostics, CI, published image and Helm chart | Deployment automation requires a separate decision |

**Deferred until after the demo** — connecting the agent to AuthProxy tools, routing model authentication through AuthProxy, and user-supplied model credentials. None of those paths have permissions, endpoints or implementation steps in this design.

### Build order and exit criteria

1. **Access and storage.** Bootstrap a clean development environment, run migrations and demonstrate an invited OIDC login. Prove a second account cannot access the first account's chat.
2. **End-to-end chat.** Run the API and worker separately with the scripted model. Reconnect to an active answer after a tab switch. Verify that a Redis restart or worker failure can interrupt the preview without losing saved messages. Exercise the [documented retry rules](03-agent-execution.md#recovery-and-retries).
3. **Live demo.** Enable the fixed model, verify Stop, steering and history, then exercise the signed Marketplace launch. Compare the agent's available capabilities before and after connecting a service. They must be identical.
4. **Distribution.** Validate the local and EKS profiles and publish artifacts. Installation into the shared cluster remains an operator action.

## Runtime and ownership

```mermaid
flowchart TB
    Browser["Browser · React and assistant-ui"]
    IdP["Configured OIDC provider"]
    Marketplace["Dedicated AuthProxy Marketplace"]
    Providers["Third-party services"]
    subgraph Chatz["Chatz release"]
        API["Go API and static UI"]
        Worker["Go worker and command relay"]
        Temporal["Temporal service"]
        PG[("PostgreSQL")]
        Redis[("Redis drafts and streams")]
    end
    Objects[("Private S3-compatible bucket")]
    Model["OpenAI Responses API"]
    Browser -->|HTTPS and SSE| API
    Browser -->|Login| IdP
    API -->|Discovery and code exchange| IdP
    Browser -->|Signed redirect from API| Marketplace
    Marketplace -->|Connection setup| Providers
    API -->|Commands and reads| PG
    Worker -->|Turn status and saved messages| PG
    Worker -->|Wake workflow and poll tasks| Temporal
    Temporal -->|Separate databases| PG
    Worker -->|Update draft and stream text| Redis
    API -->|Read draft and follow stream| Redis
    Worker --> Objects
    API --> Objects
    Worker -->|Fantasy| Model
```

One Go module builds one binary and one container. Each role receives only the configuration and secrets it uses. The following are planned commands.

| Command | Responsibility |
| --- | --- |
| `chatz serve api` | Serve the Vite build embedded in Go, terminate browser sessions, authorize every operation, accept commands, stream events and sign Marketplace launches |
| `chatz serve worker` | Run Temporal workflows and activities, deliver accepted commands to Temporal and perform cleanup. The command relay recovers undelivered commands on restart. Model activities stream directly to Redis |
| `chatz serve all` | Run both roles locally with coordinated startup and graceful shutdown |
| `chatz migrate` | Apply embedded migrations explicitly using a separate schema owner |
| `chatz users invite <email>`, `chatz users list`, `chatz users revoke <user-id>` | Administer access using an operator-only database role. Support invalidating an unused invite by its ID |

The browser uses a single Chatz origin. React, TypeScript and Vite serve a client-rendered app. Use assistant-ui for chat components with a Chatz adapter that consumes [AG-UI events](https://docs.ag-ui.com/spec/1.0/events/activity). A custom attach endpoint follows [the durable thread pattern](https://www.assistant-ui.com/docs/runtimes/ag-ui/durable-threads). Keep browser delivery independent of workflow lifetime. A tab switch only detaches that viewer.

PostgreSQL holds the user-visible record, including queued inputs, accepted commands, turn status, saved messages and deletion jobs. Future approvals also belong there. Temporal schedules work within the conversation. The workflow or activity manages model retries and backoff. Redis holds a short-lived draft and a bounded stream for live viewers. A draft can expire, disappear or be replaced when a worker repeats work. Store large objects under private opaque keys in a separate S3-compatible bucket. Normal text chat requires no blob write.

### From Send to the first answer

1. The API authenticates the session, checks ownership and commits a pending message and command together. It returns the stable IDs after commit. A retry with the same client request ID returns the same receipt.
2. A worker relay uses `SignalWithStart` on `conversation/<conversation_id>`, for example `conversation/cnv_7Ks9mPqR2xvN3bXY`. The workflow processes commands in order through activities. One running or stopping turn occupies the conversation across all branches. Different conversations may progress concurrently.
3. The activity loads the branch history and calls Fantasy. It accumulates the answer in memory, updates an expiring Redis draft and publishes text to a bounded Redis Stream. The API forwards updates to authorized viewers over SSE. This loop makes no PostgreSQL calls.
4. At a user-visible boundary the worker rechecks access, the active turn and the branch head. It saves the finished assistant message in PostgreSQL. On Stop, save the available partial text if possible, otherwise record only the stopped outcome.
5. On reconnect the API loads saved history and turn status, then adds a matching live draft if available. If the draft or cursor is missing, refresh the view. Reconnecting never resubmits the prompt. See [stream recovery](02-conversations.md#stream-and-recovery-protocol) and the [workflow loop](03-agent-execution.md#workflow-loop).

## Identity and access

Chatz authenticates the human. AuthProxy manages third-party grants. The model provider authenticates the worker with an application credential. Keep all three identities separate.

### Invitations and browser login

Use [go-oidc](https://pkg.go.dev/github.com/coreos/go-oidc/v3/oidc) with `golang.org/x/oauth2`, authorization code flow, S256 PKCE and `openid profile email`. Each environment pins one issuer and an exact callback. Google and Okta are deployment choices. Never accept an issuer, client ID or arbitrary post-login destination from browser input.

```mermaid
sequenceDiagram
    actor User
    participant UI as Browser
    participant API as Chatz API
    participant DB as PostgreSQL
    participant OP as OIDC provider
    User->>UI: Open a single-use invitation
    UI->>API: Begin login with invite proof
    API->>DB: Store short-lived login transaction
    API-->>UI: Redirect with state, nonce and PKCE challenge
    UI->>OP: Sign in and consent
    OP-->>UI: Redirect with code and state
    UI->>API: GET /auth/callback
    API->>DB: Consume browser-bound login transaction
    API->>OP: Exchange code and verify via discovered keys
    API->>DB: Bind invited identity and create session atomically
    API-->>UI: Set opaque cookie and redirect to clean URL
```

- The CLI prints a high-entropy, expiring invitation link once for the operator to deliver privately. Store only a digest. Put the secret in the URL fragment, remove it immediately with `history.replaceState` and submit it in a same-origin POST. Visiting the page neither redeems the invitation nor creates a user. No email delivery service is required.
- Bind single-use state, nonce, PKCE verifier, invitation reference and a validated relative return path to a short-lived browser transaction. Check state and browser binding before exchanging the code. Verify the signature, exact issuer, audience, expiry and nonce. If claims require UserInfo, check `sub` equality and reject conflicting claims. Discard provider tokens after authentication.
- First sign-in requires a live invitation and a matching provider-verified email. Trim surrounding whitespace and lowercase the domain for comparison. Keep the local part intact, including dots and plus tags. Missing or false `email_verified` fails closed. Lock and consume the invite, bind a unique `(issuer, subject)` to an internal user and establish a new session in one database transaction. Concurrent callbacks cannot redeem twice.
- Subsequent logins use that identity pair. A changed email never moves chats or grants a second subject access. An unknown identity gets no session even if the provider accepted its login.
- Store a digest of a random session token. Use a host-only `Secure`, `HttpOnly`, `SameSite=Lax` cookie at `/` with idle and absolute expiry. Replace it on login. Require an origin check and CSRF protection on mutating browser requests. State protects the OIDC callback. Do not put provider credentials in browser storage.
- Public routes are limited to the sign-in/invitation shell and its assets, login initiation and callback. Health probes are internal. Guard chat pages, API reads, subscriptions, blobs, inspector and Plugins. Derive the owner from the session and return a generic missing-resource response for other users' IDs.
- Logout invalidates this application session and ends its streams. Work continues in the account. Operator revocation disables the user and all sessions, blocks new dispatch and writes, and suspends outstanding work across conversations. Authorize each attachment and recheck access on periodic heartbeats independent of token delivery. Close streams on invalidation or a failed check. A disabled account cannot use an old invite to regain access. Suspension and deletion are separate operations.

Invitations are the only application spending control in the demo. The operator manages provider-side budget settings. There are no per-user token quotas, billing subsystem or cost-based concurrency limits. Bounded retries, request-size limits and timeouts protect reliability.

### Hosted Plugins launch

The **Plugins** button in the left navigation submits a CSRF-protected form POST to `/api/plugins/launch` in a new tab. A `303` takes the browser directly to the configured Marketplace root. Mint the token on that request so an idle page never contains an expired handoff.

1. Revalidate the user. Use the full Chatz user ID unchanged as the actor name, external ID and JWT subject. Preserve case. For example, `usr_K9mZ3pQ7bR5xV2nL` has its home in the shared catalog namespace `root.chatz` and exactly one writable child, `root.chatz.usr_K9mZ3pQ7bR5xV2nL`. AuthProxy assigns its own `act_` ID.
2. The API signs a short-lived, single-use [Marketplace handoff](https://docs.authproxy.net/integration/marketplace/) using the dedicated instance's trusted host signer. Use `aud: ["public"]`, `iat`, an expiry (proposed 60 seconds), fresh AuthProxy-format `jti` (`jti_`) and `nonce` (`non_`) values, `sub` and `namespace`. Include a [just-in-time Actor resource](https://docs.authproxy.net/integration/host-application/#provision-actors) whose external ID and namespace match the top-level claims. Follow the [claims builder](https://github.com/rmorlok/authproxy/blob/1131808d/internal/apauth/jwt/claims_builder.go) and validate against a real instance.
3. Grant `list` on parent connectors and `create, list, get, update, disconnect` on connections in that exact child, following the [host demo](https://github.com/rmorlok/authproxy/blob/1131808d/demos/shell/backend/main.go). No proxy, tool, admin, sibling or wildcard grant. Keep browser proxying disabled. The API's signer can grant powerful permissions, so isolate it from the worker and never mount AuthProxy's encryption key in Chatz.
4. Add `authToken` only to the trusted destination. Use HTTPS, `Cache-Control: no-store` and `Referrer-Policy: no-referrer`. Redact query strings and redirect headers in application, ingress and telemetry logs.
5. The Marketplace exchanges the token at `/api/v1/session/_initiate` and owns connector setup, OAuth callbacks and connection management. Chatz does not ingest connection secrets or infer that setup succeeded from navigation. The return URL in the handoff points to AuthProxy.

**Re-entry after expiry.** Set `hostApplication.initiateSessionUrl` to a separate `GET /auth/marketplace` handler. AuthProxy [redirects with the original destination](https://github.com/rmorlok/authproxy/blob/1131808d/internal/apauth/service/gin.go#L108-L113) in `returnToUrl`. Reauthenticate if necessary. Validate the exact configured origin and allowlisted Marketplace paths. Drop old tokens and reject unexpected query fields, nested redirects, credentials and fragments. Redirect back with a new signed token. For an expired mid-setup OAuth callback or unrecognized path, fail closed and offer to restart setup from Plugins. Keep callback codes out of logs and login return parameters.

**Session boundary.** A fresh signed launch [replaces a different actor's existing AuthProxy session](https://github.com/rmorlok/authproxy/blob/1131808d/internal/apauth/service/session.go#L173-L188). AuthProxy also has an independent browser session. Chatz logout alone cannot invalidate it. The instance exposes an [XSRF-protected termination route](https://github.com/rmorlok/authproxy/blob/1131808d/internal/routes/session.go#L109-L150). Coordinated logout requires a custom bridge supplied by that operator on the Marketplace origin. Always clear Chatz access. If the bridge is unavailable or fails, warn that Marketplace may remain signed in. Where immediate revocation across both sites is required, the external operator must gate protected Marketplace requests against the live Chatz session and matching actor. A short AuthProxy timeout alone leaves a window of access. Test account switching and revocation explicitly before using real connections.

## Implementation conventions

Follow the [AuthProxy dependency baseline](https://github.com/rmorlok/authproxy/blob/1131808d/go.mod) and its package boundaries. Chatz owns its own adapters. Go's `internal` packages in the other repository are private.

| Concern | Chatz choice and reference |
| --- | --- |
| Service | Go, Cobra subcommands, Gin routes, typed domain services and explicit dependency construction. Use `log/slog` with request correlation and an injectable clock |
| Identifiers | Use [type-prefixed resource IDs](02-conversations.md#resource-ids) following AuthProxy's generation convention. Preserve case in database keys, API paths and external identity mappings |
| SQL | [`database/sql` with pgx/v5/stdlib](https://github.com/rmorlok/authproxy/blob/1131808d/internal/service/dependency_manager.go#L345-L359), driver `pgx`, bounded pools and `XSAM/otelsql`. Use `github.com/Masterminds/squirrel` with `sq.Dollar`. Mirror the module replacement `github.com/Masterminds/squirrel v1.5.4 => github.com/jack-t/squirrel v1.6.0` |
| Database package | [AuthProxy's entity pattern](https://github.com/rmorlok/authproxy/blob/1131808d/internal/database/AGENTS.md) with ordered `cols()`, `fields()` and `values()`, a DB interface and generated mocks. Embed versioned Postgres SQL and use [golang-migrate/v4 with iofs](https://github.com/rmorlok/authproxy/blob/1131808d/internal/database/migrate.go). Use nullable `deleted_at`, default live filters and a separate purge job. Chatz requires PostgreSQL only |
| Redis | [go-redis/v9](https://github.com/rmorlok/authproxy/blob/1131808d/internal/apredis/redis.go), typed configuration, per-role clients, startup connectivity checks and [redisotel/v9](https://github.com/rmorlok/authproxy/blob/1131808d/internal/apredis/telemetry.go). Use `bsm/redislock` only for optional maintenance leases. Temporal and database constraints enforce execution ownership |
| Storage | AWS SDK for Go v2 S3 client, endpoint and path-style options for SeaweedFS. Private object references and metadata live in Postgres. Resolve owner before any read |
| Testing | `testify`, controlled clock and IDs, `pgtestdb` with migrated isolated databases and `miniredis/v2` for simple unit tests. Test stream ordering, TTLs, failover and blocking reads on real Redis |
| Workflow and model | Temporal Go SDK. Fantasy's [OpenAI provider](https://github.com/charmbracelet/fantasy/blob/main/providers/openai/openai.go) streams the fixed `gpt-6-luna` model through Responses. Only the worker gets an application API key. A local scripted model exercises the identical activity contract |

### Configuration and diagnostics

Use strict YAML and typed value sources following [AuthProxy's development configuration](https://github.com/rmorlok/authproxy/blob/1131808d/dev_config/default.yaml). Reject unknown fields and validate only the secrets a role needs. Generate a JSON Schema from the config types. Never log resolved secrets, DSNs, cookie values, prompt bodies, outputs or raw tool payloads.

Illustrative overlay for an EKS installation, with secret references resolved by the consuming role.

```yaml
database:
  provider: postgres
  host: {envVar: CHATZ_DB_HOST}
  database: chatz
  user: {envVar: CHATZ_DB_USER}
  password: {envVar: CHATZ_DB_PASSWORD}
redis:
  provider: redis
  address: {envVar: CHATZ_REDIS_ADDRESS}
temporal:
  address: {envVar: CHATZ_TEMPORAL_ADDRESS}
  namespace: chatz
oidc:
  issuer: {envVar: CHATZ_OIDC_ISSUER}
  clientId: {envVar: CHATZ_OIDC_CLIENT_ID}
  clientSecret: {envVar: CHATZ_OIDC_CLIENT_SECRET}
authProxy:
  marketplaceUrl: {envVar: CHATZ_MARKETPLACE_URL}
  signingKey: {path: /run/secrets/authproxy/host.pem}
model:
  apiKey: {envVar: OPENAI_API_KEY}
inspector:
  enabled: true
telemetry:
  exporter:
    endpoint: {envVar: CHATZ_OTEL_ENDPOINT, default: ""}
```

- **Inspector** is available to all invited users for their own conversations when enabled. Gate data server-side as well as hiding the UI when disabled. Show optional usage, cost or retry summaries when available. Keep per-call diagnostics out of the chat database. Exclude private reasoning, secrets, raw provider requests and direct access to Temporal UI. Offer a compact timeline of turn status, timing and saved messages independently of the inspector flag.
- **Telemetry** uses one endpoint-gated OpenTelemetry setup per process. An unset endpoint disables exports. Connect request, command delivery, workflow and activity spans using propagated trace context or links. Use replay-aware logging in workflows. Filter sensitive HTTP, SQL and Redis attributes before export. Keep user, chat and run IDs out of metric labels.
- **Operational signals** include time to first visible text, completion latency, token use, failures, retries, active turns, oldest undelivered command, Redis write errors, stream resets and purge backlog. Cost estimates require a labeled pricing configuration. Show unavailable when pricing or usage is missing.

## Local development

Default to Go roles and Vite on the host. Give Chatz, Marketplace and the identity provider distinct local hostnames (`chatz.local.test`, `marketplace.local.test` and `oauth.local.test`) so they cannot receive one another's host cookies. Proxy API, authentication and SSE through Vite at a single browser origin. Keep the same origin and callback in the optional fully containerized profile. Compose runs PostgreSQL, Redis, SeaweedFS, Temporal and its UI, a local AuthProxy with seeded test connectors, and a private `go-oauth2-server`. An opt-in observability profile adds Grafana, Tempo, Loki and Prometheus.

A proposed `scripts/bootstrap.sh` runs idempotently on a clean checkout and on restart.

1. Create ignored development secrets, prepare loopback-bound services, wait for health checks, provision distinct databases and roles, Temporal schemas and namespace, a private bucket and local AuthProxy trust keys. Apply Chatz migrations before serving traffic. Use the [local Marketplace example](https://github.com/rmorlok/authproxy/blob/1131808d/demos/shell/compose/authproxy.yaml) for lightweight metrics storage, with `public.enableProxy: false` for Chatz.
2. Use the [OIDC-enabled provider](https://github.com/rmorlok/go-oauth2-server/pull/72) from [the published build](https://github.com/rmorlok/go-oauth2-server/actions/runs/51342246809), `ghcr.io/rmorlok/go-oauth2-server:sha-0298ee7` or a tested successor pinned by digest. Follow its [test-mode instructions](https://github.com/rmorlok/go-oauth2-server/blob/0298ee7/docs/oidc.md). Set the entrypoint to `/usr/local/bin/go-oauth2-server` and run `runserver --test-mode --test-port 8088 --oidc-issuer http://oauth.local.test:8088 --oidc-allow-insecure-http`. Use a local host mapping and Compose network alias for the same issuer on both sides. Reserve 8080 for AuthProxy. Restrict insecure HTTP and relaxed secure cookies to the isolated local profile.
3. Register the exact browser callback with `client_secret_basic` and required PKCE. Seed stable subjects with verified, unverified and uninvited cases plus an invitation for the happy path. Use a separate OAuth client for the sample connector. Keep test control endpoints off public networks. Provide a repeatable login and connection exercise without live third-party credentials.
4. Select the scripted model by default locally. Include slow streams, deterministic errors before and after output, cancellation and recovery. An explicit development switch enables the actual [Luna model](https://developers.openai.com/api/docs/models/gpt-6-luna) with a supplied key.

## Packaging and the demo cluster

Chatz targets the **existing EKS cluster** in a separate Kubernetes namespace. The existing AuthProxy demo is untouched. A separately operated, dedicated AuthProxy installation supplies real third-party connectors for Chatz. Its operator owns provider registrations, redirects, signing trust, encryption, credentials, migrations, backing stores and upgrades. Configure the Chatz release with its external Marketplace URL and signing secret reference. The EKS profile never installs or upgrades either AuthProxy instance.

| Component | Helm responsibility |
| --- | --- |
| API and worker | Separate Deployments, shared immutable image, per-role service accounts and Secrets. TLS ingress only for the API and UI. Disable buffering on SSE, send keepalives below ingress idle timeouts, drain on shutdown |
| Temporal | Pin the [upstream chart](https://github.com/temporalio/helm-charts) and supply separate persistence and visibility databases and roles. Initialize schemas and create the `chatz` Temporal namespace before enabling workers. Keep gRPC and admin UI private |
| PostgreSQL | In-cluster, persistent EBS-backed storage, with separate databases for `chatz`, `temporal` and `temporal_visibility`. Restrict privileges and budget connections across replicas. Back up and rehearse restore. No RDS |
| Redis | In-cluster, dedicated to Chatz, authenticated, private and bounded. Clients must recover from loss of stream keys. No ElastiCache |
| Objects | Proposed EKS default is an existing private S3 bucket with scoped workload identity. SeaweedFS works through the same client. No dependency on the existing demo's bucket |
| AuthProxy | External in EKS. For an optional self-contained sandbox, allow a disabled-by-default [upstream chart](https://docs.authproxy.net/deployment/helm/) with independent keys, databases, Redis and test connectors |

A cost-conscious single PostgreSQL instance shares a failure domain with Temporal. A database outage pauses the whole app. Separate database credentials prevent cross-service access but do not provide high availability. Include PVC retention on upgrade, tested backups, resource requests and network policies. Keep all credential values outside chart defaults and published artifacts.

Use distinct roles for runtime DML and migrations. The API has no model key and requires no Temporal service access. The worker can reach Temporal and the model endpoint but has no authority to mint Marketplace sessions. Each role checks database compatibility at startup. During a Redis outage, the activity can finish from its in-memory buffer. The UI can refresh turn status and saved messages with backoff. Live text may be unavailable until completion. Operator-only probes and dashboards should distinguish this degraded mode from a failed database connection.

An operator provisions infrastructure and Secrets, brings up dependencies, applies migrations as explicit Jobs and checks their completion before rolling out the two roles. Use backward-compatible schema expansion followed by a later cleanup release. Fail readiness on an incompatible or dirty schema. Never force a migration version automatically.

**GitHub Actions stops at publication.** On pull requests run Go and frontend checks, schema drift checks, migration and integration suites, browser tests, image builds, and Helm lint and render tests for both profiles. Verify the EKS rendering contains no AuthProxy workloads or public database services. Publish the tested image to GHCR with immutable commit tags and a versioned OCI chart with locked dependencies on the release path. Record digests for operator promotion. No cluster credentials, automatic Helm upgrade or deployment on merge.

## Acceptance scenarios

- A clean local setup exercises actual OIDC discovery and consent, a single-use invitation and a fresh Marketplace launch. Two different users on the same browser see only their own chats and connections.
- A denied login, reused invitation, tampered return URL or cross-owner stream request starts no model work. Test logout with a stale Marketplace tab and an unavailable logout bridge. Revocation must terminate Chatz access even with an open SSE connection.
- A user can reconnect after an API restart, stop an answer, archive and restore, and delete a conversation while the worker is offline. A connected plugin never enters the model request.
- Stream the same answer with different chunk sizes. Verify that changing the number of chunks adds no Chatz SQL calls. Flush Redis mid-answer and verify that a healthy worker can still save the result. After a worker restart, a new preview replaces the old one and saved messages remain intact.
- The artifact-only release passes with no access to the demo cluster. A prepared operator can render the EKS profile using independent Secrets and the external Marketplace URL.
