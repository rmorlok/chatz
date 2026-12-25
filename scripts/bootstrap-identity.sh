#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077
mkdir -p .local
if [[ ! -e .local/identity ]]; then
    project=${COMPOSE_PROJECT_NAME:-chatz-identity}
    volumes=$(docker volume ls -q --filter "label=com.docker.compose.project=$project")
    if [[ -n "$volumes" ]]; then
        echo "Existing $project volumes need the original .local/identity/ keys." >&2
        exit 1
    fi
    tmp=$(mktemp -d .local/identity.XXXXXXXX)
    mkdir "$tmp/provider"
    openssl genrsa -out "$tmp/provider/oidc.pem" 2048
    openssl genrsa -out "$tmp/host.pem" 2048
    openssl rsa -in "$tmp/host.pem" -pubout -out "$tmp/host.pub"
    openssl rand -out "$tmp/encryption.key" 32
    login=$(openssl rand -hex 24)
    database=$(openssl rand -hex 24)
    connector=$(openssl rand -hex 24)
    users=$(openssl rand -hex 16)
    echo "CHATZ_OIDC_CLIENT_SECRET=$login" > "$tmp/chatz.env"
    echo "POSTGRES_PASSWORD=$database" > "$tmp/db.env"
    echo "CONNECTOR_SECRET=$connector" > "$tmp/connector.env"
    echo "FIXTURE_PASSWORD=$users" > "$tmp/users.env"
    mv "$tmp" .local/identity
fi
for file in provider/oidc.pem host.pem host.pub encryption.key db.env chatz.env connector.env users.env; do
    if [[ ! -s .local/identity/$file ]]; then
        echo "Restore the original .local/identity/$file before restarting." >&2
        exit 1
    fi
done

# Existing fixtures predate the API's login key. Keep it out of chatz.env,
# which is passed to the client registration container.
login_file=.local/identity/login.env
if [[ ! -e "$login_file" ]]; then
    login_key=$(openssl rand -hex 32)
    (set -C; printf 'CHATZ_LOGIN_KEY=%s\n' "$login_key" > "$login_file")
fi
if [[ ! $(<"$login_file") =~ ^CHATZ_LOGIN_KEY=[0-9a-fA-F]{64}$ ]]; then
    echo "Invalid $login_file. Restore the original Chatz login key." >&2
    exit 1
fi

CHATZ_FIXTURE_USER="$(id -u):$(id -g)"
export CHATZ_FIXTURE_USER
docker compose -f compose.identity.yaml up --wait --wait-timeout 90
docker compose -f compose.identity.yaml run --rm seed
# Exercise the browser-facing ports even before host DNS has been configured.
curl --noproxy '*' --resolve oauth.local.test:8088:127.0.0.1 -fsS \
    http://oauth.local.test:8088/{.well-known/openid-configuration,v1/oauth/jwks} >/dev/null
curl --noproxy '*' --resolve marketplace.local.test:8080:127.0.0.1 -fsS \
    http://marketplace.local.test:8080/api/v1/marketplace/config >/dev/null
