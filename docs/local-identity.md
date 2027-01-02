# Local identity and Marketplace

Use these fixtures to sign in to Chatz with a local provider or to test the
OIDC and AuthProxy protocols independently. No external accounts or cloud
keys are needed. Keep this setup on a trusted development machine.

For a complete setup, start with [Sign in to Chatz](#sign-in-to-chatz).
For a disposable run, use [Test access and chat isolation](#test-access-and-chat-isolation).

## Start the fixtures

To start only the identity provider and Marketplace, run these commands from
the repository root with Bash, Docker Compose v2, OpenSSL and curl.

```sh
./scripts/bootstrap-identity.sh
docker compose -f compose.identity.yaml ps
```

Keep ports 8088 and 8080 free. The default Compose project is
`chatz-identity`. If you override `COMPOSE_PROJECT_NAME`, give it a name
distinct from the storage stack and use the same override on restart.

The script checks discovery, JWKS and Marketplace from both the host and
the Compose network. It uses temporary curl DNS overrides on the host.
It never changes system DNS. For ordinary
browsers and a host-side Chatz API, map the following names to loopback in
your local hosts file or DNS.

```text
127.0.0.1 chatz.local.test oauth.local.test marketplace.local.test
```

| Origin | Purpose |
| --- | --- |
| `http://chatz.local.test:5173` | Browser origin for [Vite](../web/README.md) or the embedded UI |
| `http://oauth.local.test:8088` | [Discovery](http://oauth.local.test:8088/.well-known/openid-configuration), public keys, sign-in and consent |
| `http://marketplace.local.test:8080` | AuthProxy public API and embedded Marketplace |

Each browser service gets a distinct hostname. The issuer and Marketplace
have matching network aliases in this Compose project. Only their loopback
ports are published. The provider test API stays on a private network
behind an allowlist. HTTP and test mode must remain local.

## Sign in to Chatz

Start Docker and use Compose v2.20 or newer, Bash, OpenSSL, curl, Go 1.27,
Node 24 and npm. Map the three hostnames to loopback as shown
[above](#start-the-fixtures). If you use a proxy, exclude them in `NO_PROXY`
for the API and browser. Run these commands from the repository root.

```sh
npm --prefix web ci
./scripts/bootstrap.sh --access --invite alice@example.test
./scripts/local-api.sh
```

Bootstrap waits for the [storage stack](local-stack.md), identity provider
and Marketplace, seeds test identities, builds the local Go CLI and applies
[migrations](database.md#local-setup). Only `--invite` issues a new invitation.
Keep the printed link private. The [operator CLI](local-stack.md#operator-access)
prints it once. Use `./scripts/local-users.sh invite bob@example.test` for a
second account and `./scripts/local-users.sh list` to see signed-in users.

The API helper runs `chatz serve api` with the [local login profile](../config/local-login.yaml)
and the runtime credentials. In a second terminal, run
`npm --prefix web run dev`. Vite serves the browser origin on port 5173 and
proxies `/api` and `/auth` to port 8090. The API readiness probe is
[`/readyz`](http://127.0.0.1:8091/readyz). These operations need no model
key or worker. The separate [worker role](clients.md) connects to Temporal
for background execution when configured.

The local HTTP profile allows host-only, HttpOnly session cookies without
`Secure`. Keep it on loopback. Use HTTPS and disable `localDevelopment`
for deployments.

Open the full invitation link in a private browser window and click **Sign in**.
Chatz removes the invite fragment from the address bar. If you reload before
signing in, reopen the original link. Enter `alice@example.test` and the
`FIXTURE_PASSWORD` from `.local/identity/users.env`, then click **Allow access**.
Check that **New chat** appears. Click **Sign out** and sign in again at
[the Chatz origin](http://chatz.local.test:5173/) without an invitation.
If you reopen an invitation you already used, Chatz discards it after the
first attempt. Select **Sign in** again to use your existing account.
To exercise a denial, sign in as `uninvited@example.test` in a new private
window. The provider accepts the password but Chatz denies access.

To resume after a restart, use `./scripts/bootstrap.sh --access`, then
restart the API and Vite. This preserves credentials, accounts and chats.
It also rebuilds `.local/chatz` after Go changes. To stop the containers,
run `docker compose down` and `docker compose -f compose.identity.yaml down`.
With `COMPOSE_PROJECT_NAME` set, access bootstrap adds `-identity` to that
project name for the fixtures. Use the corresponding `-p` override to stop them.

For the **embedded UI**, stop Vite and the API, then run the following.

```sh
npm --prefix web run build
go build -tags web -o .local/chatz ./cmd/chatz
CHATZ_API_ADDRESS=127.0.0.1:5173 ./scripts/local-api.sh
```

## Send a message

Keep the API and Vite running. The API helper uses the Redis address and
password from the local stack. Start the scripted worker in a third terminal
from the repository root. This example discovers the published ports, including
random ports used by isolated Compose projects.

```sh
(
  set -a
  source .local/stack/chatz.env
  postgres=$(docker compose port postgres 5432)
  CHATZ_POSTGRES_PORT="${postgres##*:}"
  CHATZ_REDIS_ADDRESS=$(docker compose port redis 6379)
  CHATZ_TEMPORAL_ADDRESS=$(docker compose port temporal 7233)
  CHATZ_S3_ENDPOINT="http://$(docker compose port seaweedfs 8333)"
  .local/chatz serve worker --config config/local-services.yaml
)
```

Select **New chat** and send a message. The first prompt names the chat.
The worker replies with “This is a scripted response.” Open the conversation
URL in another tab to see the same saved exchange. To try a queued message,
stop the worker, send another prompt and restart the worker.

## Test access and chat isolation

Use the same prerequisites as the quickstart. Leave ports 5173, 8080, 8088,
8090 and 8091 free. Stop any manual API, Vite and identity fixtures first.
The test uses its own Compose projects, random storage ports and a fresh
database. It maps the browser names to loopback in Chromium and directs the
test API's OIDC requests to the local issuer listener. It needs no hosts-file
changes, external provider credentials or model calls.

```sh
npm --prefix web ci
(cd web && npx playwright install chromium)
./scripts/test-access.sh
```

With an existing Chrome installation, run
`PLAYWRIGHT_CHANNEL=chrome ./scripts/test-access.sh` directly. Set `HEADED=1`
to watch. The script installs the locked web dependencies in a disposable
source directory, starts the real API and Vite, and drives one browser tab
through the provider's login and consent screens. It checks uninvited and
unverified identities, a spent invite, session persistence across bootstrap,
Bob's inability to access Alice's chat, and immediate session rejection after
CLI revocation. It removes its own containers, volumes and temporary files
on exit. It exercises isolation through the [conversation API](conversation-api.md).

## Configure a different provider

Configure `oidc.issuer` with the provider's HTTPS issuer URL and supply
`oidc.clientId` and `oidc.clientSecret` for a confidential client.
Set `publicOrigin` to the exact HTTPS browser origin on
both the API and operator CLI. Register that origin plus `/auth/callback`
with the provider. The API requires PostgreSQL for sessions and invitations.
Supply `oidc.loginKey` from a private file or environment variable shared by
all API replicas. Generate 32 random bytes encoded as 64 hexadecimal
characters separately from the client secret. The key protects PKCE
verifiers and CSRF tokens. Keep `localDevelopment` off outside local testing.

Preserve the browser's Host and Origin headers through the ingress. Terminate
TLS there and exclude query strings, cookies, request bodies and redirect
locations from access logs. HTTP cookies without the Secure flag are allowed
only on the explicitly local HTTP profile.

The browser has 10 minutes to complete a login. Each successful login rotates
the session. The session expires after 30 minutes of inactivity or 24 hours
in total. Navigating between workspace pages renews the idle deadline.
Returning to a tab or focusing a window rechecks access without renewing it.
Signing out invalidates this browser's session. Operator revocation invalidates
all of the user's sessions. API polling, stream attachment and reconnects
are passive. The [chat stream](conversation-api.md#follow-live-answers)
checks the session and conversation every five seconds even in silence.
The two checks share a one-second timeout. A failed check ends delivery.
The guard also stops at the known idle or absolute deadline if it arrives
first. Activity in another tab can renew idle time during a later check.

## Run the standalone browser smoke test

Use Node 24 and the same Chromium installation as the web tests. The test
maps the three names to loopback in its own browser, so the hosts-file
step is optional for this check.

```sh
npm --prefix web ci
(cd web && npx playwright install chromium)
node web/tests/identity-smoke.mjs
```

For an installed Chrome, use `PLAYWRIGHT_CHANNEL=chrome` instead of installing
Chromium. Add `HEADED=1` to watch the flows. This check runs without a Chatz
API or database. It exercises login and consent screens for the four
identities, intercepts the Chatz callback, exchanges the code and checks the
signed ID token. It also provides a short-lived signed Marketplace session
for a fresh test actor
and checks that **Local OAuth** reaches the configured state. Each run
leaves one local test connection for its own actor.

The Plugins handoff is tracked in [#30](https://github.com/rmorlok/chatz/issues/30).
Opening the Marketplace directly without a session redirects to
`/auth/marketplace` on the Chatz
origin. Use the smoke test for the signed handoff in the meantime.

## Clients and identities

Both clients use HTTP Basic client authentication and require S256 PKCE.
The login client `chatz` uses `openid profile email` with the exact callback
`http://chatz.local.test:5173/auth/callback`. The independent
`chatz-connector` uses `read` with
`http://marketplace.local.test:8080/oauth2/callback`. The `root.chatz`
catalog also includes **Local Sample**, which requires no OAuth.
Browser proxying is disabled.

Use the email address as the username and the generated password in
`.local/identity/users.env`. The fixtures create provider accounts only.
Chatz controls invitation eligibility separately.

| Email | Stable subject | Intended case |
| --- | --- | --- |
| `alice@example.test` | `local-alice` | Verified first owner |
| `bob@example.test` | `local-bob` | Verified second owner |
| `unverified@example.test` | `local-unverified` | Explicitly unverified email |
| `uninvited@example.test` | `local-uninvited` | Verified account to leave uninvited |

The ignored directory `.local/identity/` contains the OIDC client secret
in `chatz.env`, the API-only login key in `login.env`, the host signing key
`host.pem`, the independent connector secret in `connector.env`, a
database password in `db.env`, and separate
provider signing and AuthProxy encryption keys. Only the public half
of the host key goes to AuthProxy. Keep these files and diagnostic logs
private.

## Restart

Stop with `docker compose -f compose.identity.yaml down`, then repeat
`./scripts/bootstrap-identity.sh`. The provider keeps its SQLite database
under `.local/identity/provider/`. AuthProxy stores the catalog and
connections in a dedicated PostgreSQL instance with no host port. Its
in-process Redis loses browser sessions on restart, so launch a new session.
Bootstrap registers missing accounts and clients while preserving
existing records and keys. Rerun it on older stacks to add `login.env`.
Keep that file across API restarts so pending logins remain valid.
Keep the directory and volume together. Recreating the containers and
running the browser test again verifies that existing credentials still work.
