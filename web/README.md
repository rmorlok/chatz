# Chatz browser shell

Open the private link from your host and choose **Sign in** with the invited account.
For later visits, sign in from the home page or a conversation link. The workspace
appears only after Chatz confirms a live browser session. **Sign out** ends that
Chatz session. Chat, archive and plugin panels are placeholders for later work.

The HTML entry point strips the invitation fragment before React loads. The proof
stays in memory until the provider redirect or you leave the page. Reopen the
original invitation if you refresh before signing in. The browser checks `GET /auth/login`
for session status and a CSRF token. Only an explicit click sends the invitation
in a same-origin `POST /auth/login`. Login and logout both require the CSRF header.
The Go API controls access and chooses the identity provider.

Safe return paths are `/`, `/chat`, `/archive`, `/plugins` and `/chat/<conversation-id>`.
Other destinations fall back to `/chat`. A failed login shows a generic error
without exposing the provider response.

## Development

Use Node.js 24 and npm. Map `chatz.local.test` to `127.0.0.1` in the local hosts file.
From the repository root run

```sh
cd web
npm ci
npm run dev
```

Open [http://chatz.local.test:5173](http://chatz.local.test:5173). Keep that single
browser origin for navigation, cookies, authentication callbacks and event streams.
Vite forwards `/api` and `/auth` requests to `http://127.0.0.1:8090`, preserving the Host
header and streaming SSE responses as they arrive. Set `CHATZ_API_ORIGIN` in the
Vite process environment to override the development upstream. Follow the
[local sign-in walkthrough](../docs/local-identity.md#sign-in-to-chatz) to run
the API and identity provider. If the API is unavailable, use **Try again** after
starting it.

## Verification

From `web/` run

```sh
npx playwright install chromium
npm run check
```

Use `PLAYWRIGHT_CHANNEL=chrome npm run check` with an existing Chrome installation.
The check runs TypeScript, Vitest, a production build and Chromium against both Vite
development and preview. Browser tests use loopback ports 15173 and 14173 with a test
upstream on 19090. These tests simulate login and logout and require no credentials
or running Chatz processes. They check fragment removal with JavaScript modules
delayed, denial and retry, safe deep links, logout and unbuffered event delivery.

The Web workflow also runs the embedded application against a signed test
issuer and a fresh PostgreSQL database. To repeat that check from the repository
root, build the web bundle and set up the [disposable database](../docs/database.md#repository-code).
With `CHATZ_TEST_POSTGRES_PORT` and `CHATZ_TEST_POSTGRES_PASSWORD` set, run

```sh
go test -count=1 -tags 'web browser' ./web ./internal/auth -run 'TestBuiltShell|TestEmbeddedLogin'
```

## Production bundle

`npm run build` writes `web/dist/index.html`, fingerprinted assets and third-party
licenses into `web/dist/`. Build those files before compiling with the `web` tag.
From the repository root run

```sh
npm --prefix web ci
npm --prefix web run build
go test -tags web web/embed.go web/embed_test.go
```

Run `go build -tags web -o chatz ./cmd/chatz` to serve the bundle from the API binary.
Only recognized application paths receive the shell. Unknown API and authentication
paths return backend errors, including when requested by a browser.
