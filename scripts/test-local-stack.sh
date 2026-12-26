#!/usr/bin/env bash
# Exercise a disposable project, including a second bootstrap and a failed probe.
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p .local
migrations="$PWD/internal/database/migrations/postgres"
scratch=$(mktemp -d "$PWD/.local/smoke.XXXXXXXX")
COMPOSE_PROJECT_NAME="chatz-smoke-$(openssl rand -hex 6)"
export COMPOSE_PROJECT_NAME
export COMPOSE_FILE=compose.yaml
export CHATZ_POSTGRES_PORT=0 CHATZ_REDIS_PORT=0 CHATZ_S3_PORT=0
export CHATZ_TEMPORAL_PORT=0 CHATZ_TEMPORAL_UI_PORT=0

mkdir "$scratch/scripts"
cp compose.yaml "$scratch/"
cp -R dev "$scratch/"
cp scripts/bootstrap.sh "$scratch/scripts/"
cd "$scratch"
cleanup() {
    docker compose down --volumes --remove-orphans
    cd ..
    rm -rf "$scratch"
}
trap cleanup EXIT

./scripts/bootstrap.sh
cp -R .local/stack original
if grep -q '^CHATZ_OPERATOR_PASSWORD=' .local/stack/{chatz,postgres}.env; then
    echo "Operator password leaked into another credentials file" >&2
    exit 1
fi
# shellcheck disable=SC1091
source .local/stack/chatz.env

# Authenticate each role over TCP. Use psql inside the container so the smoke
# test requires neither Go nor a host PostgreSQL client.
migrate_sql() {
    docker compose exec -T postgres sh -ec '
        PGPASSWORD="$CHATZ_MIGRATE_PASSWORD" exec psql -XqAt -v ON_ERROR_STOP=1 -h 127.0.0.1 -U chatz_migrate -d chatz
    '
}
runtime_sql() {
    docker compose exec -T postgres sh -ec '
        PGPASSWORD="$CHATZ_DB_PASSWORD" exec psql -XqAt -v ON_ERROR_STOP=1 -h 127.0.0.1 -U chatz -d "$1"
    ' sh "${1:-chatz}"
}
operator_sql() (
    # shellcheck disable=SC1091
    source .local/stack/operator.env
    export CHATZ_OPERATOR_PASSWORD
    docker compose exec -T -e CHATZ_OPERATOR_PASSWORD postgres sh -ec '
        PGPASSWORD="$CHATZ_OPERATOR_PASSWORD" exec psql -XqAt -v ON_ERROR_STOP=1 -h 127.0.0.1 -U chatz_operator -d chatz
    '
)
expect_denied() {
    if "$1" <<< "$2" > denied.log 2>&1 || ! grep -q 'permission denied' denied.log; then
        echo "Expected a permission denial from $1 for $2" >&2
        exit 1
    fi
}

# Stand in only for the migration driver's bookkeeping. Apply the actual
# schema under the local migration role.
migrate_sql <<'SQL'
CREATE TABLE smoke (id integer);
CREATE TABLE chatz_migrations.unrelated (id integer);
CREATE TABLE chatz_migrations.schema_migrations (version bigint PRIMARY KEY, dirty boolean NOT NULL);
SQL
for migration in "$migrations"/*.up.sql; do
    migrate_sql < "$migration"
    filename=${migration##*/}
    version=$((10#${filename%%_*}))
done
migrate_sql <<< "INSERT INTO chatz_migrations.schema_migrations VALUES ($version, false)"
runtime_sql <<< 'INSERT INTO smoke VALUES (42)'
expect_denied runtime_sql 'CREATE TABLE forbidden (id integer)'
if runtime_sql temporal <<< 'SELECT 1' 2>/dev/null; then exit 1; fi

# Only the operator can issue or revoke invitations. The stored digest is
# synthetic and no bearer token is generated.
invite="INSERT INTO invitations (id, email, token_digest, created_at, expires_at)
        VALUES ('inv_A1b2C3d4E5f6G7h8', 'smoke@example.test', sha256('fixture'::bytea), now(), now() + interval '1 hour')"
expect_denied runtime_sql "$invite"
operator_sql <<< "$invite"
operator_sql <<< 'SELECT version FROM chatz_migrations.schema_migrations' | grep -qx "$version"
runtime_sql <<< 'SELECT count(*) FROM invitations WHERE revoked_at IS NULL' | grep -qx 1
expect_denied runtime_sql 'UPDATE invitations SET revoked_at = now()'
expect_denied runtime_sql 'UPDATE users SET disabled_at = NULL'
expect_denied operator_sql 'SELECT token_digest FROM invitations'
expect_denied operator_sql 'SELECT token_digest FROM sessions'

# The runtime can create and advance a branch. Its message history and
# ownership are immutable, and account administration has no transcript access.
runtime_sql <<'SQL'
BEGIN;
INSERT INTO users (id, display_name, email, created_at)
    VALUES ('usr_A1b2C3d4E5f6G7h8', 'Smoke', 'user@example.test', now());
INSERT INTO conversations (id, owner_id, creation_key, creation_hash, last_activity_at, created_at, updated_at)
    VALUES ('cnv_A1b2C3d4E5f6G7h8', 'usr_A1b2C3d4E5f6G7h8', 'smoke', sha256('create'::bytea), now(), now(), now());
INSERT INTO branches (id, conversation_id, created_at, updated_at)
    VALUES ('brn_A1b2C3d4E5f6G7h8', 'cnv_A1b2C3d4E5f6G7h8', now(), now());
INSERT INTO conversation_commands (conversation_id, command_seq, command_id, idempotency_key,
    request_hash, kind, receipt, next_delivery_at, created_at, updated_at)
    VALUES ('cnv_A1b2C3d4E5f6G7h8', 1, 'cmd_A1b2C3d4E5f6G7h8', 'smoke',
        sha256('hello'::bytea), 'send', '{}', now(), now(), now());
INSERT INTO conversation_events (conversation_id, event_seq, event_id, branch_id, kind, payload, created_at)
    VALUES ('cnv_A1b2C3d4E5f6G7h8', 1, 'evt_A1b2C3d4E5f6G7h8', 'brn_A1b2C3d4E5f6G7h8', 'queued', '{}', now());
INSERT INTO messages (id, conversation_id, origin_branch_id, role, content, disposition, created_at)
    VALUES ('msg_A1b2C3d4E5f6G7h8', 'cnv_A1b2C3d4E5f6G7h8', 'brn_A1b2C3d4E5f6G7h8', 'user', 'hello', 'complete', now());
UPDATE branches SET head_message_id = 'msg_A1b2C3d4E5f6G7h8', revision = revision + 1;
UPDATE conversations SET title = 'hello', title_source = 'prompt', revision = revision + 1, active_turn_id = NULL;
INSERT INTO conversation_views (user_id, conversation_id, last_branch_id, created_at, updated_at)
    VALUES ('usr_A1b2C3d4E5f6G7h8', 'cnv_A1b2C3d4E5f6G7h8', 'brn_A1b2C3d4E5f6G7h8', now(), now());
INSERT INTO branch_views (user_id, conversation_id, branch_id, created_at, updated_at)
    VALUES ('usr_A1b2C3d4E5f6G7h8', 'cnv_A1b2C3d4E5f6G7h8', 'brn_A1b2C3d4E5f6G7h8', now(), now());
UPDATE branch_views SET seen_through = 1, updated_at = now();
COMMIT;
SQL
expect_denied runtime_sql 'UPDATE messages SET content = content'
expect_denied runtime_sql 'DELETE FROM messages'
expect_denied runtime_sql 'UPDATE conversations SET owner_id = owner_id'
expect_denied runtime_sql 'UPDATE branches SET forked_from_id = forked_from_id'
expect_denied runtime_sql 'UPDATE conversations SET command_seq = command_seq + 1'
expect_denied runtime_sql 'UPDATE conversations SET event_seq = event_seq + 1'
expect_denied runtime_sql 'UPDATE branches SET last_event_seq = last_event_seq + 1'
expect_denied runtime_sql 'UPDATE attempts SET execution_epoch = execution_epoch'
expect_denied runtime_sql 'UPDATE conversation_commands SET request_hash = request_hash'
expect_denied runtime_sql 'UPDATE conversation_events SET payload = payload'
expect_denied operator_sql 'SELECT title FROM conversations'
expect_denied operator_sql 'SELECT content FROM messages'
expect_denied operator_sql 'SELECT text_so_far FROM responses'
expect_denied operator_sql 'SELECT payload FROM conversation_events'

# Simulate a pre-operator volume so the next bootstrap must grant version reads.
migrate_sql <<< 'REVOKE SELECT ON chatz_migrations.schema_migrations FROM chatz_operator'
docker compose exec -T redis redis-cli SET smoke 42 | grep -qx OK
docker compose exec -T redis sh -c 'unset REDISCLI_AUTH; redis-cli ping' | grep -q NOAUTH

s3() {
    local endpoint
    endpoint=$(docker compose port seaweedfs 8333)
    printf 'user="%s:%s"\n' "$CHATZ_S3_ACCESS_KEY" "$CHATZ_S3_SECRET_KEY" |
        curl --config - --aws-sigv4 aws:amz:us-east-1:s3 --max-time 15 -fsS "$@" "http://$endpoint/chatz/smoke"
}
s3 -X PUT --data-binary 'private'
endpoint=$(docker compose port seaweedfs 8333)
[[ $(curl --max-time 15 -sS -o /dev/null -w '%{http_code}' "http://$endpoint/chatz/smoke") == 403 ]]

docker compose down
mv .local/stack .local/backup
if ./scripts/bootstrap.sh > missing.log 2>&1; then
    echo "Bootstrap attempted to replace missing credentials" >&2
    exit 1
fi
grep -q 'Restore .local/stack/' missing.log
mv .local/backup .local/stack
mv .local/stack/operator.env .local/backup-operator.env
if ./scripts/bootstrap.sh > missing-operator.log 2>&1; then
    echo "Bootstrap attempted to replace a missing operator password" >&2
    exit 1
fi
grep -q 'Restore .local/stack/operator.env' missing-operator.log
[[ ! -e .local/stack/operator.env ]]
mv .local/backup-operator.env .local/stack/operator.env
./scripts/bootstrap.sh
diff -qr original .local/stack

operator_sql <<< 'SELECT version FROM chatz_migrations.schema_migrations' | grep -qx "$version"
expect_denied operator_sql 'SELECT * FROM smoke'
expect_denied operator_sql 'SELECT * FROM chatz_migrations.unrelated'
expect_denied operator_sql 'CREATE TABLE forbidden (id integer)'
expect_denied operator_sql 'DELETE FROM chatz_migrations.schema_migrations'
operator_sql <<'SQL' | grep -qx inv_A1b2C3d4E5f6G7h8
UPDATE invitations SET revoked_at = now()
WHERE id = 'inv_A1b2C3d4E5f6G7h8' AND consumed_at IS NULL AND revoked_at IS NULL
RETURNING id;
SQL
runtime_sql <<< 'SELECT count(*) FROM invitations WHERE revoked_at IS NOT NULL' | grep -qx 1
runtime_sql <<< 'SELECT content FROM messages JOIN branches ON messages.id = branches.head_message_id' | grep -qx hello
runtime_sql <<'SQL' | grep -Fxq '1|1|1'
SELECT command_seq, event_seq, last_event_seq FROM conversations c JOIN branches b ON c.id = b.conversation_id;
SQL
runtime_sql <<< 'SELECT id FROM smoke' | grep -qx 42
docker compose exec -T redis redis-cli GET smoke | grep -qx 42
[[ $(s3) == private ]]
docker compose exec -T temporal temporal operator namespace describe --namespace chatz >/dev/null
docker compose exec -T temporal temporal workflow list --namespace chatz >/dev/null

cat > unhealthy.yaml <<'EOF'
services:
  redis:
    healthcheck:
      test: ["CMD", "false"]
      start_period: 0s
      interval: 1s
      retries: 1
EOF
if COMPOSE_FILE=compose.yaml:unhealthy.yaml ./scripts/bootstrap.sh > failure.log 2>&1; then
    echo "Bootstrap succeeded despite an unhealthy Redis" >&2
    exit 1
fi
grep -i redis failure.log | grep -qi unhealthy
grep -q 'docker compose logs' failure.log
echo "Local stack smoke test passed"
