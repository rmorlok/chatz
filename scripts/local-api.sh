#!/usr/bin/env bash
# Serve the Vite backend from the local sources built by bootstrap --access.
set -euo pipefail
cd "$(dirname "$0")/.."
address=$(docker compose port postgres 5432)
redis_address=$(docker compose port redis 6379)
# shellcheck disable=SC1091
source .local/stack/chatz.env
# shellcheck disable=SC1091
source .local/identity/chatz.env
# shellcheck disable=SC1091
source .local/identity/login.env
export CHATZ_DB_PASSWORD CHATZ_OIDC_CLIENT_SECRET CHATZ_LOGIN_KEY CHATZ_POSTGRES_PORT="${address##*:}"
export CHATZ_REDIS_PASSWORD CHATZ_REDIS_ADDRESS="$redis_address"
exec .local/chatz serve api --config config/local-login.yaml
