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

When introducing migration 5, drain the old workers, apply the migration,
then start the updated workers before enabling the new API. Older workers
reject unknown commands and would discard an accepted retry.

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
The snapshot includes all branch heads and the selected ancestry at one saved
version. Only `SelectBranch` changes the preference. Pass the snapshot's branch to
`Append` or `Fork` to check its head and revision under lock. A stale writer gets
a `BranchConflict` containing the current head and revision. Reload before
deciding whether to retry. The runtime can insert messages but cannot update
or delete them. Insert parents before children, including in bulk writes.

Use `Append` for idle history. Migration 4 adds an optional `messages.turn_id`
to group saved segments and follow-ups. The existing `source_response_id`
is an optional correlation key. Existing messages require no backfill.

### Execution and delivery

Use `withTurn` at a user-visible boundary. Pass `id.Nil` for the turn to
start work in an idle conversation. To save a completed segment, pass the
running turn ID, expected head and access and execution epochs. One running
or stopping turn holds the slot across all branches. Keep provider, Temporal,
Redis and storage calls outside the transaction.

`SendMessage` reserves the message ID and saves the pending input with its
command receipt. The command row also serves as the wake-up record. Sends,
withdrawals and explicit retries advance `command_seq`, `event_seq` and the
destination branch's `last_event_seq` on acceptance. Replaying a receipt
leaves all counters alone.

`RetryTurn` reserves a fresh turn and returns its branch immediately. It
walks the source ancestry to the saved segment's parent or the last applicable
instruction. A turn with no messages of its own can inherit its input from
an earlier turn. If the head moved or earlier work could move it, acceptance
creates a fork at that instruction. Otherwise the existing branch is safe.
The retry command stores these IDs without copying the prompt into
`pending_inputs`. Migration 5 indexes outstanding commands in queue order.

`LeaseCommands` claims just the row at the conversation's committed
`command_seq` when it is due and ahead of `applied_through`. One wake-up
covers the preceding commands. A newer commit can trigger another wake-up
while the first is in flight. Chats with no send command need no coordinator.
A prior send keeps a soft-deleted chat eligible for terminal reconciliation.

Leases expire after 15 seconds. `FinishDelivery` checks the sequence and
lease expiry before rescheduling that row. On failure, the previous delay
(`next_delivery_at - updated_at`) doubles from one second up to 30 seconds.
After a successful signal, the relay waits one minute before waking the
coordinator again if commands remain unapplied. Only reconciliation advances
`applied_through` and sets `applied_at` alongside the command effects.

`Reconcile` applies up to 32 consecutive commands under the conversation
lock. Invalid commands receive a rejection. A sequence gap rolls back the
page. When caught up and idle, it selects the oldest queued send or retry
across branches. The activity result reserves an assistant message ID
and uses the retry's turn ID or allocates one for a new send.

Even after reconciliation, `CancelInput` can withdraw a queued input.
`StartTurn` takes the same lock, checks access, epochs, head, command
watermark and queue position, then starts the turn in one transaction.
For a send it consumes the queued input and appends the user message.
For a retry it checks the reserved head and leaves the transcript alone.
The new answer can only append to that head. A redelivered admission
checks the command's recorded disposition and turn identity.

Reserve an `AssistantSegment` with a new message ID and the turn's expected
parent before dispatch. Reuse it on retry. `AssistantSaved` checks for a
completed assistant message bound to that conversation, origin branch, turn
and parent. A fork that inherits the message cannot claim it. A matching
save can be recovered after the head advances or the turn ends, subject to
current access, visibility and epoch checks.

`SaveAssistant` performs the same check under lock. A new save requires
the original head and running turn. In one transaction it inserts the
immutable answer and advances the head, revisions and saved event counters.
The first committed answer wins even if another attempt produced different
text. The turn stays open until `SettleTurn` checks the command watermark
and branch again. A saved answer takes precedence over a lost activity
reply. Only `MarkSeen` advances the viewer's read position.

[Live previews](previews.md) use a separate stream cursor. In-flight text,
retry policy and provider diagnostics stay outside PostgreSQL.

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
