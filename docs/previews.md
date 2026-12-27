# Assistant previews

The [version 1 fixtures](../internal/preview/testdata/events-v1.json) cover a
successful turn, a cancellation and a failure. Each example is a separate
stream. These are the worker and adapter contracts. Redis transport, browser
attachment and the Temporal model activity are separate implementation steps.

## Producing an answer

1. Before repeating model work, call [`Conversations.AssistantSaved`](../internal/database/assistant.go)
   with the original segment. Return the reserved message ID if the answer
   exists. On an error, stop and recheck the turn before attempting work.
2. Call [`answer.Start`](../internal/answer/generation.go) once per attempt.
   Pass the first useful text to `Append` promptly, then batch later deltas.
   The generation keeps the full text in memory. A nil publisher disables
   previews. Calls have a 100 ms deadline. A failed publication pauses
   further delta attempts for one second while buffering continues.
3. Call `Save` at completion. It [commits the answer](database.md#execution-and-delivery)
   before sending a text end and a refresh. If another generation won, only
   the refresh is sent. A failed save sends neither. The coordinator can
   promote a follow-up and reserve a new segment before closing the run.

## Consuming updates

Implement [`preview.Publisher`](../internal/preview/preview.go) to receive
updates. Route by `ConversationID`. Use `Name` as the SSE event name and
serialize `Data` as the frame body. The transport assigns the cursor. The
routing ID and full draft are excluded from the wire fixture.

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

For a draft, pair the frame IDs with `Draft.ParentID` and `Draft.Text`.
A replacement generation starts with an empty buffer. Discard the old
preview and reset the local text span before consuming replacement deltas.
Only clear a draft when its generation matches the end or segment refresh.
After a gap, use the [snapshot and reconnect rules](design/02-conversations.md#best-effort-reconnect).
Saved messages always take precedence.
