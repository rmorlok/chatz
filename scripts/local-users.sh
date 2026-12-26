#!/usr/bin/env bash
# Keep the operator credential out of the API, browser and parent shell.
set -euo pipefail
cd "$(dirname "$0")/.."
address=$(docker compose port postgres 5432)
# shellcheck disable=SC1091
source .local/stack/operator.env
export CHATZ_OPERATOR_PASSWORD CHATZ_POSTGRES_PORT="${address##*:}"
exec .local/chatz users --config config/local-operator.yaml "$@"
