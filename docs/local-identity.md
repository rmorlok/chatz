# Local identity and Marketplace

Use this optional Compose project for real OIDC and AuthProxy protocol tests
on a trusted development machine. It runs independently of the
[storage and Temporal stack](local-stack.md). No external accounts, cloud
keys or Chatz services are needed.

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
the Compose network. It uses temporary
curl DNS overrides on the host. It never changes system DNS. For ordinary
browsers and a host-side Chatz API, map the following names to loopback in
your local hosts file or DNS.

```text
127.0.0.1 chatz.local.test oauth.local.test marketplace.local.test
```

| Origin | Purpose |
| --- | --- |
| `http://chatz.local.test:5173` | [Vite](../web/README.md) and the browser's Chatz origin |
| `http://oauth.local.test:8088` | [Discovery](http://oauth.local.test:8088/.well-known/openid-configuration), public keys, sign-in and consent |
| `http://marketplace.local.test:8080` | AuthProxy public API and embedded Marketplace |

Each browser service gets a distinct hostname. The issuer and Marketplace
have matching network aliases in this Compose project. Only their loopback
ports are published. The provider test API stays on a private network
behind an allowlist. HTTP and test mode must remain local.

## Run the browser smoke test

Use Node 24 and the same Chromium installation as the web tests. The test
maps the three names to loopback in its own browser, so the hosts-file
step is optional for this check.

```sh
npm --prefix web ci
(cd web && npx playwright install chromium)
node web/tests/identity-smoke.mjs
```

For an installed Chrome, use `PLAYWRIGHT_CHANNEL=chrome` instead of installing
Chromium. Add `HEADED=1` to watch the flows. The smoke test exercises real
login and consent screens for the four identities, intercepts the future
Chatz callback, exchanges the code and checks the signed ID token. It also
provides a short-lived signed Marketplace session for a fresh test actor
and checks that **Local OAuth** reaches the configured state. Each run
leaves one local test connection for its own actor.

The Chatz sign-in and Plugins handlers are separate work in
[#9](https://github.com/rmorlok/chatz/issues/9) and
[#30](https://github.com/rmorlok/chatz/issues/30). Opening the Marketplace
directly without a session redirects to `/auth/marketplace` on the Chatz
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

The ignored directory `.local/identity/` contains the Chatz login secret
in `chatz.env`, the host signing key `host.pem`, the independent connector
secret in `connector.env`, a database password in `db.env`, and separate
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
existing records and keys.
Keep the directory and volume together. Recreating the containers and
running the browser test again verifies that existing credentials still work.
