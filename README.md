# Chatz

Chatz is an invite-only chat application for demonstrating [AuthProxy](https://github.com/rmorlok/authproxy) with Go agents. The first demo pairs resumable chat with the hosted connector Marketplace. Users can connect services. The agent has no access to those connections.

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
off the public ingress. Readiness checks include schema compatibility at startup and Redis availability when configured. The worker
has no task handlers yet. The default Go build returns 404 on the public
listener until routes or an embedded frontend are supplied.

For the full local stack, follow the [service setup guide](docs/clients.md).
It connects the two roles to PostgreSQL, Redis, SeaweedFS and Temporal.
Use the [operator CLI](docs/local-stack.md#operator-access) to invite users,
list accounts and revoke access. Browser sign-in follows in
[#9](https://github.com/rmorlok/chatz/issues/9).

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
settings before resolving references. The integration sections are optional
until their corresponding clients are wired.

Run `./scripts/check-go.sh` for formatting, module, vet, build, race and schema
checks. After changing configuration types, regenerate the schema with
`go run ./cmd/chatz schema > config/schema.json`.

## Design

These proposals describe the target system and distinguish the first demo from later work.

1. [Architecture and authentication](docs/design/01-architecture.md) covers trust boundaries, local development, the EKS deployment and what ships in the first demo.
2. [Conversations and streaming](docs/design/02-conversations.md) defines the PostgreSQL model, branching, controls, event delivery and recovery after disconnects.
3. [Agent execution](docs/design/03-agent-execution.md) describes the Temporal conversation workflow, model calls, task scheduling, approvals and recovery.
