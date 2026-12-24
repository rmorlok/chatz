# Local dependencies

Run `./scripts/bootstrap.sh` from a clean checkout with Bash, OpenSSL and
Docker Compose v2.20 or newer. Start Docker first. The script provisions a
standalone stack for local development and waits for all five services to
report healthy. No Chatz process, cloud account or model key is needed.

Run the same command after stopping the stack or switching branches. Use
`docker compose ps` to check its status and `docker compose down` to stop it.
PostgreSQL, Redis and SeaweedFS use persistent named volumes. Keep
`.local/stack/` with those volumes. Deleting volumes destroys local data.

## Endpoints

All host ports bind to IPv4 loopback. Set an override in the environment
before bootstrap if a port is busy. Use the same variables on later runs.

| Service | On the host | On the Compose network | Override |
| --- | --- | --- | --- |
| PostgreSQL | `127.0.0.1:15432` | `postgres:5432` | `CHATZ_POSTGRES_PORT` |
| Redis | `127.0.0.1:16379` | `redis:6379` | `CHATZ_REDIS_PORT` |
| SeaweedFS S3 | `http://127.0.0.1:18333` | `http://seaweedfs:8333` | `CHATZ_S3_PORT` |
| Temporal gRPC | `127.0.0.1:17233` | `temporal:7233` | `CHATZ_TEMPORAL_PORT` |
| Temporal UI | [Open the UI](http://127.0.0.1:18233/) | `http://temporal-ui:8080` | `CHATZ_TEMPORAL_UI_PORT` |

## Credentials and ownership

Bootstrap generates random passwords and keys once in the ignored directory
`.local/stack/`. Treat these files and resolved Compose configuration as
sensitive. Keep this local stack on a trusted machine. Temporal and its UI
are unauthenticated, and local transport uses plaintext.

| Service | Settings |
| --- | --- |
| Chatz PostgreSQL | Database and runtime role `chatz`, password `CHATZ_DB_PASSWORD` in `chatz.env`. Use `sslmode=disable` locally. |
| Migrations | Role `chatz_migrate` owns the database. Its `CHATZ_MIGRATE_PASSWORD` is in `postgres.env`. Tables and sequences it creates in `public` default to runtime DML access. Application migrations are separate. |
| Redis | Use the default user with `CHATZ_REDIS_PASSWORD` from `chatz.env`. Redis persists writes using an append-only file. |
| SeaweedFS | Use path-style access, region `us-east-1` and bucket `chatz`. The `CHATZ_S3_ACCESS_KEY` and `CHATZ_S3_SECRET_KEY` in `chatz.env` are scoped to this bucket. |
| Temporal | Namespace `chatz`. The server applies schema updates using the `temporal` and `temporal_visibility` logins for their respective databases. The application only needs the gRPC endpoint and namespace. |

To export runtime credentials for a local command in Bash, run it inside
a subshell with `set -a` and `source .local/stack/chatz.env`. Keep the
administrative credentials in `postgres.env` out of application processes.

## Checks and troubleshooting

- Run `docker compose exec temporal temporal workflow list --namespace chatz` to check the namespace and visibility store.
- If startup fails, inspect `docker compose ps --all` and `docker compose logs --tail 50 <service>`. Check host ports and credential files before retrying. Restore the original credential files if a volume outlives its checkout.
- Run `./scripts/test-local-stack.sh` to verify a clean bootstrap, access controls, persistence after container recreation and a forced Redis health-check failure. It needs curl with AWS SigV4 support and uses a temporary Compose project with random loopback ports. It removes only that project's volumes on exit.

## Optional login and connector fixtures

Use the [local identity and Marketplace setup](local-identity.md) to test OIDC and AuthProxy without real provider credentials.
