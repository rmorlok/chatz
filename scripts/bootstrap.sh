#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

# Publish the complete set together. Never silently regenerate a missing member.
umask 077
mkdir -p .local
if [[ ! -e .local/stack ]]; then
    project=${COMPOSE_PROJECT_NAME:-chatz}
    volumes=$(docker volume ls -q --filter "label=com.docker.compose.project=$project")
    if [[ -n "$volumes" ]]; then
        echo "Volumes for $project already exist. Restore .local/stack/ before starting." >&2
        exit 1
    fi
    tmp=$(mktemp -d .local/stack.XXXXXXXX)
    runtime=$(openssl rand -hex 24)
    migrate=$(openssl rand -hex 24)
    admin=$(openssl rand -hex 24)
    persistence=$(openssl rand -hex 24)
    visibility=$(openssl rand -hex 24)
    redis=$(openssl rand -hex 24)
    access=$(openssl rand -hex 10)
    secret=$(openssl rand -hex 24)
    cat > "$tmp/chatz.env" <<EOF
CHATZ_DB_PASSWORD=$runtime
CHATZ_REDIS_PASSWORD=$redis
CHATZ_S3_ACCESS_KEY=$access
CHATZ_S3_SECRET_KEY=$secret
EOF
    cat > "$tmp/temporal.env" <<EOF
POSTGRES_PWD=$persistence
VISIBILITY_POSTGRES_PWD=$visibility
EOF
    cat > "$tmp/postgres.env" <<EOF
POSTGRES_PASSWORD=$admin
CHATZ_DB_PASSWORD=$runtime
CHATZ_MIGRATE_PASSWORD=$migrate
POSTGRES_PWD=$persistence
VISIBILITY_POSTGRES_PWD=$visibility
EOF
    printf "REDISCLI_AUTH=%s\n" "$redis" > "$tmp/redis.env"
    cat > "$tmp/s3.json" <<EOF
{"identities":[{"name":"chatz","credentials":[{"accessKey":"$access","secretKey":"$secret"}],
"actions":["Read:chatz","Write:chatz","List:chatz","Tagging:chatz"]}]}
EOF
    mv "$tmp" .local/stack
fi

for file in chatz.env temporal.env postgres.env redis.env s3.json; do
    if [[ ! -s .local/stack/$file ]]; then
        echo "Missing .local/stack/$file. Restore the original credentials for these volumes." >&2
        exit 1
    fi
done

start() {
    if ! docker compose up --wait --wait-timeout 120 "$@"; then
        docker compose ps --all >&2
        echo 'Dependency startup failed. Inspect the affected service with docker compose logs <service>.' >&2
        exit 1
    fi
}

start postgres redis seaweedfs
docker compose exec -T postgres psql -X -q -U postgres -v ON_ERROR_STOP=1 < dev/postgres.sql
start temporal temporal-ui
echo 'Chatz dependencies are ready. See docs/local-stack.md for endpoints and credentials.'
