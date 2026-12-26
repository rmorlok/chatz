# Local dependencies

Run `./scripts/bootstrap.sh` from a clean checkout with Bash, OpenSSL and
Docker Compose v2.20 or newer. Start Docker first. The script provisions a
standalone stack for local development and waits for all five services to
report healthy. No Chatz process, cloud account or model key is needed.

To include the local identity provider, Marketplace, Chatz migrations and an
invitation, use the [access quickstart](local-identity.md#sign-in-to-chatz).
The default command leaves those steps to the caller.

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
| Account administration | Role `chatz_operator`, password `CHATZ_OPERATOR_PASSWORD` in `operator.env`. Account migrations grant specific permissions. The role can read the migration version but cannot modify it, run DDL or read unrelated application tables. |
| Redis | Use the default user with `CHATZ_REDIS_PASSWORD` from `chatz.env`. Redis persists writes using an append-only file. |
| SeaweedFS | Use path-style access, region `us-east-1` and bucket `chatz`. The `CHATZ_S3_ACCESS_KEY` and `CHATZ_S3_SECRET_KEY` in `chatz.env` are scoped to this bucket. |
| Temporal | Namespace `chatz`. The server applies schema updates using the `temporal` and `temporal_visibility` logins for their respective databases. The application only needs the gRPC endpoint and namespace. |

To export runtime credentials for a local command in Bash, run it inside
a subshell with `set -a` and `source .local/stack/chatz.env`. Keep the
migration credentials in `postgres.env` and operator credentials in
`operator.env` out of application processes.

## Operator access

For an existing stack, rerun `./scripts/bootstrap.sh` **before** applying the
account migration. Bootstrap adds the separate login and password file
without changing existing credentials. If the login already exists and its
file is missing, bootstrap stops. Restore the original `operator.env` instead
of generating a replacement.

After [running the migration](database.md#local-setup), use the
[local operator configuration](../config/local-operator.yaml). This Bash
function limits the credential to a subshell for each invocation.

```bash
chatz_users() (
  source .local/stack/operator.env
  CHATZ_OPERATOR_PASSWORD="$CHATZ_OPERATOR_PASSWORD" \
    go run ./cmd/chatz users --config config/local-operator.yaml "$@"
)

chatz_users invite Alice+demo@example.org --ttl 2h
chatz_users list
```

An invitation lasts 24 hours unless you pass `--ttl`. The command prints
an `inv_` ID, UTC expiry and a private link once. Keep the ID for revocation.
Only a digest of the `#invite=` secret is stored. Avoid recording stdout or
sharing the link in logs. Chatz sends no email. Deliver the link privately
and have the recipient [sign in](local-identity.md#sign-in-to-chatz) with
the invited account.

Use the exact case of each ID. Substitute the invitation ID from the command
or the user ID from `chatz_users list` in these examples.

```bash
chatz_users revoke inv_Bs89aJaL0ki6Cq2p
chatz_users revoke usr_K9mZ3pQ7bR5xV2nL
```

Revoking an unused invitation cancels just that link. Once redeemed, revoke
the user instead. Disabling a user invalidates every session and any other
pending invitations to the same address. Repeating the command is safe
and also cancels invitations issued to that address since.
The issuer and subject remain bound to the disabled account.

The local `publicOrigin` is `http://chatz.local.test:5173`. Set it to the
browser-facing HTTPS origin in a deployment. Export `CHATZ_POSTGRES_PORT` if
the local database uses a nondefault host port. The first login requires a
verified address matching the invitation. Chatz trims whitespace and lowercases
the domain while preserving case, dots and plus tags before the `@`.

## Checks and troubleshooting

- Run `docker compose exec temporal temporal workflow list --namespace chatz` to check the namespace and visibility store.
- If startup fails, inspect `docker compose ps --all` and `docker compose logs --tail 50 <service>`. Check host ports and credential files before retrying. Restore the original credential files if a volume outlives its checkout.
- Run `./scripts/test-local-stack.sh` to verify a clean bootstrap, access controls, persistence after container recreation and a forced Redis health-check failure. It needs curl with AWS SigV4 support and uses a temporary Compose project with random loopback ports. It removes only that project's volumes on exit.

## Optional login and connector fixtures

Use the [local identity and Marketplace setup](local-identity.md) to test OIDC and AuthProxy without real provider credentials.
