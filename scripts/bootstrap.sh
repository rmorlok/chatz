#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077

# The default stack stays independent of Go and the identity fixtures.
# In access mode reserve stdout for the optional, private invitation.
if (( $# > 0 )); then
    if [[ $1 == --access && $# == 1 ]]; then
        invite=""
    elif [[ $1 == --access && $# == 3 && $2 == --invite && -n $3 ]]; then
        invite=$3
    else
        echo "Usage: ./scripts/bootstrap.sh [--access [--invite EMAIL]]" >&2
        exit 2
    fi
    ./scripts/bootstrap.sh >&2
    (
        unset COMPOSE_FILE
        COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME:-chatz}-identity" ./scripts/bootstrap-identity.sh
    ) >&2

    go build -o .local/chatz ./cmd/chatz >&2
    (
        # Resolve the host port after startup, including Docker-assigned ports.
        address=$(docker compose port postgres 5432)
        # shellcheck disable=SC1091
        source .local/stack/postgres.env
        CHATZ_POSTGRES_PORT="${address##*:}" CHATZ_DB_USER=chatz_migrate \
            CHATZ_DB_PASSWORD="$CHATZ_MIGRATE_PASSWORD" \
            .local/chatz migrate --config config/local-postgres.yaml
    ) >&2
    if [[ -n "$invite" ]]; then
        ./scripts/local-users.sh invite "$invite"
    fi
    echo "Chatz access is ready. See docs/local-identity.md to start the API and UI." >&2
    exit 0
fi

# Publish the complete set together. Never silently regenerate a missing member.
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
# Earlier volumes have no operator. A missing file for an existing login is
# credential loss, so check the database before generating anything.
operator_file=.local/stack/operator.env
if [[ ! -e "$operator_file" ]]; then
    exists=$(docker compose exec -T postgres psql -XAt -U postgres -c \
        "SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = 'chatz_operator')")
    if [[ "$exists" != f ]]; then
        echo "Restore $operator_file for the existing chatz_operator login." >&2
        exit 1
    fi
    password=$(openssl rand -hex 24)
    (set -C; printf 'CHATZ_OPERATOR_PASSWORD=%s\n' "$password" > "$operator_file")
fi

# Pass the password only to the provisioning process, never to the service
# environment, a command-line argument or the runtime credential file.
operator_env=$(<"$operator_file")
if [[ ! "$operator_env" =~ ^CHATZ_OPERATOR_PASSWORD=[0-9a-f]{48}$ ]]; then
    echo "Invalid $operator_file. Restore the original operator credentials." >&2
    exit 1
fi
CHATZ_OPERATOR_PASSWORD="${operator_env#*=}" \
    docker compose exec -T -e CHATZ_OPERATOR_PASSWORD postgres sh -ec '
        : "${CHATZ_OPERATOR_PASSWORD:?}"
        psql -X -q -U postgres -v ON_ERROR_STOP=1
        PGPASSWORD="$CHATZ_OPERATOR_PASSWORD" psql -X -h 127.0.0.1 -U chatz_operator -d chatz -c "SELECT 1" >/dev/null
    ' < dev/postgres.sql
start temporal temporal-ui
echo 'Chatz dependencies are ready. See docs/local-stack.md for endpoints and credentials.'
