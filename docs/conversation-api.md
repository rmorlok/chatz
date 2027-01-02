# Conversation API

[Sign in to Chatz](local-identity.md#sign-in-to-chatz) before using these
same-origin endpoints. The session determines the owner. For each POST or
PATCH, send the `X-CSRF-Token` from `GET /auth/login`. The browser supplies
the session cookie and `Origin`. Use `Content-Type: application/json` for
nonempty bodies. The request body limit is 4 KiB except for message submission.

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

## Send a message

Send a fresh `Idempotency-Key` with `POST /api/conversations/{id}/messages`.
Use the selected branch ID and its latest `headMessageId`. On an empty branch,
include `expectedHeadId` with a JSON null value.

```json
{
  "branchId": "brn_Q5mW3pR2xvN3bXY1",
  "expectedHeadId": null,
  "clientMessageId": "draft-1",
  "text": "Where can I take the train from Madrid?"
}
```

Use a unique `clientMessageId` per message in the conversation to match a
local draft to its saved message. The key and client ID each accept 1–256
bytes. Text must contain non-whitespace characters and fit in 64 KiB of
decoded UTF-8. The JSON body can be up to 512 KiB to accommodate escaping.
The only optional field is `turnId`. Include it for a follow-up to a running
turn on this branch. The server rejects extra fields, including history,
tools and model settings.

The server returns `202` after saving the queued text and receipt in PostgreSQL,
even if Temporal and the worker are offline.

```json
{
  "messageId": "msg_Yu7V1Q3yRg56Wm8T",
  "commandId": "cmd_Va8nZ2we4qJ7Ky9P",
  "commandSeq": "1"
}
```

The message ID is reserved until the worker adds the message to the transcript.
The first prompt can name an untitled chat. Manual titles take precedence.
Until admission, the snapshot includes the prompt in `queuedInputs`.
Admission moves the same message ID to `messages`. The agent handles
each message in its own turn. Steering within a turn is planned separately.

If the head changed, reload the branch on `409`. A follow-up can still be
accepted when the observed turn's answer directly follows the expected head.
If the turn has finished, the follow-up queues separately.

## Withdraw queued input

Send `POST /api/conversations/{id}/commands/{commandId}/cancel` using the
send receipt's command ID, a new `Idempotency-Key` and an empty body or `{}`.
Success returns `204`. If the worker has already added the message to a turn,
the response is `409` with `{"error":"input_admitted","turnId":"trn_Va8nZ2we4qJ7Ky9P"}`.
The turn continues.

For both operations, retry a lost response with the original key and input.
The server replays the result, even for a send that was later withdrawn.
Reusing a key for a different request in the same conversation returns `409`.

## Retry a turn

Send `POST /api/conversations/{id}/turns/{turnId}/retry` with a new
`Idempotency-Key` and an empty body or `{}`. Use the ID of a terminal turn
(`failed`, `interrupted`, `cancelled` or `complete`). The server returns
`202` once the retry is queued. The receipt identifies the **new** turn
and its destination branch.

```json
{
  "commandId": "cmd_Va8nZ2we4qJ7Ky9P",
  "commandSeq": "2",
  "turnId": "trn_x7Cq5Gm2L9paB4Vr",
  "branchId": "brn_Q5mW3pR8tH2zN6kL"
}
```

Use the same key and original URL to recover a lost receipt. The server
returns the same IDs without starting another turn. A running or stopping
source turn returns `409`, as does a different key while a retry of that
turn is queued, running or stopping.

The server reuses the saved input. For a saved answer, including a partial
answer, the new branch starts at the answer's parent. The original branch
keeps the answer. If no answer was saved, the retry uses the latest
applicable user instruction or the turn's input head. The retry reuses
an unchanged branch after a lost preview. If the branch advanced or has
earlier work that could advance it, the retry forks at that input.
No second copy of the prompt is appended.

Read `GET /api/conversations/{id}?branch={branchId}` using the returned ID
in the initiating tab. The retry leaves `lastBranchId` and other tabs'
selections unchanged.

## List and resume

- `GET /api/conversations?limit=30` returns active chats. Set `archived=true`
  to list archived chats separately. The page size defaults to 30 and accepts
  1–100. Results are ordered by descending activity time, then descending ID.
- The response has `conversations` and `nextCursor`. Send the opaque cursor as
  `after` on the next request, keeping the same archive filter. A null cursor
  ends the list. Each summary includes `id`, `title`, `titleSource`,
  `lastActivityAt`, `archivedAt`, `revision` and `lastBranchId`.
  `status` shows `archived`, an active `running` or `stopping` turn,
  `queued` input or retry, the latest terminal state or `idle`, in that order.
  `unread` is true if any branch has unseen saved changes.
  `unreadBranchId` links to the most recently changed unseen branch
  and is null when all have been seen.
  `lastActiveBranchId` identifies the branch with the latest saved event
  even after that event has been read. It is null before the first event.
  The sidebar opens `unreadBranchId` first, then `lastActiveBranchId`,
  falling back to the saved preference in `lastBranchId`.
- `GET /api/conversations/{id}` resumes the saved branch. Add `?branch={branchId}`
  for a specific tab without changing the saved selection. The response contains
  the `conversation` summary, selected `branchId`, all `branches`, the selected
  `messages` from oldest to newest, `queuedInputs`, `turn` and the saved
  conversation version `through`. These come from one database snapshot.
- Each branch has `id`, `headMessageId`, `revision`, `lastEventSeq` and
  `seenThrough`. An empty branch has a null head and an empty message list.
  Each message has `id`, `originBranchId`, `parentId`, `role`, `content`,
  `disposition`, `createdAt` and nullable `turnId` and `clientMessageId`.
  The first message has a null parent.
- `queuedInputs` lists the selected branch's pending sends in command
  order. Each entry has `commandId`, `commandSeq`, `messageId`,
  `clientMessageId`, `branchId`, nullable `targetTurnId`, `content` and
  `createdAt`. Match a local echo by ID to avoid displaying it twice.
- `retryQueued` is present and true while a retry awaits admission on the
  selected branch. Its prompt is already in `messages`, so there is no
  corresponding entry in `queuedInputs`.
- `turn` describes the selected branch's active or latest turn. It is
  null until the first admission. Fields are `id`, `branchId`,
  `inputHeadId`, `state`, optional safe failure `reason`, `startedAt`
  and nullable `endedAt`. Terminal states are `complete`, `cancelled`,
  `failed` and `interrupted`.

## Follow live answers

1. Load the snapshot first. A running turn may include a provisional
   `draft` with `branchId`, `turnId`, `parentId`, `messageId`,
   `generationId`, `text` and its own `streamCursor`. A saved message
   always replaces the preview. The top-level `streamCursor` includes
   subsequent status hints. Use that cursor to attach, including `0-0`
   for a new stream. If absent, show saved state and poll with backoff.
2. Open `GET /api/conversations/{id}/events?after={streamCursor}`
   using a same-origin EventSource. Each tab reads independently. On
   reconnect the browser's `Last-Event-ID` takes precedence over the
   original URL. Reuse a cursor only with the matching local view.
3. Read the [versioned frames](previews.md#consuming-updates) from
   `agui` and `chatz` events. Each SSE ID is a Redis cursor. Ignore
   duplicate IDs. Replace a draft when its generation changes or when
   a `TEXT_RESET` supplies the whole text. Discard an unmatched delta
   and reload the snapshot.
4. A transport `reset` event clears the SSE ID and closes the stream.
   This happens when the cursor is missing, stale or unusable, including
   after Redis loss. Call `source.close()` in the reset listener to
   prevent automatic reconnect with the original URL. Refresh saved
   state before opening a new stream.
5. Refresh on terminal events, on focus and periodically while waiting
   for a result. The final hint can be lost. Close the subscription when
   navigating away. Neither attaching nor closing submits a command,
   acknowledges messages or cancels the worker.

The API checks the session and conversation on every attachment. It
[rechecks access](local-identity.md) every five seconds and closes on
expiry, logout, revocation, archive, deletion or failed verification.
Reads and reconnects leave idle expiry unchanged. Archived snapshots
are readable without live data. The stream returns `409` for an archived
conversation and `503` with `previews_unavailable` if Redis is unconfigured.

When all [viewer slots](clients.md#command-delivery) are occupied, the API
returns `503` with `{"error":"stream_capacity"}` and `Retry-After: 5` before
opening the stream. The current snapshot and cursor remain usable. Wait
at least five seconds before retrying and back off on repeated failures.
Native EventSource hides HTTP error details, so apply the same backoff
when a connection fails to open.

The API flushes an initial retry interval, sends a keepalive comment
after ten quiet seconds and disables proxy buffering. Each viewer holds
at most one page of 32 events with a three-second write deadline. A slow
viewer can reconnect without delaying other viewers.

## Rename and acknowledge

Revisions and read markers are decimal strings so JavaScript can preserve
the full database value. Send them back as strings.

| Request | Example body | Result |
| --- | --- | --- |
| `PATCH /api/conversations/{id}` | `{"revision":"0","title":"Summer trip"}` | `204` on success. Use the conversation revision from the summary. Reload on conflict. |
| `POST /api/conversations/{id}/seen` | `{"branchId":"brn_Q5mW3pR2xvN3bXY1","through":"0"}` | `200` with `{"seenThrough":"0"}`. Acknowledgements never move backward or exceed the selected branch's latest saved change. |

Acknowledge only after the user views the branch. Fetching a snapshot leaves
read markers unchanged. These endpoints start no workflows or model calls.
Only `through` represents saved changes. Never pass a Redis cursor to `/seen`.

## Errors

Errors contain an `error` code. Expect `401` for a missing or expired
session, `403` for an invalid origin or CSRF proof, `404` for an inaccessible
resource, `409` for stale or conflicting state (including writes to an archived queue),
`422` for malformed input and `503` for an unavailable dependency.
