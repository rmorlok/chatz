# Chatz browser shell

The public entry point and all application deep links display the signed-out view.
Sign-in stays disabled until the server session flow in [issue #9](https://github.com/rmorlok/chatz/issues/9).
Only component tests supply a signed-in state. The reserved workspace has navigation
for chats, the archive and plugins, plus a panel for `/chat/:conversationId`.
It contains no account or conversation data. The API will enforce access independently.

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
Vite process environment to override the development upstream. The static sign-in
screen works without a running API.

## Verification

From `web/` run

```sh
npx playwright install chromium
npm run check
```

Use `PLAYWRIGHT_CHANNEL=chrome npm run check` with an existing Chrome installation.
The check runs TypeScript, Vitest, a production build and Chromium against both Vite
development and preview. Browser tests use loopback ports 15173 and 14173 with a test
upstream on 19090. The tests require no credentials or running Chatz processes.

## Production bundle

`npm run build` writes `web/dist/index.html`, fingerprinted assets and third-party
licenses into `web/dist/`. Build those files before compiling with the `web` tag.
From the repository root run

```sh
npm --prefix web ci
npm --prefix web run build
go test -tags web web/embed.go web/embed_test.go
```

With the [Go service from #1](https://github.com/rmorlok/chatz/issues/1) present,
run `go build -tags web -o chatz ./cmd/chatz`. The API serves the bundle from the binary.
Only recognized application paths receive the shell. Unknown API and authentication
paths return backend errors, including when requested by a browser.
