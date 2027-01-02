# Assistant previews

The [version 1 fixtures](../internal/preview/testdata/events-v1.json) cover a
successful turn, a cancellation and a failure. Each example is a separate
stream. The [Temporal activity](agent.md#running-a-model-step) uses the
[Redis transport](../internal/preview/redispreview) when Redis is configured.
The [authorized browser endpoint](conversation-api.md#follow-live-answers)
serves these frames over SSE.

## Producing an answer

1. Before repeating model work, call [`Conversations.AssistantSaved`](../internal/database/assistant.go)
   with the original segment. Return the reserved message ID if the answer
   exists. On an error, stop and recheck the turn before attempting work.
2. Call [`answer.Start`](../internal/answer/generation.go) once per attempt.
   [Consume](../internal/answer/stream.go) passes the first nonempty text
   to `Append` immediately, then batches up to 50 ms or 1 KiB. Individual
   provider deltas stay intact, even when larger than the batch target.
   The generation keeps the full text in memory. A nil publisher disables
   previews. Calls have a 100 ms deadline. A failed publication pauses
   further delta attempts for one second while buffering continues. The
   next eligible update sends a full `TEXT_RESET`. Repeat with the latest
   text until a reset succeeds, then resume deltas.
3. Call `Save` at completion. It [commits the answer](database.md#execution-and-delivery)
   before sending a text end and a refresh. If a gap remains, attempt a
   reset before ending the span. If that fails, skip the end and request
   a refresh. If another generation won, send only the refresh. A failed
   save sends neither.

Admission starts one run for the turn. A send announces the newly promoted
input first. An explicit [Retry](conversation-api.md#retry-a-turn) reuses
the saved instruction and starts a new run without another promotion.
A failed stream requests a refresh of that generation when possible.
The next attempt opens a new span. Only settlement emits the terminal
run event, based on the committed turn state. Live updates are optional
and may be missed or repeated.

## Redis storage

The worker publishes directly through its existing Redis pool. Each
conversation uses one bounded stream. Each running turn can also have
one draft. The braces keep the keys together in a Redis Cluster slot.

| Key | Contents | Limit |
| --- | --- | --- |
| `chatz:events:{cnv_…}` | AG-UI and Chatz frames with Redis-assigned IDs | 512 entries, 128 KiB per encoded frame, expires after 10 idle minutes |
| `chatz:draft:{cnv_…}:trn_…` | Branch, parent, message, generation, text and corresponding cursor | 64 KiB of text, expires after two minutes without a text update |

The [publish script](../internal/preview/redispreview/publish.lua) checks
the generation, appends the frame and uses the returned ID for the draft
in one Redis call. Temporal's schedule time and attempt number let a retry
supersede an older worker even when the old provider opens its stream late.
Routing metadata stays internal. If both keys disappear, Redis loses that
ordering information too. The saved answer always wins on refresh.

Each delta requires the expected generation and prefix length. After a
missed start, lost draft or uncertain write, the worker sends a full reset
before continuing with deltas. A segment end or refresh can remove only
its own generation. A terminal run hint also hides an unfinished preview.
Readers never extend expiry. The Redis transport has no database or
workflow client. The API separately checks access and reloads saved
state on reconnect.

## Consuming updates

The caller owns authorization. After loading the saved conversation, call
`Store.Snapshot` for the selected branch and running turn. Overlay the draft
only if its parent matches the saved head and its message is still absent.
The snapshot cursor includes later status changes and can differ from the
draft cursor. An empty stream starts at `0-0`. If the stream references
a missing or replaced draft, the cursor is empty even when saved state
shows a different turn or no running turn. Show the saved view and wait
for the next periodic snapshot before reattaching.

Call `Store.Read` with the conversation ID and the last delivered cursor.
Each viewer gets up to 32 subsequent frames. A zero wait polls once.
A positive wait uses `XREAD` for up to two seconds and checks the retained
suffix again after waking. Each replay check and snapshot has a 250 ms
deadline. A quiet interval yields an empty batch. On `Batch.Reset`, discard
the provisional view and fetch a new authorized snapshot. Treat Redis
errors as a temporary loss of previews. Neither a cursor nor a read
advances the durable read marker.

Use `Event.Cursor` as the SSE ID, `Name` as the event name and `Data` as
the frame body. The routing ID, attempt order and draft stay off the wire.

| Field | Meaning |
| --- | --- |
| `v` | Chatz envelope version, currently `1` |
| `branchId` | Selected history and AG-UI `threadId` |
| `turnId` | AG-UI `runId`. May be absent before admission |
| `generationId` | Fresh `rsp_` for each attempt at a segment |
| `event.messageId` | Reserved `msg_`, stable across attempts |

`agui` frames carry [AG-UI 1.0 lifecycle](https://docs.ag-ui.com/spec/1.0/events/lifecycle)
and [text events](https://docs.ag-ui.com/spec/1.0/events/text-messages).
Use one run per turn and a text span for each segment. Aggregate optional
usage by provider and model for the run. Omit unknown counts and preserve
reported zeros. `chatz` frames announce queued input, promotion, turn status
and refresh requests. Load saved state on refresh and periodically while
waiting, since any hint may be lost.

On a `chatz` frame with `event.type = TEXT_RESET`, open the assistant span
if the start was missed and replace its contents with `event.text`. Apply
this only to the current message and generation. A timed-out delta may
already be visible, so appending reset text would duplicate the prefix.
Continue appending subsequent AG-UI deltas to the replacement.

For a draft, pair the frame IDs with `Draft.ParentID` and `Draft.Text`.
A replacement generation starts with an empty buffer. Discard the old
preview and reset the local text span before consuming replacement deltas.
Only clear a draft when its generation matches the end or segment refresh.
After a gap, use the [snapshot and reconnect rules](design/02-conversations.md#best-effort-reconnect).
Saved messages always take precedence.

## Testing

The Go CI job runs the integration tests against Redis 7.4.7. With the
local Compose stack running, run the following in Bash. Set the
[test PostgreSQL variables](database.md#testing) as well to include the
lost completion test in `internal/answer`.

```sh
(
  source .local/stack/chatz.env
  export CHATZ_TEST_REDIS_ADDRESS="${CHATZ_REDIS_ADDRESS:-127.0.0.1:16379}"
  export CHATZ_TEST_REDIS_PASSWORD="$CHATZ_REDIS_PASSWORD"
  go test -race -count=1 ./internal/preview/... ./internal/answer ./internal/service
)
```

Each test uses fresh conversation IDs. The lost acknowledgement test
drops one reply on its own connection and leaves other clients running.
