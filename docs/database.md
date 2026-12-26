# PostgreSQL

## Local setup

Run [bootstrap](local-stack.md) to provision the database, runtime, schema
owner and operator roles. Rerun bootstrap before migrating an older stack.
It preserves existing passwords and data.

Run the migration command from the repository root in Bash. The subshell loads
the owner password without exporting the other administrative credentials.

```bash
(
  source .local/stack/postgres.env
  CHATZ_DB_USER=chatz_migrate CHATZ_DB_PASSWORD="$CHATZ_MIGRATE_PASSWORD" \
    go run ./cmd/chatz migrate --config config/local-postgres.yaml
)
```

Run the application with the runtime role. Use the same `CHATZ_POSTGRES_PORT`
override as bootstrap if you changed the host port.

```bash
(
  source .local/stack/chatz.env
  CHATZ_DB_PASSWORD="$CHATZ_DB_PASSWORD" \
    go run ./cmd/chatz serve all --config config/local-postgres.yaml
)
```

The API and worker check PostgreSQL before opening any listeners. The
database-free shell configuration can still serve the UI and probes.
Any configuration containing a `database` section must connect and pass the
version check. The `migrate` command requires that section and resolves only
database settings.

## Permissions and upgrades

Use separate secrets for the migration job, operator CLI and runtime. Apply the grants
in [dev/postgres.sql](../dev/postgres.sql) before the first migration. The
schema owner creates objects in `public` and owns the dedicated
`chatz_migrations` schema. Grant runtime roles DML on application tables and
read access to `chatz_migrations.schema_migrations`. Startup rejects a role that
can change migration records. Never supply owner or operator credentials to
either service.

Provision the `chatz` and `chatz_operator` roles before migrating. The names are
fixed, and `chatz migrate` stops without changes if either role is missing or
lacks access to the `chatz_migrations` schema. The account migration replaces
the runtime's default table grants with specific permissions. Only the [operator CLI](local-stack.md#operator-access) uses
`chatz_operator`. It can insert invitations, list accounts and revoke access.
It cannot read invitation or session digests, identities or login transactions.

Use a string or value reference for `database.port` (default `"5432"`).
The TLS default is `verify-full`. The local profile explicitly disables TLS on
loopback. Budget `database.maxOpen` per process (default 8), including replicas,
Temporal and operator headroom. The pool retains at most two idle connections.

Add a new numbered `*.up.sql` file in
[the migration directory](../internal/database/migrations/postgres). Keep
applied migrations immutable. Run `chatz migrate` with the new image before
starting its services. Repeating the command at the same version is safe.
The API and worker require exactly one clean version row matching the newest
embedded migration.

If startup fails, inspect the version and check the schema owner and grants.
A dirty version requires an operator to investigate the failed migration,
verify which changes committed and repair or restore the database before
retrying. Chatz never forces the version or automatically migrates at startup.

## Repository code

Keep `cols()`, `fields()` and `values()` in the same order as the table
definition. Pass the `DB` given to a `database.Transaction` callback to each
repository operation. Use the shared Squirrel builder with dollar placeholders
and bound values. New resource keys use `public.resource_id`, a domain over
`text COLLATE "C"`. Validate resource kinds in Go. Store timestamps as
`timestamptz` and compare instants at PostgreSQL microsecond precision.

After changing the DB interface run `go generate ./internal/database`.

### Conversation storage

`database.NewConversations` takes the runtime pool and a clock. Pass the
authenticated owner's ID to every operation. Pass the original client key and
title to `Create`, using an empty string for an untitled chat. The repository
fingerprints the trimmed title with SHA-256. Retrying with the same key and
title returns the original conversation and initial branch IDs even after a
rename or fork. Deletion hides the receipt as well as the history.

Use `Snapshot` with an explicit branch ID or `id.Nil` for the saved preference.
The snapshot includes all branch heads and the selected ancestry at one event
sequence. Only `SelectBranch` changes the preference. Pass the snapshot's branch to
`Append` or `Fork` to check its head and revision under lock. A stale writer gets
a `BranchConflict` containing the current head and revision. Reload before
deciding whether to retry. The runtime can insert messages but cannot update
or delete them. Insert parents before children, including in bulk writes.

`Append` is for idle history with no execution references. Migration 4
preserves immutable version 3 messages that already carry a response ID
without a turn. New response-backed messages must use the reserved message
ID, the response's turn and that turn's branch.

### Execution and delivery

Use `withExecution` for a single SQL transition. Pass the expected owner
access epoch, conversation execution epoch and branch head. An empty branch
requires an explicit `id.Nil` head. A nil claim requires an idle conversation.
For an existing writer, supply the task, turn, step and attempt IDs issued at
claim time. The repository locks the owner for share, then the conversation,
branch and active execution rows for update. A failed ownership check prevents
the callback from running. End the obsolete stream and discard uncommitted
output. Keep all provider, Temporal, Redis and object storage calls outside
these transactions.

Use the locked conversation's `CommandSeq + 1` or `EventSeq + 1` on the
next insert. For multiple events, number them consecutively in insertion
order. PostgreSQL triggers reject gaps and advance the conversation counters
and the affected branch's `last_event_seq` only on successful inserts.
Skipped conflicts and rolled-back transactions consume no numbers. The
runtime role cannot set these counters directly. `MarkSeen` clamps the
acknowledgement to the branch and conversation bounds.

After archive, revocation or deletion, `stopClosedTurn` can mark the matching
active turn as stopping. The turn retains its slot until cancellation settles.
Call `enqueueCleanup` inside the soft-delete transaction. It requires a
deleted conversation and records the private `conversations/<cnv_id>/`
prefix. The job survives removal of the conversation. Retrying the enqueue
preserves the current cleanup phase.

### Testing

Use `dbtest.New(t)` to get a fresh migrated database cloned from a cached
template. Tests create roles and databases on a **disposable** PostgreSQL
server. They skip locally unless `CHATZ_TEST_POSTGRES_PORT` is set. CI runs
them with PostgreSQL 16. To run locally on an automatically assigned port,
use Bash with a running Docker daemon.

```bash
(
  set -eu
  export POSTGRES_PASSWORD="$(openssl rand -hex 24)"
  container=$(docker run -d --rm -e POSTGRES_PASSWORD -p 127.0.0.1::5432 \
    --tmpfs /var/lib/postgresql/data postgres:16.11-alpine)
  trap 'docker stop "$container" >/dev/null' EXIT
  until docker exec "$container" pg_isready -h 127.0.0.1 -U postgres >/dev/null; do sleep 1; done
  address=$(docker port "$container" 5432/tcp)
  CHATZ_TEST_POSTGRES_PORT="${address##*:}" CHATZ_TEST_POSTGRES_PASSWORD="$POSTGRES_PASSWORD" \
    ./scripts/check-go.sh
)
```
