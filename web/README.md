# Chatz workspace

Open the private link from your host and choose **Sign in** with the invited account.
For later visits, sign in from the home page or a conversation link. The workspace
appears only after Chatz confirms a live browser session. **Sign out** ends that
Chatz session.

## Use the workspace

Select **New chat** and type a prompt or pick a starter to edit. The first
send creates the chat and supplies its initial title. Use the pencil beside
the title to rename it. The sidebar shows active conversations, including
working, queued and unread indicators. Select **Load more** for older chats.
**Archive** lists saved, read-only chats. **Plugins** is reserved for the
Marketplace integration.

The [local worker](../docs/local-identity.md#send-a-message) returns a fixed
scripted answer. The screenshots below use fixture data to illustrate Markdown,
streaming and concurrent chats.

![A new chat with editable starters](../docs/images/chat-empty.png)
![A live answer alongside other chats](../docs/images/chat-live.png)

## Delivery and recovery

The [assistant-ui adapter](src/chat/Chat.tsx) projects the
[conversation API](../docs/conversation-api.md) into a thread. **Retry send** reuses the original keys and
payload if delivery is uncertain. Client and message IDs reconcile the local
bubble with queued and saved text. You can [keep typing a follow-up](../docs/images/chat-follow-up.png)
while the new chat gets its URL and loads its first snapshot. The editor keeps
focus, and **Send** becomes available when the chat confirms your first prompt.
If a session check fails, the workspace stays hidden. **Try again** restores
unsent text and retry keys from memory only after confirming the same account.
Signing out, switching accounts, navigating away or reloading discards unsent edits.

Choose **Retry** beside an [interrupted](../docs/images/chat-interrupted.png),
stopped or failed answer to start a new turn from its saved input. If the
answer was saved or the chat has moved on, the [new answer](../docs/images/chat-retried.png)
opens on a separate branch in this tab. Your unsent draft comes
with you. Use **Back** to reopen the original answer. If the original input is
still the latest message and only a preview was lost, the new turn can use the
same branch. **Retry queued** means the worker has yet to start that turn.
If the request times out, select **Retry** again to recover the same receipt.

To resume the chat later, open it from the sidebar. Unread branches come
first. Once you're caught up, the sidebar opens the branch with the latest
activity, including follow-ups to a retried answer. Other tabs and saved
links keep their original selection.

Each tab loads a snapshot before attaching its own SSE reader. If text arrives
while the viewer is loading a new turn, it holds those frames and applies only
the suffix missing from the snapshot. A gap invalidates the draft and Redis
cursor together. The viewer reloads saved state and backs off after repeated
failures. Switching chats detaches the reader without stopping the worker.
Active chats refresh on focus and completion. While work is pending, the viewer
also checks for saved progress every five seconds, even when Redis is unavailable
or the stream is waiting to reconnect. Only viewing the end of the selected branch
acknowledges its saved version. The live context omission notice can be missed
on reload because the API doesn't persist it in the transcript.

Assistant output supports Markdown, fenced code and tables. Raw HTML is
discarded, images show their alt text and only explicit HTTP(S) links open
in a separate tab.

The HTML entry point strips the invitation fragment before React loads. The proof
stays in memory until the provider redirect or you leave the page. Reopen the
original invitation if you refresh before signing in. The browser checks `GET /auth/login`
for session status and a CSRF token. Only an explicit click sends the invitation
in a same-origin `POST /auth/login`. A rejected invitation is discarded so
returning users can sign in again. An expired CSRF token keeps the invitation
available while the page refreshes its token.

Visible workspace navigation reports activity with `POST /auth/activity`.
Focus and visibility checks use the passive session read. Every POST requires
the CSRF header and the configured Origin. The page keeps `no-referrer`, while
same-origin POSTs use `strict-origin` so WebKit sends the Origin without
including the page path or query in the Referer header.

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
npx playwright install chromium webkit
npm run check
```

If Chrome is already installed, run `npx playwright install webkit` and set
`PLAYWRIGHT_CHANNEL=chrome` for the checks. The channel applies only to Chromium.
The check runs TypeScript, Vitest and a production build. Playwright exercises
Vite development and preview in Chromium, plus preview in WebKit.
Browser tests use loopback ports 15173 and 14173 with a test
upstream on 19090. These tests simulate login and logout and require no credentials
or running Chatz processes. They check fragment removal with JavaScript modules
delayed, denial and retry, safe deep links, logout and unbuffered event delivery.
The [chat fixtures](tests/chat-fixture.ts) serve snapshots and real SSE responses
through the proxy. The tests cover two viewers, missed and repeated deltas,
cold reloads, optimistic sends, branch acknowledgements and mobile navigation.

The Web workflow also runs the embedded application in both browsers with a
signed test issuer and a fresh PostgreSQL database for each browser. It checks
that the Go API accepts the browser's Origin and CSRF token on sign-in and
logout. The app uses `localhost` and the issuer uses `127.0.0.1` to keep their
cookies separate without hosts-file changes. To repeat the check from the repository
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
