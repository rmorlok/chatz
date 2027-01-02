# 2. Conversations and streaming

[Design index](../../README.md#design) · [Architecture](01-architecture.md) · [Agent execution](03-agent-execution.md)

**Proposed design.** A session in the sidebar is a **conversation**. A login session authorizes a browser. A browser subscription observes a conversation. None of those lifetimes depend on a particular model call or HTTP connection.

The first demo implements private conversations, one visible branch, durable follow-ups, Stop, Retry and reconnect. Preserve the graph from the first migration so a retry never destroys the previous answer. General branch navigation, editing, schedules, approvals, generated layouts and user uploads can ship later.

## Invariants and identities

1. One user owns a conversation and every descendant. The server always checks ownership through a live conversation. Knowing a resource ID, Workflow ID, stream cursor or object key grants no access.
2. A conversation has one Temporal Workflow ID, `conversation/<conversation_id>`, and one execution slot shared by all branches. Only one task can run. A task that waits for a timer or a person releases the slot.
3. A branch is a named head of an immutable message graph. Its ancestry supplies context. Switching branches changes a viewer's selection without moving work. A task always belongs to its original branch.
4. A task can span several turns. Temporal owns task order, steps and retries. Postgres records the visible turn and saved messages. A turn can contain several assistant messages when the user steers.
5. `command_seq` orders accepted commands. Parent links order the transcript. `event_seq` is a version of saved conversation state for snapshots and read markers. Redis supplies an independent, temporary cursor for the live stream.
6. Give each Chatz resource a stable, case-sensitive ID. Its prefix identifies the resource type. The random suffix carries no ordering or ownership information.

```mermaid
erDiagram
    USER ||--o{ CONVERSATION : owns
    CONVERSATION ||--|{ BRANCH : contains
    CONVERSATION ||--o{ MESSAGE : records
    MESSAGE o|--o{ MESSAGE : precedes
    BRANCH ||--o{ TURN : hosts
    TURN o|--o{ MESSAGE : groups
    CONVERSATION ||--o{ COMMAND : accepts
    COMMAND ||--o| PENDING_INPUT : queues
    BRANCH ||--o{ PENDING_INPUT : receives
```

## Resource IDs

Follow [AuthProxy's `apid` generator](https://github.com/rmorlok/authproxy/blob/1131808d/internal/apid/apid.go). Each ID consists of a lowercase type prefix ending in `_` and **16 random base62 characters** from `0-9A-Za-z`. For example, `cnv_7Ks9mPqR2xvN3bXY` identifies a conversation. Keep the complete string unchanged across Go, JSON, URLs, PostgreSQL, Redis and Temporal.

| Resource | Prefix |
| --- | --- |
| User, identity, invitation | `usr_`, `idn_`, `inv_` |
| Login transaction, browser session | `lgn_`, `sess_` |
| Conversation, branch, message, response | `cnv_`, `brn_`, `msg_`, `rsp_` |
| Task, turn, step, attempt | `tsk_`, `trn_`, `stp_`, `att_` |
| Command, event | `cmd_`, `evt_` |
| Schedule, human request, decision, stored object | `sch_`, `hri_`, `dec_`, `obj_` |

Implement a Chatz-local `internal/id` package with a string-backed `ID`, registered prefix constants, `New`, `Parse` and `ValidatePrefix`. AuthProxy's package is internal to its Go module. Draw each suffix character uniformly with `crypto/rand`. Generate IDs in the API, CLI or activities and reuse the committed IDs on idempotent retries. Validate the expected prefix and exact suffix shape at input boundaries. A message endpoint, for example, accepts `^msg_[0-9A-Za-z]{16}$` for a message ID.

Prefixes also apply to transient resources. A workflow task, a model step or a Redis draft needs no corresponding SQL table. Represent database sequences as decimal strings on the wire. Treat Redis cursors as opaque strings. Client correlation keys and deterministic operation keys retain their existing semantics. Preserve external identifiers such as OIDC subjects, AuthProxy actor IDs and Temporal Run IDs verbatim. Generate session and invitation secrets independently of their public row IDs.

## PostgreSQL model

Store resource primary and foreign keys as `text COLLATE "C"` with case-sensitive comparisons. Use `sql.Scanner` and `driver.Valuer` to round-trip IDs. Map the empty Go ID to SQL `NULL` for optional references and reject it for required IDs. Use `timestamptz` in UTC, `bigint` for counters and versioned `jsonb` for structured data.

These logical migrations omit common `id`, `created_at` and mutable-row `updated_at` columns where obvious. Give each row a primary key. Add composite foreign keys through `(conversation_id, id)` for child references, including heads, parents, messages and turns. This prevents attaching content from a different conversation. Check the current turn and branch before committing a result.

### Accounts and access

| Relation | Important fields and constraints |
| --- | --- |
| `users` | `display_name, email, disabled_at, access_epoch`. Increment the epoch on revocation. An email is display and invitation data |
| `identities` | `user_id, issuer, subject, last_login_at`. Unique `(issuer, subject)`. Only the invitation flow can establish a binding |
| `invitations` | `email, token_digest UNIQUE, expires_at, consumed_at, consumed_by, revoked_at`. Redeem exactly once using a conditional update inside the user creation transaction |
| `login_transactions` | `state_digest UNIQUE, browser_binding_digest, nonce, protected_verifier, invite_id, return_path, expires_at, used_at`. Short-lived, encrypted where secret, discarded after use or timeout |
| `sessions` | `user_id, token_digest UNIQUE, access_epoch, idle_expires_at, expires_at, revoked_at`. Reject a stale epoch or disabled user even if a session has time remaining |

Implement the [login protocol](01-architecture.md#invitations-and-browser-login) before serving any chat endpoint. Logging out invalidates the session. Disabling a user creates an immediate access barrier and a durable request to suspend each affected workflow. A new login cannot lift that barrier.

### Conversations and content

| Relation | Important fields and constraints |
| --- | --- |
| `conversations` | `owner_id, creation_key, creation_hash, title, title_source, last_activity_at, archived_at, deleted_at, revision, command_seq, applied_through, event_seq, execution_epoch`. Unique `(owner_id, creation_key)`. Initialize counters to zero. `applied_through <= command_seq` |
| `branches` | `conversation_id, forked_from_id, fork_point_message_id, head_message_id, revision, last_event_seq`. Initial empty branch has a null head. Use a nullable head FK to bootstrap it |
| `messages` | `conversation_id, origin_branch_id, parent_id, role, content, disposition, turn_id, source_response_id, client_message_id`. One immutable row per committed user or assistant message. Roots have no parent. Optional source response and client message IDs are correlation keys unique within the conversation |
| `pending_inputs` | `conversation_id, command_seq, message_id, branch_id, target_turn_id, expected_head_id, content, disposition`. Reserve a message ID on acceptance. Resolve its parent when admitted. Remove the pending payload after promotion or cancellation |
| `conversation_views` | `user_id, conversation_id, last_branch_id`. An explicit URL selection wins over this preference. Keep tab-local selection independent |
| `branch_views` | Primary key `(user_id, conversation_id, branch_id)`. `seen_through` records the latest saved change explicitly viewed on that branch. A connection's delivery cursor cannot acknowledge an unread branch |

A new conversation and its empty branch commit together. No workflow runs until the first message. Derive the initial title locally from the first prompt's first meaningful line, strip formatting and truncate safely. A user rename sets `title_source=manual` and takes precedence. This avoids a second paid call for the title.

List active and archived conversations separately. Keyset-page by `(last_activity_at DESC, id DESC)` with corresponding partial indexes on `owner_id` and visibility. Advance activity on meaningful input and answers, never per token. Use turn state, queued inputs and later open approvals to show progress. Mark a completion unread until a viewer actually acknowledges it. Refresh the sidebar on focus, terminal events and a lightweight conditional list poll for other conversations.

Sidebar links prioritize the latest unseen branch. Once all branches have been read, resume the branch with the greatest positive `last_event_seq` so the user can reopen a retry and its follow-ups. Pass the branch in the URL when it differs from the saved preference. Reading a branch leaves the saved preference and other tabs' selections unchanged.

### Execution and delivery

Migration 4 adds four tables. Use a database record when a user needs the result after the browser, activity or Redis restarts.

| Relation | Important fields and constraints |
| --- | --- |
| `turns` | `conversation_id, branch_id, input_head_id, state, started_at, ended_at, reason`. One visible run, identified by `trn_`. A partial unique index allows one running or stopping turn per conversation across branches. The running row identifies the current turn |
| `conversation_commands` | Primary key `(conversation_id, command_seq)`. `command_id, idempotency_key, request_hash, kind, target_ids, receipt, disposition, applied_at, next_delivery_at, lease_until`. Unique command ID and idempotency key per conversation. A receipt survives workflow downtime and HTTP retries |
| `pending_inputs` | One queued user message per command, as described above. Store text only while waiting for admission or withdrawal |
| `cleanup_jobs` | One row per deleted conversation with `phase, object_prefix, next_attempt_at, last_error_code`. Retain the job until external cleanup finishes even after removing the conversation row |

Keep `messages.turn_id` optional for existing history. Use it to associate promoted user instructions and saved assistant segments with the turn on their original branch. The assistant's reserved `msg_` ID stays stable through retries of that segment. A message can be saved without recording a provider request. Keep retry decisions, call counts, deadlines and backoff in the activity or workflow.

At a durable boundary, lock the enabled owner for share, then the conversation, branch and relevant turn for update. Check access and execution epochs and expected head before saving an answer. A revocation takes the conflicting owner lock. Separate conversations can progress concurrently. After access closes, restrict changes to cancellation and cleanup. Keep network calls outside SQL transactions. See the [shared SQL conventions](01-architecture.md#implementation-conventions).

Advance `event_seq` and the affected `branches.last_event_seq` alongside meaningful changes such as a saved answer or terminal status. These counters support unread markers. Text chunks, retries and live presence never change them. The SQL work for an answer is independent of how many chunks the provider sends.

### Later migrations

- `human_requests(task_id, branch_id, turn_id, version, kind, schema, proposal_ref, expires_at, status, decision_ref)` and append-only decisions. One resolution per request version. Revalidate the expected proposal before accepting input.
- `schedules(owner_id, conversation_id, branch_id, version, timezone, spec, enabled, temporal_id, suspended_at)` and `occurrences(schedule_id, scheduled_for, task_id, status)`. Unique nominal UTC occurrence per schedule. One-shots use persisted deadlines. Track an activation interval so a late tick from an archived period stays suppressed after restore.
- `activity_views(branch_id, turn_id, message_id, catalog_version, content, last_event_seq)` stores the latest validated component snapshot. `objects(owner_id, conversation_id, key, media_type, size, checksum, state)` owns private blob references. Keep large object bytes outside events and Temporal. Stage uploads, promote on commit, and sweep unreferenced objects.
- `context_summaries(branch_id, through_message_id, prompt_version, summary_ref)` optionally compresses a verified prefix of one ancestry. Keep original messages. Never apply a summary beyond a fork point or carry it across conversations.

## Branches and model context

```mermaid
flowchart LR
    U1["U1 · First prompt"] --> A1["A1 · First answer"]
    A1 --> U2["U2 · Original follow-up"]
    U2 --> A2["A2 · Branch A head"]
    A1 --> U3["U3 · Edited follow-up"]
    U3 --> A3["A3 · Branch B head"]
    U2 --> A4["A4 · Regenerated answer on C"]
```

Appending inserts a fresh message whose parent equals the current head, then conditionally advances that head and revision in the same transaction. Only existing ancestors can be parents. No in-place edits of content or parent IDs. Serialize concurrent commands and reject a stale explicit fork point or revision with `409` and the current head.

- **Edit U2** creates B at A1 and appends U3. **Regenerate A2** creates C at U2 and generates A4. A remains intact. A retry of a saved partial answer follows the same fork rule. If only provisional text was shown, start a new turn from the unchanged input. A minimal Retry action can select its new branch before the complete branch picker ships.
- **Context** walks from the turn's chosen head to the root, orders those ancestors oldest first and adds the versioned system prompt. Include a user-stopped partial answer with an interrupted marker. A failed prefix remains visible on its original path. Exclude the saved partial answer from the retry request. Exclude inspector data, UI activity, other branches, other conversations and secret metadata.
- **Long context** reserves output capacity first. Start with a bounded history of complete exchanges and indicate any omitted context to the user. Reject an oversized latest input explicitly. A later summarization step can replace older context. No account-level memory.
- **Deferred work** stays on the originating conversation and branch. At resumption, read the latest head of that branch, re-evaluate stale plans and append using a head check. Never move work to the branch that happens to be open on the screen.

## HTTP contract

All routes below use the authenticated Chatz origin and an `/api` prefix. Commands carry a client-generated `Idempotency-Key`. Store the request fingerprint and receipt. The same key with different input returns `409`. For create, scope the key to the owner before a conversation ID exists. Scope subsequent commands to the owner and conversation. Check current access before replaying any receipt.

| Request | Result |
| --- | --- |
| `POST /conversations` | `201` with conversation and empty branch IDs. Use a unique owner-scoped creation key |
| `GET /conversations?archived=false&after=…` | Owned sidebar summaries and next cursor |
| `GET /conversations/{id}?branch=…` | Saved heads, selected ancestry, queued inputs, current turn and `through` version. Optionally include a matching Redis draft and `streamCursor` |
| `PATCH /conversations/{id}` | Version-checked title change |
| `POST /conversations/{id}/messages` | Submit `branchId`, `expectedHeadId`, a client message ID, text and optional observed `turnId`. Return `202` with the reserved message ID, command ID and sequence |
| `POST /conversations/{id}/turns/{turnId}/stop` | Target the specific active turn. Return stopping or the existing terminal state. A stale request never cancels another turn |
| `POST /conversations/{id}/turns/{turnId}/retry` | Retry from the saved input of the affected segment. Fork if an answer was saved or the branch has since advanced. Reuse the receipt on repeated requests |
| `POST /conversations/{id}/commands/{commandId}/cancel` | Withdraw a queued input using a conditional pending-to-cancelled transition. If admission won the race, return `409` with the turn ID. Never implicitly stop it |
| `GET /conversations/{id}/events?after=…` | Follow the best-effort live stream via SSE using the Redis cursor. Starting a subscription produces no workflow command |
| `POST /conversations/{id}/seen` | Advance the specified branch's `seen_through` monotonically, up to the last saved change on that branch |
| `POST /conversations/{id}/archive` or `POST /conversations/{id}/unarchive` | Commit the visibility and suspension gate immediately. Report asynchronous settling status separately |
| `DELETE /conversations/{id}` | Hide immediately and enqueue cleanup. Return `202`. Subsequent reads behave as missing |

Reject unauthenticated access with `401`. Return `404` for inaccessible resources, `409` for a conflicting state, and `422` for malformed domain input. Expose typed, sanitized errors. Validate all content size, schema and role constraints. Derive identity, ownership and capabilities exclusively from the authenticated session and stored policy. Build agent input from stored messages, accepting no user-supplied assistant transcript, system prompt, model selection or tools.

### Command ordering and races

1. In one transaction authorize the owner, lock the conversation, deduplicate and validate the target. Advance `command_seq`, store the command receipt and reserve any queued input. Return the receipt after commit. A queued-status notification to Redis is optional.
2. A worker leases due commands and wakes the coordinator with [Signal-With-Start](https://docs.temporal.io/develop/go/workflows/message-passing). Coalesce notifications, retry missed wake-ups and fetch commands after `applied_through` in order. Commit dispositions and advance the cursor with the resulting state. Moving a command into the pending queue can precede its admission to a turn.
3. If idle, promote the input to a user message and start a task. During an interactive round on the same branch, reserve a follow-up as steering. Display it as queued. Seal the current assistant segment, then append the accepted instructions in sequence before any next model call or action. A follow-up reaching the lock after the turn closes starts a new turn. Permit that specific race when the observed turn produced the new head and no unrelated append intervened. Otherwise surface a conflict.
4. Input for another branch starts a separate queued task. Interactive input arriving during background work preempts it at the next safe step boundary. Never insert a user's new text into an unrelated task's model request.
5. Stop bypasses normal queuing. Check the targeted turn and set it to `stopping` in the command transaction. Return an existing terminal result if completion won first. Stop prevents further normal saves and new steps. Cancel the activity and save any available prefix once during settlement if access permits. Keep unconsumed user instructions queued and cancellable.

## Stream and recovery protocol

See the [Go publisher contract and shared JSON fixtures](../previews.md) for the implemented subset.

Use [AG-UI 1.0 lifecycle and message events](https://docs.ag-ui.com/spec/1.0/events/lifecycle) inside a versioned Chatz transport. `threadId = branch_id` prevents a branch switch from merging incompatible histories. `runId = turn_id` survives a worker retry. `messageId` stays stable from the first delta to the final immutable message. Temporal Run IDs never appear in that mapping.

The [standard POST/SSE binding](https://docs.ag-ui.com/spec/1.0/basic/transports/http-sse) cannot re-enter a broken run. Chatz separates command acceptance and attachment. The React adapter unwraps AG-UI payloads, handles Chatz lifecycle changes itself, and restores open spans from a snapshot before applying additional deltas. An arbitrary AG-UI HTTP client requires this adapter.

### Live previews in Redis

```mermaid
sequenceDiagram
    participant A as Model activity
    participant DB as PostgreSQL
    participant R as Redis
    participant API as API
    participant UI as Browser
    A->>DB: Read authorized turn and history
    loop While generating
        A->>A: Append text to memory
        A-->>R: Send live deltas and refresh expiring draft
        R-->>API: Bounded stream
        API-->>UI: SSE preview
    end
    A->>DB: Save one assistant message and advance branch head
    A-->>R: Notify viewers and expire matching draft
    UI->>API: Reconnect or refresh
    API->>DB: Authorize and read saved state
    API->>R: Look up matching draft if still running
    API-->>UI: Saved transcript plus optional preview
```

The activity buffers the answer in memory. Send the first useful text promptly and coalesce later deltas by time or size. No PostgreSQL reads, writes, outbox rows or Temporal signals occur in the text loop. Use two short-lived Redis structures.

| Key | Contents and lifetime |
| --- | --- |
| `chatz:draft:{conversation_id}:<turn_id>` | Latest preview with branch, expected parent, reserved message ID, generation ID, text so far and corresponding stream cursor. Refresh periodically and expire after inactivity |
| `chatz:events:{conversation_id}` | A bounded Redis Stream of AG-UI deltas and Chatz status changes. Use Redis-assigned stream IDs, trim by size and expire idle streams. Each subscriber reads independently |

Use a new generation ID for each restart of a segment. Replace the old draft and reset the preview when the generation changes. Scope updates and cleanup to the matching generation so a late worker cannot clear its successor's draft. A best-effort stream needs no SQL publication relay or transactional coordination with the draft key. Use short timeouts. If Redis is unavailable, continue generating in memory, then save the finished message normally. A Redis outage alone never restarts a model call.

For example, a live SSE frame can look like this.

```text
id: 1740000000000-0
event: agui
data: {"v":1,"branchId":"brn_Q5mW3pR8tH2zN6kL","turnId":"trn_x7Cq5Gm2L9paB4Vr","generationId":"rsp_6bFxYQ8v3PLd0cTm","event":{"type":"TEXT_MESSAGE_CONTENT","messageId":"msg_Zp72M4skWq8v3TNf","delta":"Friday"}}

```

Open a turn with `RUN_STARTED`. Each visible segment uses `TEXT_MESSAGE_START`, `TEXT_MESSAGE_CONTENT` and `TEXT_MESSAGE_END`. Close spans before reporting `RUN_FINISHED` with the outcome or `RUN_ERROR` with a safe code. Chatz frames cover queued input, turn status and refresh hints. Viewers can miss any frame, including the last. Keep inspector details out of the live stream.

An update that never reached Redis leaves no gap in stream cursors. After a failed start or delta, the producer sends a Chatz `TEXT_RESET` with the complete preview before resuming deltas. The adapter opens or replaces the matching generation's text span, even if the original publish succeeded and only its acknowledgement was lost.

### Saving an answer, steering and Stop

Save each completed assistant segment once as an immutable message using the ID reserved in workflow state. Advance the expected head in the same transaction. If a worker loses confirmation, look up the message by ID and verify its turn and branch before repeating work. Competing workers can repeat a model call, but only one can advance the same head. The saved result takes precedence over every draft.

| Boundary | Saved state | What the viewer sees |
| --- | --- | --- |
| Send U1 | Promote U1 and start turn R | One user message and a working indicator |
| U2 arrives during generation | Queue U2 against R | A queued follow-up and a provisional answer |
| First answer finishes | Save A1, promote U2 after it, continue R | U1 → A1 → U2 and a new preview |
| Stop wins during the second answer | Cancel R and save the available A2 prefix as stopped if possible | The partial answer if saved, otherwise stopped status without an empty bubble |
| Send U3 | Append to the last saved head | Only saved text enters future model context |

Saving a segment and ending a turn are separate decisions. Check for unread commands and pending steering before closing the turn. If a worker dies before saving, the replacement can repeat work with a fresh generation ID. It can produce different text. Never combine fragments from different generations. For explicit Retry use the saved segment's parent, or the latest promoted instruction in that turn when no answer was saved for it.

### Best-effort reconnect

1. Authorize every attach and reconnect. Load the transcript, turn and read-marker version from PostgreSQL. Only overlay a draft for the current running turn and branch when its parent matches the head and its message is still absent. The Redis read is independent of the SQL snapshot.
2. Resume via `after=<streamCursor>` or SSE `Last-Event-ID` if the client holds the matching preview. Ignore duplicate frames. A tab switch, disconnect or reconnect never starts work or stops the workflow.
3. On a trimmed stream, missing draft, generation change or inconsistent preview, replace the provisional view with the latest available snapshot. Fall back to saved history plus a working indicator. A draft may rewind or vanish. Do not replay deltas from SQL.
4. Refresh saved state on completion and periodically while waiting so a lost terminal event cannot strand the UI. Recheck authorization on bounded heartbeats independently of chunk rate. Stop delivery on logout, revoked access, archive or deletion. Invalidate previews on visibility changes. Bound slow-reader queues and detach lagging readers.
5. A client may see “Meet on ” before a disconnect, “Meet on Friday” after a successful resume, or just “Working” if Redis was cleared. In every case the saved answer replaces the preview on refresh.

**API integration.** The [SSE guard](../../internal/auth/stream.go) revalidates the session and conversation every five seconds, independently of output. Check both on attachment, honor known expiration deadlines, cancel on invalidation and fail closed on a failed check. Passive checks leave idle expiry unchanged. The [query count test](../../internal/service/events_sql_test.go) verifies that splitting a response into more SSE writes produces no additional SQL queries.

### Schema-driven UI, later

Use [AG-UI activity snapshots and deltas](https://docs.ag-ui.com/spec/1.0/events/activity) with stable message IDs. A versioned [A2UI catalog](https://a2ui.org/concepts/catalogs/) defines the components, permitted properties and actions the agent can compose. Validate operations server-side and map them to registered React components. Disallow executable scripts, raw HTML and arbitrary network actions. Sanitize Markdown and link schemes in the demo as well.

Persist a complete validated surface before accepting patches. Unknown versions or invalid patches request a replacement or show a safe text fallback. Rehydration renders state without replaying actions. Exclude display-only activity from the model transcript. Submit decisions by request ID and version through authorized commands. Test the selected Go encoder and React runtime against pinned fixtures for Stop, interrupt and restoration. A later plugin catalog would require a separate trust decision.

## Retention and cleanup

- Keep live and archived transcripts, branch heads and durable outcomes until the user deletes the conversation. Archive sets `archived_at`, increments `execution_epoch` and suspends the workflow. It never sets `deleted_at`. Unarchive reopens eligibility after the [execution checks](03-agent-execution.md#archive-revoke-and-delete).
- Retain saved messages and command receipts with the conversation. Drafts and live streams expire in Redis. Remove a matching draft after a successful save when possible. A missing draft requires no database repair.
- Delete sets `deleted_at`, increments the epoch, records a deletion command and creates a cleanup job atomically. Filter all reads, attachments and object downloads through `deleted_at IS NULL`. Allow only internal finalization to touch tombstones. The conversation disappears before cleanup starts.
- Cleanup is retryable. Disable schedules and reject late occurrences, cancel and settle outstanding work, close the workflow, remove object versions and Redis keys, then purge dependent SQL rows in batches. Sweep for late Redis writes before completing the job. Treat missing records as already removed. A stale wake-up for an absent ID cannot recreate it.
- No user-facing restore window follows Delete. PostgreSQL backups, closed Temporal histories and provider-side records have independent retention. Keep sensitive bodies out of those histories and document storage policies for operators. Deleting a chat never disconnects an account-level Marketplace connection.

## Acceptance tests

| Exercise | Required result |
| --- | --- |
| Round-trip mixed-case IDs through Go, SQL, JSON and URLs. Submit a wrong prefix, malformed suffix or empty required ID | Preserve case byte for byte. Reject invalid inputs before dispatch |
| Submit the same key concurrently, change its payload, then deliver signals out of order | One receipt for the identical input, a conflict for divergent input, no skipped command |
| Two tabs steer while an answer finishes | Both inputs are visible once, ordered at the correct boundary. No second active turn |
| Reconnect mid-answer with Redis available, then trim the stream or flush Redis | Resume the current preview when possible. After loss, show saved history and reconcile on completion. The reader never triggers generation |
| Stream the same answer in 1 and 1,000 chunks | Same number of transcript writes. No SQL reads or writes from the text loop |
| Kill a worker mid-answer | Rework is allowed. Replace provisional text and save at most one message per segment |
| Race Stop against a final save, with and without a draft | Respect the winning turn outcome. Save available text only if allowed. Late previews cannot replace saved history |
| Retry after a saved partial answer | The new turn forks and the saved answer remains on its original path |
| Archive during a stream, restore after a missed occurrence, then delete with the worker down | Immediate gate, correct resume and skip rules, immediate hiding, eventual idempotent purge |
| Supply another owner's branch ID, event cursor, object reference or inspector URL | No content, state disclosure, command or model call |
| Switch branches while a scheduled task is waiting | Only the original branch advances. Inactive branch events cannot alter the visible answer |
