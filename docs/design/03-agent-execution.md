# 3. Agent execution

[Design index](../../README.md#design) · [Architecture](01-architecture.md) · [Conversation model](02-conversations.md)

**Proposed design.** One long-lived Temporal workflow coordinates each conversation. It starts with the
first message and stays open until deletion. A quiet conversation waits for a
signal without polling Postgres or reserving an activity worker.

## Why a conversation owns execution

Follow Temporal's [entity workflow pattern](https://docs.temporal.io/design-patterns/entity-workflow).
A stable [Workflow ID](https://docs.temporal.io/workflow-execution/workflowid-runid)
gives the conversation one open coordinator in the namespace. A single loop
orders branch work, steering, delayed messages and approvals. Per-turn workflows
would simplify version changes but require separate coordination across turns.
A child per turn would add control forwarding and cancellation races. Start with
ordinary Go workflow functions for turns and activities for I/O.

The tradeoff is that old histories must replay after deployment. Keep the
coordinator small, roll over its history and version the agent separately.
Uniqueness applies to the coordinator. [Timed-out activities can still run](https://docs.temporal.io/encyclopedia/detecting-activity-failures),
so every output writer must prove that it still owns its attempt.

## First demo

The first agent answers text prompts, streams responses, accepts steering and Stop,
and can recover after the browser disconnects. Its only external call is to the
model provider. Connecting a plugin changes nothing about the agent's capabilities.
Register no tools, including provider-hosted tools, and reject frontend tool offers.
The worker needs no AuthProxy client, connector credentials or marketplace tokens.

Use a deployment-owned OpenAI API key available to the model worker. The Go agent
definition fixes `gpt-6-luna` and the system prompt version. There is no model
picker or user-supplied key. Configure [Fantasy's OpenAI provider](https://github.com/charmbracelet/fantasy/blob/main/providers/openai/openai.go)
with `WithUseResponsesAPI()` and an explicit `WithResponsesAPIFunc` matching that
model. Verify the actual Responses route and model access in a deployment smoke
test. Fail clearly if unavailable. Local development can select a scripted mock
provider behind the same streaming interface.

Use a Go registry keyed by immutable agent name and version. Resolve the version
on task creation and persist it through resumes and retries. Each version defines
its prompt, input policy and model settings. Keep old definitions available for
unfinished tasks. A missing version suspends the task with an operator diagnostic.
Keep provider conversation state disabled and construct the input from the
authorized branch on every call. The model stream goes directly to the activity.
This avoids introducing a second orchestrator or copying every delta into history.

The sections on human input, scheduling and background work describe later
milestones. The demo does not register those capabilities or run subagents.

## Execution flow

```mermaid
sequenceDiagram
    participant API as Go API
    participant DB as Postgres
    participant Relay as Worker relays
    participant WF as Conversation workflow
    participant A as Go activities
    participant LLM as Fantasy model
    API->>DB: Commit ordered command and wake-up
    Relay->>WF: SignalWithStart commands_available
    WF->>A: Apply pending commands and claim next step
    A->>DB: Commit transition and active attempt ID
    WF->>A: Stream one model call
    A->>LLM: Open Responses stream
    loop While attempt owns the step
        LLM-->>A: Text deltas
        A->>DB: Commit event batch, snapshot and outbox
        DB-->>Relay: Committed events in sequence
        Relay-->>API: Publish through Redis for attached clients
    end
    opt Stop during generation
        API->>DB: Fence attempt and record Stop together
        Relay->>WF: commands_available
        WF->>A: Request activity cancellation
        A-->>LLM: Cancel provider context
    end
    A-->>WF: Return outcome and IDs
    WF->>A: Reconcile durable outcome and choose next work
```

All branches share the Temporal Workflow ID `conversation/<conversation_id>`,
for example `conversation/cnv_7Ks9mPqR2xvN3bXY`.
Its Run ID may change on rollover. Neither ID identifies a response.

| Unit | Meaning |
| --- | --- |
| Task | A goal on a specific branch. May wait and resume across turns. |
| Turn | One period of execution for a task. Maps to one AG-UI run. |
| Step | One unit within a turn. A model step makes one model call per attempt. |
| Attempt | One try at a step. Only the current `attempt_id` may commit output. |

Use the [Chatz ID prefixes](02-conversations.md#resource-ids) throughout the workflow.
Pass IDs as case-sensitive strings. A browser subscription has no execution
ownership. Switching conversations, closing the tab or reconnecting leaves the
workflow untouched. The API authorizes each attachment against current access.

## Reliable delivery

1. In one Postgres transaction, authorize the operation, check the request's
   idempotency key, allocate the next conversation-local `command_seq`, insert
   `conversation_commands` and arrange outbox delivery. A duplicate returns
   the original receipt. Acknowledge acceptance only after commit.
2. For Stop, archive and delete, invalidate the affected writers in that
   same transaction. Revocation increments the owner's access epoch and
   durably requests suspension across conversations. A stale Stop must match
   the expected turn and any specified attempt before it can change anything.
   Suspension and deletion also block new claims.
3. From the first message onward, the relay calls
   [SignalWithStartWorkflow](https://docs.temporal.io/develop/go/workflows/message-passing#signal-with-start)
   with the stable Workflow ID and `commands_available`. The signal is a hint.
   It carries no message text, credentials or queue entries. Coalesce wake-ups
   only through a known committed sequence. Retrying a lost acknowledgement is safe.
4. An activity reads a bounded page after `applied_through` in ascending sequence.
   Commit command dispositions, resulting state and cursor together under the
   conversation lock. Advance through a contiguous prefix only. Record stale or
   invalid commands as rejected so they cannot block subsequent commands.
5. Reconcile stranded work by comparing the durable cursor to the inbox and
   redelivering outstanding wake-ups. A delivered signal alone never marks a
   command applied. A new Temporal run always checks the inbox on entry.

An accepted message is durable even if Temporal is unavailable. The UI can show
it as queued. If an activity commits and loses its reply, its retry returns the
recorded disposition. Use a stable operation ID for each transition and a unique
constraint in Postgres. Never use a Temporal Run ID as an application dedupe key.

The API receipt means *committed to the inbox*. It promises no immediate
worker response. This is why a Signal suffices here. Use the command disposition
and subsequent stream events to show progress. A [Temporal Update](https://docs.temporal.io/develop/go/workflows/message-passing)
would require a responsive workflow worker for acknowledgement. Avoid two
competing paths to admit the same command. Rename, read markers and other
display-only changes do not wake the workflow. Archiving or deleting a never-used
empty conversation needs no workflow either.

## Workflow loop

Register a versioned workflow definition such as `Conversation.v1` with a typed
input carrying the full `cnv_` ID and a small optional checkpoint. Keep
workflow logic deterministic. Use Temporal time, timers, channels and selectors.
Activities own Postgres, credentials, provider calls, blob I/O and ID generation.
Never draw random IDs in workflow code. Replay uses the IDs returned by activities.
Persist IDs, queue positions, deadlines and outcomes in execution history. Keep
prompts, transcripts, attachments and generated tokens out of it, including
activity errors, heartbeat details, search attributes and logs.

| Activity contract | Input from the workflow | Result recorded in Temporal |
| --- | --- | --- |
| Reconcile | Conversation ID, operation ID, cursor and finished step reference if any | Applied cursor, compact ready task references, gate state and next deadline |
| Claim step | Task ID, expected branch head, agent version and operation ID | Turn, step, attempt and generation ownership identifiers, or a stale-claim result |
| Stream model | Claimed IDs and expected ownership epochs | Saved response ID, terminal status, usage reference and sanitized failure classification |
| Settle turn | Turn ID, expected head, command watermark and operation ID | Closed, continue with steering, suspended, or retry selection after new commands |

Resolve a lost activity reply from the stored transition before doing new work.
The workflow picks which task and step to request. The database can reject a
stale claim without selecting an alternative. An activity that observes a newer
command while trying to settle the turn returns control to the loop.

The following Go pseudocode shows the ordering. `sync` reconciles a finished
attempt and applies a page of commands via short idempotent activities. It
checks the current execution fence even if the relevant command is on a later page.

```go
func ConversationV1(ctx workflow.Context, in InputV1) error {
    wake := workflow.GetSignalChannel(ctx, "commands_available")
    s := restore(in)
    for {
        drain(wake) // ReceiveAsync until empty
        s.collectReady() // inspect completed futures without blocking
        s.sync(ctx)
        if s.cancelRequested() {
            s.cancelStep() // cancel only the current activity context
        }
        if s.moreCommands() {
            continue
        }
        if s.canCloseOrRoll(ctx) {
            if drain(wake) {
                continue // re-read the inbox before deciding to exit
            }
            return s.closeOrContinue(ctx)
        }
        if s.active == nil && s.hasRunnableWork() {
            s.claimAndStart(ctx) // revalidate, then keep the activity Future
            continue
        }
        sel := workflow.NewSelector(ctx)
        sel.AddReceive(wake, receiveOne)
        if s.active != nil {
            sel.AddFuture(s.active, s.recordCompletion)
        }
        if s.deadline != nil {
            sel.AddFuture(s.deadline, s.recordDeadline)
        }
        sel.Select(ctx)
    }
}
```

Signal and timer callbacks only record readiness. Check a ready activity future
on each pass, including when signals keep arriving. No blocking `Get` on a live
model call. A [Go selector](https://docs.temporal.io/develop/go/workflows/selectors)
lets Stop wake the coordinator while the stream is running. Simultaneous
readiness is resolved by the committed database state and command order.

Use a cancellable context per step with [`WaitForCancellation: true`](https://docs.temporal.io/develop/go/workflows/cancellation). Wait for
completion or timeout before releasing the slot. Record [activity heartbeats](https://docs.temporal.io/develop/go/activities/timeouts)
on a bounded interval even while waiting for the first token. Set heartbeat,
start-to-close and overall deadlines. Propagate cancellation to the provider and
close the stream. Heartbeats can be throttled, so the database fence determines
which writes are visible. A provider may continue billing briefly after Stop.

## Running a turn

At most one task executes across all branches. Starting a turn checks ownership,
suspension, branch head and applicable commands in a transaction. If unseen
commands could affect selection, drain them first. Record the turn, its AG-UI
run, input head and step before calling the provider. Claim an attempt with a
fresh `att_` ID. Retrying the claim operation returns the same committed ID.

The worker loads only the chosen parent chain, resolves permitted content, and
builds the prompt from server-owned history. Use Fantasy's
[`LanguageModel.Stream`](https://github.com/charmbracelet/fantasy/blob/main/model.go)
inside the activity. Its stream exposes text boundaries, deltas, finish reason
and usage. Keep the multi-step loop in Temporal. Fantasy's higher-level
[agent loop](https://github.com/charmbracelet/fantasy/blob/main/agent.go)
can execute tools before checking its step stop condition.

Coalesce deltas by elapsed time or size, flushing the first useful text promptly
and the final batch before completion. Each commit checks the active attempt,
access, turn and branch under the same lock used for cancellation. Deduplicate
each batch by attempt and ordinal. Allocate a per-conversation `event_seq` for
each event and update the response snapshot and outbox atomically. A rejected
write ends the obsolete stream. Never publish speculative text to Redis.

Seal the immutable assistant message and advance the expected branch head
once. Persist the step outcome alongside the final output. The activity returns only
small references and status. The outbox delivers committed events to Redis.
On reconnect, use the snapshot and ordered tail described in [Conversations](02-conversations.md).
The [AG-UI SSE binding](https://docs.ag-ui.com/spec/1.0/basic/transports/http-sse)
does not provide transport resumption. Attaching never starts a new turn.

**Steer** records input against the active interactive task. Let the current
model call finish, then consume steering in command order before another action
or final completion. Check for pending commands under the same conversation
lock that ends the turn. A sealed step can still be followed by a new model
step in that turn. Include the new instructions in that next step.
If the turn already finished, handle the input as a new user turn. Never change
an in-flight request or splice text into an immutable message.

**Stop** preserves the committed prefix as a stopped response in future context.
Close open AG-UI message spans and report the [cancelled run outcome](https://docs.ag-ui.com/spec/1.0/events/lifecycle#cancelled-runs)
once. A Stop between steps blocks the next claim. If turn completion committed
first, return the existing terminal state.

## Recovery and retries

Set `MaximumAttempts: 1` for the provider activity and disable hidden SDK retries.
The coordinator decides whether to claim another attempt after checking the
durable result. A lifecycle event alone does not count as visible answer content.
Treat the first committed answer batch as visible, even if nobody was connected.
As a starting policy, allow three total provider attempts within a two-minute
retry window. Honor longer provider delays by ending with a retryable status
rather than sleeping past the window. Keep the stream's own execution timeout
separate from the deadline for admitting retries.

| Failure or race | Recovery |
| --- | --- |
| Duplicate wake-up or command | Read past the cursor or return the existing receipt. |
| Postgres unavailable | Retry short idempotent transitions with backoff. Do not dispatch more model work without a successful claim. |
| Timeout, connection loss, 429 or transient 5xx before output | Fence the failed attempt. Retry within a bounded attempt and elapsed-time budget using a durable timer and provider retry hints. |
| Invalid input, credentials or inaccessible model | Fail without automatic retry. Return a safe diagnostic and alert operators for configuration failures. |
| Stream fails after visible output | Preserve the partial answer, mark interrupted and require explicit Retry. Never concatenate a replacement generation onto the prefix. |
| Worker dies or activity times out | Reconcile the stored result first. If still open, invalidate its attempt and apply the same before/after-output rule. |
| Completion acknowledgement lost | Reuse the terminal record. Do not reopen the stream or append a duplicate message. |
| Redis or a subscriber fails | Continue writing Postgres. Replay the outbox or restore a snapshot and tail. |
| Old worker writes after replacement | Reject its `attempt_id`, even if it finishes successfully. |

Guarantees apply to committed output. A lost provider response before the first
commit can still cost a second model invocation. An explicit Retry gets a fresh
turn and follows the branch rules for regeneration.

## Later milestones for tasks and scheduling

```mermaid
stateDiagram-v2
    [*] --> Ready: Admitted
    Ready --> Running: Acquire the conversation slot
    Running --> Ready: Preempt at a step boundary
    Running --> WaitingForUser: Persist a request
    Running --> WaitingForTime: Set a deadline
    WaitingForUser --> Ready: Resolve the request
    WaitingForTime --> Ready: Deadline reached
    Running --> Complete: Finish
    Running --> Stopped: User cancels
    Running --> Interrupted: Visible generation fails
    Running --> Failed: Retry budget exhausted
    Interrupted --> [*]: Keep the original partial answer
    Failed --> Ready: Retry on the same branch
```

Archive and revocation apply a conversation or account gate over this diagram.
Preserve the reason each task was waiting. An explicit retry after visible
output forks into another branch and gets a new task for that branch with a
reference to the original. A failure before output can retry on the same branch
if its head is unchanged.

### Tasks, suspension and human input

Keep several tasks pending. Pick a ready task by priority, then FIFO within
each class using durable ready order. Interactive input ranks first, answered
approvals and clarifications second, agent continuations third and scheduled
work last. At each step boundary, checkpoint a background task if interactive
input is waiting. Close that turn with a cancelled outcome and a Chatz
preemption reason, preserve completed work, and resume the task in a new turn.
Stop and suspension bypass this wait. A task awaiting a decision never blocks
an unrelated message in the same conversation.

An approval, clarification or form closes the turn with an
[AG-UI interrupt](https://docs.ag-ui.com/spec/1.0/basic/patterns/interrupt-resume).
Persist the prompt, response schema, proposed action, task, branch, version and
optional expiry. Release the slot while the task waits. The default wait is
indefinite. Accept approval, edits, rejection or an answer only for the current
request and authorized user. Validate edited values and recheck the proposal.
Withdraw invalidated requests. Replays cannot approve twice. A valid answer
readies the task for a new turn. Use AG-UI `resume` only for the latest
interrupted run on that thread, covering every interrupt it raised. If another
run has since advanced the thread, start a fresh run with the validated decision
from Postgres. Never apply an answer to whichever task happens to be active.

For example, when a user changes the recipient in a pending proposal, withdraw
the old request and store a revised proposal. A delayed click on the old card
fails its version check. Any required approval binds to the revised proposal.
If an external action has an uncertain outcome, reconcile it before retrying.
Do not automatically repeat a side effect.

An agent can request a one-time follow-up without another user message. Persist
its task and absolute UTC deadline, release the slot and arm a [durable timer](https://docs.temporal.io/develop/go/workflows/timers)
for the earliest actionable deadline. Replace it when deadlines change. A timer
can fire while a model call runs. Enqueue all due tasks once, then let the
normal scheduler choose at a safe boundary. A stale timer cannot override a
committed answer or suspension. Bound repeated self-scheduling with a task
deadline or an explicit stop condition.

### Schedules and branch continuity

A [Temporal Schedule](https://docs.temporal.io/develop/go/workflows/schedules)
starts a short dispatcher workflow. Its activity inserts an ordinary command for
the original conversation and branch, deduplicated by the `sch_` ID and nominal
occurrence time in UTC. Recheck schedule version, access and suspension before
enqueue and execution. Dispatcher overlap policy alone cannot serialize tasks.
The [schedule action](https://github.com/temporalio/api/blob/master/temporal/api/schedule/v1/message.proto#L219-L228)
starts a workflow, so the dispatcher reaches the conversation through its
existing command inbox. It does not launch a parallel agent.

Persist a user-visible schedule with local clock rule, IANA timezone, originating
branch, prompt reference and version. Use a stable schedule ID. Reconcile
create, edit, pause and delete via idempotent activities. The dispatcher reads
the scheduled occurrence time from Temporal rather than using the worker's
wall clock. Capture the schedule version in its input. Discard obsolete
versions and occurrences inside any recorded suspension interval. Enqueue
distinct eligible ticks in order even when the conversation is busy.

Start scheduled or resumed background work at the **latest head of the original
branch**. Compare that head with the one used to plan the work. On divergence,
replan before acting. Recheck on append and never transplant an outdated result
onto a different head or the branch currently open in the browser.

## Archive, revoke and delete

Archive immediately fences output, requests cancellation and retains partial
responses. Suspend all tasks, timers and schedules. Preserve pending approvals
and original deadlines. On unarchive, recheck expiry, resume safe checkpoints,
enqueue overdue one-shots once and skip missed recurrences. Leave an interrupted
visible generation for explicit Retry. Recheck suspension on late dispatches.
Persist the suspension interval before pausing Schedules, disarm workflow
timers, and keep only the control loop awake for restore or deletion. Reconcile
the latest desired state after a failed pause or an immediate unarchive. Expired
requests cannot be approved on restore. Reactivating a schedule must not backfill
the archived period.

Revocation invalidates login sessions and suspends work across the user's
conversations. Check current user access on claims and writes so fan-out delay
cannot leak output. Restoration must still respect archive state. Deletion is
terminal. Disable schedules, invalidate pending decisions, settle cancellation
and close the workflow. A delayed wake-up must find a deletion marker or absent
conversation and exit without recreating it.

## History, rollout and tests

At a safe step boundary, check `workflow.GetInfo(ctx).GetContinueAsNewSuggested()`. Drain signal
channels, finish handlers and persist outstanding transitions before
[Continue-As-New](https://docs.temporal.io/develop/go/workflows/continue-as-new).
Carry compact versioned IDs, the cursor and deadlines. Rebuild from Postgres
and re-arm timers on entry. Do not carry a live activity or stream across runs.
Check signals immediately before returning without yielding again.

Deploy compatible activity readers before new writers. Use
[`workflow.GetVersion` and replay tests](https://docs.temporal.io/develop/go/workflows/versioning)
for changes to workflow command order. Keep old registrations while histories
need them. If using pinned workers, plan explicit migration. A pinned run
normally retains its build on rollover and [upgrade on rollover](https://docs.temporal.io/production-deployment/worker-deployments/worker-versioning/upgrade-on-continue-as-new)
requires a workflow task to notice a new target.

Test the loop with Temporal's Go test environment and a scripted provider.
Force rollover at a tiny history threshold, race Stop against final commit,
deliver an out-of-order wake-up, steer a blocked model call, crash before and
after visible output, and replay stored histories against the next worker.
Exercise real Postgres locks and outbox recovery with two workers, a disconnected
browser and a Redis restart. Assert a single terminal outcome, monotonic event
order and no writes from fenced attempts. Later, time-skip pending decisions,
archive across due dates, and change the branch head during background work.
