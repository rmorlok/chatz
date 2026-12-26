# Conversation API

[Sign in to Chatz](local-identity.md#sign-in-to-chatz) before using these
same-origin endpoints. The session determines the owner. For each POST or
PATCH, send the `X-CSRF-Token` from `GET /auth/login`. The browser supplies
the session cookie and `Origin`. Use `Content-Type: application/json` for
nonempty bodies. The request body limit is 4 KiB.

## Create a chat

Run this example in the browser console on the signed-in Chatz origin.
Retry `create()` with the same key if the connection drops before the reply.
Generate a fresh key for each new chat.

```js
const { csrfToken } = await (await fetch('/auth/login')).json()
const key = crypto.getRandomValues(new Uint32Array(4)).join('-')
async function create() {
  const response = await fetch('/api/conversations', {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      'X-CSRF-Token': csrfToken,
      'Idempotency-Key': key,
    },
    body: JSON.stringify({ title: 'Trip ideas' }),
  })
  if (!response.ok) throw new Error(String(response.status))
  return response.json()
}
const { conversationId, branchId } = await create()
```

`POST /api/conversations` returns `201` with `conversationId` and `branchId`.
An empty body or `{}` creates an untitled chat. A supplied title is manual,
takes priority over automatic naming and must contain 1–200 Unicode code points
after trimming whitespace.

The creation key is a client correlation value of 1–256 bytes. Repeating the
key and original trimmed title returns the original IDs, even after renaming
the chat or selecting a different branch. A different title conflicts.
Each account has its own key space.

## List and resume

- `GET /api/conversations?limit=30` returns active chats. Set `archived=true`
  to list archived chats separately. The page size defaults to 30 and accepts
  1–100. Results are ordered by descending activity time, then descending ID.
- The response has `conversations` and `nextCursor`. Send the opaque cursor as
  `after` on the next request, keeping the same archive filter. A null cursor
  ends the list. Each summary includes `id`, `title`, `titleSource`,
  `lastActivityAt`, `archivedAt`, `revision` and `lastBranchId`.
- `GET /api/conversations/{id}` resumes the saved branch. Add `?branch={branchId}`
  for a specific tab without changing the saved selection. The response contains
  the `conversation` summary, selected `branchId`, all `branches`, the selected
  `messages` from oldest to newest and the saved conversation version `through`.
  All fields come from one database snapshot.
- Each branch has `id`, `headMessageId`, `revision`, `lastEventSeq` and
  `seenThrough`. An empty branch has a null head and an empty message list.
  Each message has `id`, `originBranchId`, `parentId`, `role`, `content`,
  `disposition` and `createdAt`. The first message has a null parent.

## Rename and acknowledge

Revisions and read markers are decimal strings so JavaScript can preserve
the full database value. Send them back as strings.

| Request | Example body | Result |
| --- | --- | --- |
| `PATCH /api/conversations/{id}` | `{"revision":"0","title":"Summer trip"}` | `204` on success. Use the conversation revision from the summary. Reload on conflict. |
| `POST /api/conversations/{id}/seen` | `{"branchId":"brn_Q5mW3pR2xvN3bXY1","through":"0"}` | `200` with `{"seenThrough":"0"}`. Acknowledgements never move backward or exceed the selected branch's latest saved change. |

Acknowledge only after the user views the branch. Fetching a snapshot leaves
read markers unchanged. These endpoints start no workflows or model calls.
The read markers stay at zero until chat writes advance them. The planned
[live stream](design/02-conversations.md#best-effort-reconnect) uses its own
Redis cursor. Never pass a live cursor to `/seen`.

## Errors

Errors contain a single `error` code. Expect `401` for a missing or expired
session, `403` for an invalid origin or CSRF proof, `404` for an inaccessible
conversation or branch, `409` for a stale revision or changed creation input,
`422` for malformed input and `503` for an unavailable dependency.
