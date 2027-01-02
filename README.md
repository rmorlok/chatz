# Chatz

Chatz is an invite-only chat application for demonstrating [AuthProxy](https://github.com/rmorlok/authproxy) with Go agents. The first demo pairs resumable chat with the hosted connector Marketplace. Users can connect services. The agent has no access to those connections.

## Try an invited login

For a hands-on demo, follow the [local sign-in quickstart](docs/local-identity.md#sign-in-to-chatz).
`./scripts/bootstrap.sh --access --invite alice@example.test` starts both local
stacks, migrates PostgreSQL and prints a private invitation. The
[operator CLI](docs/local-stack.md#operator-access) can also list accounts,
cancel unused invitations and disable users.

To verify a clean setup automatically, run the
[browser acceptance test](docs/local-identity.md#test-access-and-chat-isolation).
It exercises the local OIDC provider, API and Vite with two accounts and a
disposable database. No external identity, model key or host DNS edits are required.

Use the [chat workspace](web/README.md) to start, resume and rename private
chats. Follow the [local worker instructions](docs/local-identity.md#send-a-message)
to receive scripted answers. You can [retry an interrupted turn](docs/conversation-api.md#retry-a-turn)
while keeping the original answer. The [conversation API](docs/conversation-api.md)
also supports withdrawing pending input. The [worker](docs/clients.md#command-delivery)
runs one Temporal workflow per conversation. The [text agent](docs/agent.md)
streams a scripted answer inside the worker without external credentials.
With Redis configured, [follow live answers](docs/conversation-api.md#follow-live-answers)
from multiple tabs. Reloading recovers the saved conversation even if
live delivery fails. Archived chats are read-only. The Plugins panel is reserved
for the Marketplace integration.

## Run the Go services

Use Go 1.27. From the repository root, start both roles with

```sh
go run ./cmd/chatz serve all --config config/local.yaml
```

Use `serve api` or `serve worker` to run one role. Without `--config`, the
binary uses the loopback defaults below. Both roles handle SIGINT and SIGTERM
and allow up to ten seconds for in-flight requests to drain.

| Listener | Default address | Purpose |
| --- | --- | --- |
| API | `127.0.0.1:8090` | Browser requests with server-generated `X-Request-ID` |
| API health | `127.0.0.1:8091` | Internal `GET /livez` and `GET /readyz` |
| Worker health | `127.0.0.1:8092` | Internal `GET /livez` and `GET /readyz` |

Check startup with `curl -f http://127.0.0.1:8092/readyz`. Keep probe ports
off the public ingress. Readiness checks include schema compatibility at
startup and Redis availability when configured. The worker runs the relay
and coordinator when both PostgreSQL and Temporal are configured.
The minimal configuration above starts the listeners with
private access disabled. To serve the [embedded UI](web/README.md#production-bundle),
build the web assets first and compile Go with `-tags web`.

For the full local stack, follow the [service setup guide](docs/clients.md).
It connects the two roles to PostgreSQL, Redis, SeaweedFS and Temporal.

### Configuration and checks

The [local example](config/local.yaml) uses the [generated schema](config/schema.json).
Pass one YAML mapping. String settings marked `Value` accept a literal,
`{envVar: CHATZ_DB_HOST, default: localhost}` or `{path: /run/secrets/host.pem}`.
Use mounted files or environment variables for credentials. Paths are relative
to the working directory unless absolute. Files lose one trailing newline.
OIDC and Marketplace URLs require HTTPS. Only `localDevelopment: true` allows
HTTP for loopback, localhost and `*.local.test`.

The API ignores the worker, Temporal and model sections. The worker ignores the
API, OIDC, AuthProxy and inspector sections. Each process validates its remaining
settings before resolving references. Browser login requires a database,
`publicOrigin` and one [configured OIDC issuer](docs/local-identity.md#configure-a-different-provider).

Run `./scripts/check-go.sh` for formatting, module, vet, build, race and schema
checks. After changing configuration types, regenerate the schema with
`go run ./cmd/chatz schema > config/schema.json`.

## Design

These proposals describe the target system and distinguish the first demo from later work.

1. [Architecture and authentication](docs/design/01-architecture.md) covers trust boundaries, local development, the EKS deployment and what ships in the first demo.
2. [Conversations and streaming](docs/design/02-conversations.md) covers saved chat history in PostgreSQL, branching, controls and best-effort resume of live answers through Redis.
3. [Agent execution](docs/design/03-agent-execution.md) describes the Temporal conversation workflow, model calls, task scheduling, approvals and recovery.
