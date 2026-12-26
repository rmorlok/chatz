#!/usr/bin/env bash
# Run the access milestone with fresh volumes, credentials and browser state.
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077

# Never send invitations or credentials to a developer's running instance.
# These are the only ports fixed by the browser origins and API profile.
node <<'JS'
const { createServer } = require('node:net')
for (const port of [5173, 8080, 8088, 8090, 8091]) {
  const server = createServer()
  server.on('error', () => {
    console.error('Free port ' + port + ' before running the access test.')
    process.exitCode = 1
  })
  server.listen(port, '127.0.0.1', () => server.close())
}
JS

mkdir -p .local
scratch=$(mktemp -d "$PWD/.local/access.XXXXXXXX")
COMPOSE_PROJECT_NAME="chatz-access-$(openssl rand -hex 6)"
export COMPOSE_PROJECT_NAME
export COMPOSE_FILE=compose.yaml
export CHATZ_POSTGRES_PORT=0 CHATZ_REDIS_PORT=0 CHATZ_S3_PORT=0
export CHATZ_TEMPORAL_PORT=0 CHATZ_TEMPORAL_UI_PORT=0
api=""
vite=""
cleanup() {
    local status=$? failed=0
    for pid in "$vite" "$api"; do
        if [[ -n "$pid" ]]; then
            kill "$pid" 2>/dev/null || true
            wait "$pid" 2>/dev/null || true
        fi
    done
    cd "$scratch" || exit 1
    if [[ -d .local/identity ]]; then
        docker compose -p "$COMPOSE_PROJECT_NAME-identity" -f compose.identity.yaml down --volumes || failed=1
    fi
    if [[ -d .local/stack ]]; then
        docker compose down --volumes || failed=1
    fi
    if (( failed )); then
        echo "Cleanup incomplete for $COMPOSE_PROJECT_NAME and $COMPOSE_PROJECT_NAME-identity. Private test files retained in $scratch." >&2
        exit 1
    fi
    cd ..
    rm -rf "$scratch"
    if (( status == 0 )); then
        echo "Access acceptance passed."
    fi
    exit "$status"
}
trap cleanup EXIT

# Copy only source inputs. Do not inherit credentials, built assets or modules.
mkdir "$scratch/web" "$scratch/.local"
cp -R cmd internal config dev scripts go.mod go.sum compose*.yaml "$scratch/"
cp -R web/{src,tests,index.html,package.json,package-lock.json,vite.config.ts,tsconfig.json,*.go} "$scratch/web/"
# Containers with their own UID read these bind mounts on Linux. The files are
# public sources. The parent scratch directory still keeps other host users out.
chmod -R go+rX "$scratch/dev"
cd "$scratch"
npm --prefix web ci --no-audit --no-fund
./scripts/bootstrap.sh --access --invite alice@example.test > .local/alice.invite
for name in bob unverified; do
    ./scripts/local-users.sh invite "$name@example.test" > ".local/$name.invite"
done

# The API's only HTTP dependency here is the real issuer. Send those requests
# directly to its loopback nginx listener with the original Host and issuer URL.
# Chromium uses its own resolver rules. No system DNS changes are required.
HTTP_PROXY=http://127.0.0.1:8088 NO_PROXY= no_proxy= CHATZ_API_ADDRESS=127.0.0.1:8090 \
    ./scripts/local-api.sh > .local/api.log 2>&1 &
api=$!
(
    cd web
    export CHATZ_API_ORIGIN=http://127.0.0.1:8090
    exec node node_modules/vite/bin/vite.js
) > .local/vite.log 2>&1 &
vite=$!

for ((i=0; i<60; i++)); do
    kill -0 "$api" 2>/dev/null || break
    kill -0 "$vite" 2>/dev/null || break
    if curl --noproxy '*' -fs --max-time 2 http://127.0.0.1:8091/readyz >/dev/null &&
        curl --noproxy '*' --resolve chatz.local.test:5173:127.0.0.1 -fs --max-time 2 \
            http://chatz.local.test:5173/auth/login >/dev/null; then
        node web/tests/access.mjs
        exit 0
    fi
    sleep 1
done
echo "API or Vite did not start. Check ports 5173, 8090 and 8091." >&2
exit 1
