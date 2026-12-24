# 2. Conversations and streaming

[Design index](../../README.md#design) · [Architecture](01-architecture.md) · [Agent execution](03-agent-execution.md)

**Proposed design.** A session in the sidebar is a **conversation**. A login session authorizes a browser. A browser subscription observes a conversation. None of those lifetimes depend on a particular model call or HTTP connection.

The first demo implements private conversations, one visible branch, durable follow-ups, Stop, Retry and reconnect. Preserve the graph from the first migration so a retry never destroys the previous answer. General branch navigation, editing, schedules, approvals, generated layouts and user uploads can ship later.

## Invariants and identities

1. One user owns a conversation and every descendant. The server always checks ownership through a live conversation. Knowing a resource ID, Workflow ID, stream cursor or object key grants no access.
2. A conversation has one Temporal Workflow ID, `conversation/<conversation_id>`, and one execution slot shared by all branches. Only one task can run. A task that waits for a timer or a person releases the slot.
3. A branch is a named head of an immutable message graph. Its ancestry supplies context. Switching branches changes a viewer's selection without moving work. A task always belongs to its original branch.
4. A task can span several turns. A turn runs until completion, a wait, preemption, cancellation or failure. A model step is one LLM round. Its attempts represent retries. The committed prefix of one attempt can never be combined with a replacement attempt.
5. Three orderings serve separate purposes. `command_seq` orders accepted operations, `event_seq` orders observable changes, and parent links order the conversation shown to the model. Timestamps are display metadata.
6. Give each Chatz resource a stable, case-sensitive ID. Its prefix identifies the resource type. The random suffix carries no ordering or ownership information.

```mermaid
erDiagram
    USER ||--o{ CONVERSATION : owns
    CONVERSATION ||--|{ BRANCH : contains
    CONVERSATION ||--o{ MESSAGE : records
    MESSAGE o|--o{ MESSAGE : precedes
    BRANCH ||--o{ TASK : anchors
    TASK ||--o{ TURN : resumes
    TURN ||--o{ STEP : contains
    STEP ||--o{ ATTEMPT : retries
    ATTEMPT ||--o| RESPONSE : streams
    RESPONSE o|--o| MESSAGE : finalizes
    CONVERSATION ||--o{ COMMAND : accepts
    CONVERSATION ||--o{ EVENT : publishes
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

Keep natural and composite keys where specified. Sequence numbers, batch ordinals and stream cursors remain numeric. Client correlation keys and deterministic operation keys retain their existing semantics. Preserve external identifiers such as OIDC subjects, AuthProxy actor IDs and Temporal Run IDs verbatim. Generate session and invitation secrets independently of their public row IDs.

## PostgreSQL model

Store resource primary and foreign keys as `text COLLATE "C"` with case-sensitive comparisons. Use `sql.Scanner` and `driver.Valuer` to round-trip IDs. Map the empty Go ID to SQL `NULL` for optional references and reject it for required IDs. Use `timestamptz` in UTC, `bigint` for counters and versioned `jsonb` for structured data.

These logical migrations omit common `id`, `created_at` and mutable-row `updated_at` columns where obvious. Give each row a primary key. Add composite foreign keys through `(conversation_id, id)` for child references, including heads, parents, tasks, messages and turns. This prevents attaching content from a different conversation. Validate the branch and task association on every transition.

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
| `conversations` | `owner_id, creation_key, creation_hash, title, title_source, last_activity_at, archived_at, deleted_at, revision, command_seq, applied_through, event_seq, execution_epoch, active_turn_id`. Unique `(owner_id, creation_key)`. Initialize counters to zero. `applied_through <= command_seq` |
| `branches` | `conversation_id, forked_from_id, fork_point_message_id, head_message_id, revision`. Initial empty branch has a null head. Use a nullable head FK to bootstrap it |
| `messages` | `conversation_id, origin_branch_id, parent_id, role, content, disposition, turn_id, source_response_id, client_message_id`. One immutable row per committed user or assistant message. Roots have no parent. Unique non-null source response and client message IDs per conversation |
| `pending_inputs` | `conversation_id, command_seq, message_id, branch_id, target_turn_id, expected_head_id, content, disposition`. Reserve a message ID on acceptance. Resolve its parent when admitted. Remove the pending payload after promotion or cancellation |
| `responses` | `conversation_id, attempt_id UNIQUE, message_id, parent_id, status, text_so_far, last_batch, last_event_seq, first_output_at, sealed_at`. A mutable rendering snapshot until sealed. Reserve its final `msg_` ID before streaming |
| `conversation_views` | `user_id, conversation_id, last_branch_id`. An explicit URL selection wins over this preference. Keep tab-local selection independent |
| `branch_views` | Primary key `(user_id, conversation_id, branch_id)`. `seen_through` records the highest event explicitly viewed on that branch. A connection's delivery cursor cannot acknowledge an unread branch |

A new conversation and its empty branch commit together. No workflow runs until the first message. Derive the initial title locally from the first prompt's first meaningful line, strip formatting and truncate safely. A user rename sets `title_source=manual` and takes precedence. This avoids a second paid call for the title.

List active and archived conversations separately. Keyset-page by `(last_activity_at DESC, id DESC)` with corresponding partial indexes on `owner_id` and visibility. Advance activity on meaningful input and answers, never per token. Project running, waiting and latest completion from durable task and turn states. Mark a completion unread until a viewer actually acknowledges it. Refresh the sidebar on focus, terminal events and a lightweight conditional list poll for other conversations. A branch with unseen work links to that branch.

### Execution and delivery

| Relation | Important fields and constraints |
| --- | --- |
| `tasks` | `conversation_id, branch_id, origin, source_task_id, agent_name, agent_version, state, priority, ready_seq, checkpoint_ref, wake_at`. Ready order uses a durable sequence. Preserve wait state separately from conversation suspension |
| `turns` | `conversation_id, branch_id, task_id, input_head_id, current_head_id, agent_version, state, active_step_id, started_at, ended_at, reason`. The full `trn_` ID doubles as the AG-UI run ID |
| `steps` | `conversation_id, turn_id, ordinal, kind, input_head_id, status, active_attempt_id, result_ref`. Unique `(turn_id, ordinal)` |
| `attempts` | `conversation_id, step_id, ordinal, execution_epoch, owner_access_epoch, status, provider_request_id, model, usage, error_code, started_at, ended_at`. Unique `(step_id, ordinal)`. Each new provider call gets a new attempt ID |
| `conversation_commands` | Primary key `(conversation_id, command_seq)`. `command_id, request_hash, kind, target_ids, payload_ref, receipt, disposition, applied_at, next_delivery_at, lease_until, signalled_through`. Unique `(conversation_id, command_id)`. Durable inbox and wake-up outbox |
| `transitions` | Unique `(conversation_id, operation_id)`. Store the committed result IDs and status so an activity retry after a lost acknowledgement can return the same result |
| `conversation_events` | Primary key `(conversation_id, event_seq)`. `event_id, branch_id, turn_id, attempt_id, kind, schema_version, payload, published_at, expires_at`. The same row serves as event and Redis publication outbox |
| `response_batches` | Primary key `(attempt_id, ordinal)`. `content_digest, first_event_seq, last_event_seq`. Deduplicate a batch even when it creates multiple events |
| `cleanup_jobs` | Unique `conversation_id`, `phase, object_prefix, next_attempt_at, last_error_code`. Survives deletion of the conversation row until cleanup is complete |

Enforce execution ownership in PostgreSQL as well as in the workflow. Illustrative migration fragments follow.

```sql
CREATE UNIQUE INDEX one_active_turn
    ON turns (conversation_id)
    WHERE state IN ('running', 'stopping');

CREATE UNIQUE INDEX one_live_attempt
    ON attempts (step_id)
    WHERE status IN ('claimed', 'streaming');

CREATE INDEX inbox_pending
    ON conversation_commands (next_delivery_at, conversation_id, command_seq)
    WHERE applied_at IS NULL;

CREATE INDEX events_unpublished
    ON conversation_events (conversation_id, event_seq)
    WHERE published_at IS NULL;
```

Use a stable lock order for access and chat writes. Check the enabled owner under a shared row lock, then lock the conversation, then the affected branch and execution rows. A revocation takes the conflicting owner lock. Distinct conversations can still write concurrently. A separate internal path can settle cancellation, seal existing prefixes, suspend work or purge data for disabled owners and archived or deleted conversations. It cannot admit new work or extend generated content. Do not hold these transactions open during network calls. Use the [shared SQL conventions](01-architecture.md#implementation-conventions) for all repositories.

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

- **Edit U2** creates B at A1 and appends U3. **Regenerate A2** creates C at U2 and generates A4. A remains intact. A retry of a failed answer with a visible prefix uses this same fork rule. With no output, start a new turn from the unchanged input. A minimal Retry action can select its new branch before the complete branch picker ships.
- **Context** walks from the turn's chosen head to the root, orders those ancestors oldest first and adds the versioned system prompt. Include a user-stopped partial answer with an interrupted marker. A failed prefix remains visible on its original path. Exclude that failed attempt from the retry request. Exclude inspector data, UI activity, other branches, other conversations and secret metadata.
- **Long context** reserves output capacity first. Start with a bounded history of complete exchanges and indicate any omitted context to the user. Reject an oversized latest input explicitly. A later summarization step can replace older context. No account-level memory.
- **Deferred work** stays on the originating conversation and branch. At resumption, read the latest head of that branch, re-evaluate stale plans and append using a head check. Never move work to the branch that happens to be open on the screen.

## HTTP contract

All routes below use the authenticated Chatz origin and an `/api` prefix. Commands carry a client-generated `Idempotency-Key`. Store the request fingerprint and receipt. The same key with different input returns `409`. For create, scope the key to the owner before a conversation ID exists. Scope subsequent commands to the owner and conversation. Check current access before replaying any receipt.

| Request | Result |
| --- | --- |
| `POST /conversations` | `201` with conversation and empty branch IDs. Use a unique owner-scoped creation key |
| `GET /conversations?archived=false&after=…` | Owned sidebar summaries and next cursor |
| `GET /conversations/{id}?branch=…` | Consistent snapshot with heads, selected ancestry, queued inputs, open response, task states, active turn and `through` event sequence |
| `PATCH /conversations/{id}` | Version-checked title change |
| `POST /conversations/{id}/messages` | Submit `branchId`, `expectedHeadId`, a client message ID, text and optional observed `turnId`. Return `202` with the reserved message ID, command ID and sequence |
| `POST /conversations/{id}/turns/{turnId}/stop` | Target the expected active generation. Return stopping or the existing terminal state. A stale request never cancels another turn |
| `POST /conversations/{id}/turns/{turnId}/retry` | Retry a terminal turn from its last model step's input head, even when there is no assistant message. Fork if output was visible or the branch has since advanced. Reuse the receipt on repeated requests |
| `POST /conversations/{id}/commands/{commandId}/cancel` | Withdraw a queued input using a conditional pending-to-cancelled transition. If admission won the race, return `409` with the turn ID. Never implicitly stop it |
| `GET /conversations/{id}/events?after=…` | Follow a conversation's committed events via SSE. Starting a subscription produces no workflow command |
| `POST /conversations/{id}/seen` | Advance the specified branch's `seen_through` monotonically, up to a committed sequence on that branch |
| `POST /conversations/{id}/archive` or `POST /conversations/{id}/unarchive` | Commit the visibility and suspension gate immediately. Report asynchronous settling status separately |
| `DELETE /conversations/{id}` | Hide immediately and enqueue cleanup. Return `202`. Subsequent reads behave as missing |

Reject unauthenticated access with `401`. Return `404` for inaccessible resources, `409` for a conflicting state, and `422` for malformed domain input. Expose typed, sanitized errors. Validate all content size, schema and role constraints. Derive identity, ownership and capabilities exclusively from the authenticated session and stored policy. Build agent input from stored messages, accepting no user-supplied assistant transcript, system prompt, model selection or tools.

### Command ordering and races

1. In one transaction lock the live owner and conversation, deduplicate, validate branch and target IDs, increment `command_seq`, store the pending input and command, and append a queued-status event. Make receipt and sequence visible on commit. Use transactional counters so a rolled-back write does not create a gap.
2. A worker claims due notifications with a short lease. Deliver `commands_available` using [Signal-With-Start](https://docs.temporal.io/develop/go/workflows/message-passing) and record the high-water mark notified. Delivery is at least once. Retry lost acknowledgements and redrive a stalled inbox. The workflow fetches all committed commands after `applied_through`, even when a later notification arrived first. Mark terminal dispositions and advance the cursor contiguously. A command may be applied to a pending queue before it is admitted to a turn.
3. If idle, promote the input to a user message and start a task. During an interactive round on the same branch, reserve a follow-up as steering. Display it as queued. Seal the current assistant segment, then append the accepted instructions in sequence before any next model call or action. A follow-up reaching the lock after the turn closes starts a new turn. Permit that specific race when the observed turn produced the new head and no unrelated append intervened. Otherwise surface a conflict.
4. Input for another branch starts a separate queued task. Interactive input arriving during background work preempts it at the next safe step boundary. Never insert a user's new text into an unrelated task's model request.
5. Stop bypasses normal queuing. Check the target turn and expected active attempt when present, set `stopping` and revoke its write permission in the command transaction. Between steps, Stop still closes the specified turn and prevents another step from starting. If a terminal turn commit won the lock first, return that outcome without changing it. Cancellation then settles in Temporal. Keep the prefix, mark it stopped and make it model-visible. With no text, show status without an empty assistant bubble. Unconsumed user instructions remain queued as a subsequent turn, visibly cancellable before dispatch.

## Stream and recovery protocol

Use [AG-UI 1.0 lifecycle and message events](https://docs.ag-ui.com/spec/1.0/events/lifecycle) inside a versioned Chatz transport. `threadId = branch_id` prevents a branch switch from merging incompatible histories. `runId = turn_id` survives a worker retry. `messageId` stays stable from the first delta to the final immutable message. Temporal Run IDs never appear in that mapping.

The [standard POST/SSE binding](https://docs.ag-ui.com/spec/1.0/basic/transports/http-sse) cannot re-enter a broken run. Chatz separates command acceptance and attachment. The React adapter unwraps AG-UI payloads, handles Chatz lifecycle changes itself, and restores open spans from a snapshot before applying additional deltas. An arbitrary AG-UI HTTP client requires this adapter.

### Worked example of steering and Stop

| Boundary | Durable effect | What the viewer sees |
| --- | --- | --- |
| Send U1 | Promote the input on branch A. Start task T and turn R, then claim step 1 | One user bubble and a working indicator |
| U2 arrives during step 1 | Queue U2 against R. Leave the model request unchanged | A queued follow-up alongside the streaming answer |
| Step 1 finishes | Seal A1, promote U2 as its child, then claim step 2 from that head | U1 → A1 → U2, and a new assistant segment in R |
| Stop wins during step 2 | Fence its attempt, seal the committed A2 prefix, close R once | U1 → A1 → U2 → A2 (stopped) |
| Send U3 | Use A2 as parent and include its stopped prefix in the next turn's context | The user can continue the thought without losing visible text |

### One commit before publication

```mermaid
sequenceDiagram
    participant A as Streaming activity
    participant DB as PostgreSQL
    participant R as Worker relay
    participant S as Redis Stream
    participant API as API
    participant UI as Browser
    A->>DB: Check attempt, append batch and update snapshot
    DB-->>A: Committed event sequence
    R->>DB: Claim next unpublished events
    R->>S: XADD with explicit sequence
    R->>DB: Mark publication after acknowledgement
    UI->>API: Load branch snapshot
    API->>DB: Read snapshot at sequence N
    API-->>UI: Transcript and through N
    UI->>API: Attach after N
    API->>S: XREAD from N-0
    alt Cache gap or unavailable
        API->>DB: Backfill after N or require snapshot
    end
    API-->>UI: Ordered events after N
```

Flush the first text promptly. As an initial tuning point, group later deltas for at most 50 ms or 4 KiB, then flush on any boundary. Each transaction verifies owner epoch, conversation epoch and visibility, active turn, expected branch head, step and current `attempt_id`. The activity can write only while that attempt owns the step. A stale producer closes its provider stream.

Deduplicate `(attempt_id, ordinal)` before updating text. A repeated ordinal must carry the same digest. The next accepted ordinal extends `text_so_far`, allocates contiguous event sequences, and commits the projection, batch receipt and events together. Seal exactly once into `messages` and advance the branch head conditionally. A lost commit reply is resolved by reading the receipt. A model call with no persisted content can be retried under a new attempt. Once content is committed, only explicit Retry may replace it.

**Sealing a step and ending a turn are separate decisions.** After sealing a successful assistant segment, check for accepted steering under the conversation lock before committing the terminal turn. If commands remain unread, reconcile them first. When steering is pending, advance the head with those inputs and start another step in the same turn. Otherwise close the turn and append the terminal event in one transaction. A Stop ordered before that transaction wins even if the step already sealed.

The relay publishes each conversation in sequence to `chatz:events:{conversation_id}` using Redis stream ID `<event_seq>-0`. Lease per conversation and send the lowest unpublished sequence first. On ambiguous acknowledgement verify an existing ID and digest before marking published. If the stream has been trimmed or lost, use the database recovery path. A slow or failed relay cannot stall model commits. Use independent [XREAD](https://redis.io/docs/latest/commands/xread/) cursors for viewers. Consumer groups would distribute events among tabs.

In this example, `GET /api/conversations/cnv_7Ks9mPqR2xvN3bXY/events?after=41` returns the following frame. Decimal strings preserve 64-bit sequence values in JavaScript.

```text
id: 42
event: agui
data: {"v":1,"seq":"42","branchId":"brn_Q5mW3pR8tH2zN6kL","turnId":"trn_x7Cq5Gm2L9paB4Vr","attemptId":"att_6bFxYQ8v3PLd0cTm","event":{"type":"TEXT_MESSAGE_CONTENT","messageId":"msg_Zp72M4skWq8v3TNf","delta":"Friday"}}

```

- Open a turn with `RUN_STARTED`. A text segment uses `TEXT_MESSAGE_START`, ordered `TEXT_MESSAGE_CONTENT` and `TEXT_MESSAGE_END`. A steered turn may have multiple segments. Record the queued and promoted user messages separately in Chatz events.
- Emit one terminal event. Use `RUN_FINISHED` for success, with a cancelled outcome for a clean Stop, or an interrupt outcome for later human input. Close open spans first. Use `RUN_ERROR` for a failed run with a safe code. A dropped socket is none of those outcomes.
- Other envelopes carry queued input, branch head, attempt, task state, usage and visibility changes. Apply events for inactive branches to their own cache or mark those caches stale. Advance the conversation cursor across every frame. Fetch inspector details separately under the deployment flag.

### Reattach without gaps

1. Build the snapshot and `through=N` from a single read-only repeatable-read transaction. Include the current partial message and open run state. Store the cursor only with the client state it describes. A cold reload starts with a snapshot.
2. Request `after=N`. Automatic SSE reconnect can supply `Last-Event-ID` as a Chatz extension. Use the last applied cursor for an explicit reconnect. Return only events beyond it. Disable proxy buffering and send comment heartbeats. Bound slow-client queues and disconnect a lagging viewer so it can reattach.
3. Drop duplicates at or below the applied cursor. On a jump, stop applying deltas and fetch the missing contiguous range from PostgreSQL. Compare the durable high-water mark on idle reads to catch a lost final event even when no newer Redis entry arrives. Fall back to bounded database reads with backoff during Redis outages.
4. If events expired, the cursor is ahead of the server or the client lacks the required baseline, send a `reset` control and close. Reload the snapshot, replace local state and attach at its cursor. Never append a full snapshot to an old partial answer.
5. Recheck authorization during streaming. End streams on logout, revocation or deletion. On archive show suspended state and detach. The adapter binds server cancellation only to explicit Stop. Navigating away, refreshing or losing connectivity releases the HTTP reader.

**Example.** A snapshot contains “Meet on ” at sequence 41. The worker commits “Friday” as 42 while the browser is away. A duplicate 42 is ignored. If 43 arrives first, recover 42 before applying 43. If both are gone, replace the view with the latest snapshot. Every path yields “Meet on Friday” once and starts zero model calls.

### Schema-driven UI, later

Use [AG-UI activity snapshots and deltas](https://docs.ag-ui.com/spec/1.0/events/activity) with stable message IDs. A versioned [A2UI catalog](https://a2ui.org/concepts/catalogs/) defines the components, permitted properties and actions the agent can compose. Validate operations server-side and map them to registered React components. Disallow executable scripts, raw HTML and arbitrary network actions. Sanitize Markdown and link schemes in the demo as well.

Persist a complete validated surface before accepting patches. Unknown versions or invalid patches request a replacement or show a safe text fallback. Rehydration renders state without replaying actions. Exclude display-only activity from the model transcript. Submit decisions by request ID and version through authorized commands. Test the selected Go encoder and React runtime against pinned fixtures for Stop, interrupt and restoration. A later plugin catalog would require a separate trust decision.

## Retention and cleanup

- Keep live and archived transcripts, branch heads and durable outcomes until the user deletes the conversation. Archive sets `archived_at`, increments `execution_epoch` and suspends the workflow. It never sets `deleted_at`. Unarchive reopens eligibility after the [execution checks](03-agent-execution.md#archive-revoke-and-delete).
- Retain terminal replay events for a proposed 24 hours. Keep active baselines and durable transcript snapshots. Trim by age and size, preserving the reset path. Reclaim delivered batch metadata after sealing and the retry window. The durable message becomes the sole transcript copy of sealed text after transient snapshots and replay rows expire. Keep durable command deduplication for the conversation lifetime.
- Delete sets `deleted_at`, increments the epoch, records a deletion command and creates a cleanup job atomically. Filter all reads, attachments and object downloads through `deleted_at IS NULL`. Allow only internal finalization to touch tombstones. The conversation disappears before cleanup starts.
- Cleanup is retryable. Disable schedules and reject late occurrences, cancel and settle outstanding work, close the workflow, remove object versions and Redis keys, then purge dependent SQL rows in batches. Sweep again for late publications before completing the job. Treat missing records as already removed. A stale wake-up for an absent ID cannot recreate it.
- No user-facing restore window follows Delete. PostgreSQL backups, closed Temporal histories and provider-side records have independent retention. Keep sensitive bodies out of those histories and document storage policies for operators. Deleting a chat never disconnects an account-level Marketplace connection.

## Acceptance tests

| Exercise | Required result |
| --- | --- |
| Round-trip mixed-case IDs through Go, SQL, JSON and URLs. Submit a wrong prefix, malformed suffix or empty required ID | Preserve case byte for byte. Reject invalid inputs before dispatch |
| Submit the same key concurrently, change its payload, then deliver signals out of order | One receipt for the identical input, a conflict for divergent input, no skipped command |
| Two tabs steer while an answer finishes | Both inputs are visible once, ordered at the correct boundary. No second active turn |
| Disconnect after a partial answer, restart the API and flush Redis | A fresh instance reconstructs the answer from Postgres without another generation |
| Race Stop against a final commit and force a stale worker to publish | Exactly one outcome. No writes from the losing attempt. Partial text survives a successful Stop |
| Force a failure after output, then retry | A new turn on a fork. The partial response remains on its own path |
| Archive during a stream, restore after a missed occurrence, then delete with the worker down | Immediate gate, correct resume and skip rules, immediate hiding, eventual idempotent purge |
| Supply another owner's branch ID, event cursor, object reference or inspector URL | No content, state disclosure, command or model call |
| Switch branches while a scheduled task is waiting | Only the original branch advances. Inactive branch events cannot alter the visible answer |
