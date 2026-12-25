# Local identity and Marketplace

Use these fixtures to sign in to Chatz with a local provider or to test the
OIDC and AuthProxy protocols independently. No external accounts or cloud
keys are needed. Keep this setup on a trusted development machine.

## Start the fixtures

From the repository root, with Bash, Docker Compose v2, OpenSSL and curl, run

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

Start the identity fixtures and configure the three hostnames above. If you
use an HTTP proxy, include the three names in `NO_PROXY` for the API and the
browser. Use Go 1.27, Node 24 and Bash. From the repository root, start the
[storage stack](local-stack.md), [migrate PostgreSQL](database.md#local-setup)
and create a private invitation for Alice.

```bash
./scripts/bootstrap.sh
(
  source .local/stack/postgres.env
  CHATZ_DB_USER=chatz_migrate CHATZ_DB_PASSWORD="$CHATZ_MIGRATE_PASSWORD" \
    go run ./cmd/chatz migrate --config config/local-postgres.yaml
)
(
  source .local/stack/operator.env
  CHATZ_OPERATOR_PASSWORD="$CHATZ_OPERATOR_PASSWORD" \
    go run ./cmd/chatz users --config config/local-operator.yaml invite alice@example.test
)
```

Keep the invitation link private. The [operator CLI](local-stack.md#operator-access)
prints it once. Use a separate shell for the API if needed. This Bash
function passes only the runtime database password and login credentials to
the [login profile](../config/local-login.yaml).

```bash
npm --prefix web ci
chatz_login() (
  source .local/stack/chatz.env
  source .local/identity/chatz.env
  source .local/identity/login.env
  export CHATZ_DB_PASSWORD CHATZ_OIDC_CLIENT_SECRET CHATZ_LOGIN_KEY
  go run "$@" ./cmd/chatz serve api --config config/local-login.yaml
)
```

Choose one way to serve the browser origin.

- **Vite** — Run `chatz_login` for the API on port 8090. In a second
  terminal run `npm --prefix web run dev` to proxy `/api` and `/auth`.
- **Embedded UI** — Stop Vite, run `npm --prefix web run build`, then run
  `CHATZ_API_ADDRESS=127.0.0.1:5173 chatz_login -tags web`. The Go process
  serves both the UI and the API.

Open the full invitation link in a private browser window and click **Sign in**.
Chatz removes the invite fragment from the address bar. If you reload before
signing in, reopen the original link. Enter `alice@example.test` and the
`FIXTURE_PASSWORD` from `.local/identity/users.env`, then click **Allow access**.
Check that **Chats** appears. Click **Sign out** and sign in again at
[the Chatz origin](http://chatz.local.test:5173/) without an invitation.
If you reopen an invitation you already used, Chatz discards it after the
first attempt. Select **Sign in** again to use your existing account.
To exercise a denial, sign in as `uninvited@example.test` in a new private
window. The provider accepts the password but Chatz denies access.

### Configure a different provider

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
Open event streams also recheck access before each event batch or heartbeat
without extending idle time. Signing out invalidates this browser's session.
Operator revocation invalidates all of the user's sessions.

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
