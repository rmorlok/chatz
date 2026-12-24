#!/usr/bin/env bash
# Exercise a disposable project, including a second bootstrap and a failed probe.
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p .local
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
# shellcheck disable=SC1091
source .local/stack/chatz.env

# Force password authentication over TCP. The migration role can create tables
# and the runtime role can use them without access to Temporal's databases.
docker compose exec -T postgres sh -ec '
    export PGPASSWORD="$CHATZ_MIGRATE_PASSWORD"
    psql -X -h 127.0.0.1 -U chatz_migrate -d chatz -c "CREATE TABLE smoke (id integer)"
    export PGPASSWORD="$CHATZ_DB_PASSWORD"
    psql -X -h 127.0.0.1 -U chatz -c "INSERT INTO smoke VALUES (42)"
    if psql -X -h 127.0.0.1 -U chatz -c "CREATE TABLE forbidden (id integer)" 2>/dev/null; then exit 1; fi
    if psql -X -h 127.0.0.1 -U chatz -d temporal -c "SELECT 1" 2>/dev/null; then exit 1; fi
'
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
./scripts/bootstrap.sh
diff -qr original .local/stack
docker compose exec -T postgres sh -ec '
    PGPASSWORD="$CHATZ_DB_PASSWORD" psql -XAt -h 127.0.0.1 -U chatz -c "SELECT id FROM smoke"
' | grep -qx 42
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
