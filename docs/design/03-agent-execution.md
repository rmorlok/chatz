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
[Timed-out activities can still run](https://docs.temporal.io/encyclopedia/detecting-activity-failures).
A replacement worker may repeat a model call. Guard the durable result at the
message boundary and allow an unfinished preview to be replaced.

| Owner | State |
| --- | --- |
| Conversation workflow | Runnable and waiting tasks, scheduling order, agent versions, deadlines, current step and retry budget |
| Model activity | Provider connection, response buffer and short-lived retry state |
| Redis | Expiring in-flight draft and bounded stream for live viewers and reconnects |
| Postgres | Accepted commands, queued inputs, user-visible turns and messages, access, lifecycle and later approvals and schedules |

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
on task creation and keep it in workflow state across resumes and retries.
Each version defines its prompt, input policy and model settings. Keep old
definitions available for unfinished tasks. A missing version suspends the
task with an operator diagnostic.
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
    participant WF as Conversation workflow
    participant A as Go activities
    participant LLM as Fantasy model
    participant R as Redis
    API->>DB: Accept command and queued input
    Note over DB,WF: Command relay signals commands_available via SignalWithStart
    WF->>A: Apply input and start visible turn
    A->>DB: Commit user message and running turn
    A-->>WF: Turn, head, reserved answer ID and epochs
    WF->>A: Generate answer
    A->>LLM: Open Responses stream
    loop While generating
        LLM-->>A: Text deltas
        A-->>R: Refresh draft and publish best-effort updates
        R-->>API: Live events for authorized viewers
    end
    alt Stop wins
        API->>DB: Mark turn stopping and record Stop
        Note over DB,WF: Command relay wakes workflow
        WF->>A: Request cancellation
        A-->>LLM: Cancel provider context
        A->>DB: Settle with available partial text or stopped status alone
    else Completed
        A->>DB: Save answer and advance head once
    end
    A-->>WF: Outcome and IDs
    WF->>A: Reconcile follow-ups and turn status
```

All branches share the Temporal Workflow ID `conversation/<conversation_id>`,
for example `conversation/cnv_7Ks9mPqR2xvN3bXY`.
Its Run ID may change on rollover. The reserved message ID identifies the answer.

| Unit | Meaning |
| --- | --- |
| Task | A workflow goal on a specific branch. May wait and resume across turns. |
| Turn | A visible period of execution for a task. Maps to one AG-UI run. |
| Step | One logical operation in the workflow, such as an LLM round. |
| Generation | One provisional rendering of an answer. A restart gets a fresh generation ID in Redis. |

Use the [Chatz ID prefixes](02-conversations.md#resource-ids) throughout the workflow.
Pass IDs as case-sensitive strings. A browser subscription has no execution
ownership. Switching conversations, closing the tab or reconnecting leaves the
workflow untouched. The API authorizes each attachment against current access.

## Reliable delivery

1. In one Postgres transaction, authorize the operation, check the request's
   idempotency key, allocate the next conversation-local `command_seq`, insert
   `conversation_commands` and arrange outbox delivery. A duplicate returns
   the original receipt. Acknowledge acceptance only after commit.
2. Stop targets the current turn. Mark it stopping in the command transaction.
   Archive and deletion close the conversation to new work and advance its
   execution epoch. Revocation increments the owner's access epoch and
   requests suspension across conversations.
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

An accepted message stays queued even if Temporal is unavailable. Use the
command receipt and the resulting user-visible rows to recover from lost
activity replies. The command relay only wakes the workflow. The worker
publishes previews directly to Redis. Rename and read markers need no
workflow wake-up. Archiving or deleting a never-used empty conversation
needs no workflow either.

## Workflow loop

Register a versioned workflow definition such as `Conversation.v1` with a typed
input carrying the full `cnv_` ID and a small optional checkpoint. Keep
workflow logic deterministic. Use Temporal time, timers, channels and selectors.
Activities own Postgres, Redis, credentials, provider calls, blob I/O and ID generation.
Never draw random IDs in workflow code. Replay uses the IDs returned by activities.
Keep IDs, queue positions, deadlines and compact outcomes in workflow state.
Exclude prompts, transcripts, attachments and generated tokens from history,
activity errors, heartbeat details, search attributes and logs.

| Activity contract | Input from the workflow | Result recorded in Temporal |
| --- | --- | --- |
| Reconcile | Conversation ID, cursor and any in-flight segment | Applied cursor, access state, active turn or next input with reserved turn and assistant message IDs |
| Start turn | Reserved IDs, queued input ID, branch, expected head, epochs and watermark | Admission confirmed or reconcile again |
| Generate answer | Turn, branch, expected head, message ID, agent version and epochs | Saved message ID or sanitized outcome |
| Settle turn | Turn ID, expected head and command watermark | Closed, suspended, or a new head and reserved message ID for steering |

Use the same reserved message ID for every retry of one assistant segment.
Reserve the initial IDs in Reconcile so retries of Start turn receive the
same plan even if the database committed before the activity reply was lost.
Recover an already promoted input by its stable message ID and associated
turn. When settling, return to the loop if new commands affect the decision.

In this sketch, `sync` handles finished work and pending commands at workflow
boundaries. The model streams independently without waking the loop for text.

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
            s.startNext(ctx) // start or resume work and keep the activity Future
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
close the stream. Heartbeats carry no text. A provider may continue billing
briefly after Stop.

## Running a turn

At most one task executes across all branches. Starting a turn checks ownership,
suspension, branch head and applicable commands in a transaction. If unseen
commands could affect selection, drain them first. Promote the input and
record the running turn on its branch. A running or stopping turn holds
the conversation's single execution slot.

The worker loads the chosen message ancestry and builds the prompt from
server-owned history. Call Fantasy's
[`LanguageModel.Stream`](https://github.com/charmbracelet/fantasy/blob/main/model.go)
inside the activity. Keep step selection in Temporal so steering and
cancellation can take effect before the next action.

**Preview.** Buffer text in the activity. Publish the first useful text
promptly, then coalesce updates by time or size. Refresh an expiring draft
in Redis and send live updates through a bounded Redis Stream. A fresh
generation ID lets clients replace a preview after a worker restart. Use
the Redis stream cursor for live updates and keep it separate from the
durable change version used for read markers. The streaming loop performs
no Postgres reads or writes and sends no tokens to Temporal. Bound Redis
work so an outage cannot stall generation.

**Commit.** When a visible assistant segment is ready, save its complete
text in one immutable message and advance the branch head in a short
transaction. Check the enabled owner, access and execution epochs, current
running turn, branch and expected head. Reuse an existing matching message
after a lost acknowledgement. A stale worker cannot overwrite it. A model
call with no user-visible result needs no SQL record. Return only IDs and
status to Temporal. Notify viewers and discard the matching draft on a
best-effort basis. The [snapshot and reconnect protocol](02-conversations.md#stream-and-recovery-protocol)
gives committed messages precedence over previews. Attaching never starts work.

**Steer.** Queue input against the active interactive turn. Finish the current
model call and save its answer before promoting the follow-up in command
order. Check for unread commands under the lock used to finish the turn.
If steering is pending, use the new head and a new message ID for the next
segment of that turn. A follow-up after completion starts a new turn.

**Stop.** A stopping turn rejects normal completion and further steps.
Cancel the provider and settle the turn after the activity ends or times
out. A restricted settlement can save the available partial answer once
from the worker buffer or a matching draft while access permits. If the
draft was lost, show the stopped outcome without an empty message. Keep
partial text out of Temporal history. If completion already won, return the
existing result. Report a [cancelled run outcome](https://docs.ag-ui.com/spec/1.0/events/lifecycle#cancelled-runs)
for a stopped turn when the viewer is attached.

## Recovery and retries

Keep retry counts and backoff in the activity or workflow. Prefer a single
bounded policy, with a Temporal timer for longer delays and provider retry
hints where available. A worker crash can cost another model invocation and
change the draft. Limit retries by both elapsed time and call count.

| Failure or race | Recovery |
| --- | --- |
| Duplicate command or wake-up | Return the existing receipt or read past the applied cursor. |
| Timeout, network failure, 429 or transient 5xx | If still eligible, restart within budget. Replace the provisional text using a new generation ID. |
| Invalid credentials or unsupported model | End with a safe diagnostic and avoid automatic retries. |
| Worker dies or an activity times out | Check for a saved answer and current turn before repeating work. The new activity can regenerate the answer from the committed branch. |
| Two workers finish the same segment | The first valid commit advances the head. Reconcile against its message ID and discard any competing preview. |
| Postgres unavailable at completion | Retry saving the buffered answer within budget. If the worker loses it, reconcile before regenerating. |
| Redis fails, a draft expires or the reader falls behind | Reload the authorized transcript and turn status, plus any matching draft. Live text may disappear until a new preview or the final answer arrives. |
| Retry budget exhausted | Show the interrupted or failed turn. An explicit Retry starts a fresh turn under the branch rules. |

Live delivery is best effort. The durable outcome is the saved message or
turn status. A missing draft or lost event never triggers a model call by
itself.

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
    Interrupted --> [*]: Keep any saved partial answer
    Failed --> Ready: Retry on the same branch
```

Archive and revocation apply a conversation or account gate over this diagram.
Preserve the reason each task was waiting. An explicit retry after a saved
answer forks into another branch and gets a new task for that branch with a
reference to the original. A failure without a saved answer can retry on the
same branch if its head is unchanged.

### Tasks, suspension and human input

Keep pending tasks and their ready order in workflow state. Pick a ready
task by priority, then FIFO within each class. Interactive input ranks first,
answered approvals and clarifications second, agent continuations third and scheduled
work last. At each step boundary, checkpoint a background task if interactive
input is waiting. Close that turn with a cancelled outcome and a Chatz
preemption reason, preserve completed work, and resume the task in a new turn.
Stop and suspension bypass this wait. A task awaiting a decision never blocks
an unrelated message in the same conversation.

An approval, clarification or form closes the turn with an
[AG-UI interrupt](https://docs.ag-ui.com/spec/1.0/basic/patterns/interrupt-resume).
Persist the prompt, response schema, proposed action, task ID, branch, version
and optional expiry in Postgres. Release the slot while the task waits.
The default wait is indefinite. Accept approval, edits, rejection or an
answer only for the current request and authorized user. Validate edited
values and recheck the proposal.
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

An agent can request a one-time follow-up without another user message. Keep
its task and UTC deadline in workflow state, release the slot and arm a [durable timer](https://docs.temporal.io/develop/go/workflows/timers)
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

Archive blocks new message commits, requests cancellation and retains saved
messages. An unfinished preview may disappear. Suspend all tasks, timers
and schedules. Preserve pending approvals and original deadlines. On
unarchive, recheck expiry, resume safe checkpoints, enqueue overdue one-shots
once and skip missed recurrences. Leave an interrupted turn for explicit
Retry. Recheck suspension on late dispatches.
Persist the suspension interval before pausing Schedules, disarm workflow
timers, and keep only the control loop awake for restore or deletion. Reconcile
the latest desired state after a failed pause or an immediate unarchive. Expired
requests cannot be approved on restore. Reactivating a schedule must not backfill
the archived period.

Revocation invalidates login sessions and suspends work across the user's
conversations. Check access at dispatch and finalization. The API authorizes each
attachment and rechecks access on stream heartbeats. End delivery on access
loss even if workflow cancellation is delayed. Restoration must still respect
archive state. Deletion is terminal. Disable schedules, invalidate pending
decisions, settle cancellation and close the workflow. A delayed wake-up
must find a deletion marker or absent conversation and exit without
recreating it.

## History, rollout and tests

At a safe step boundary, check `workflow.GetInfo(ctx).GetContinueAsNewSuggested()`. Drain signal
channels and finish outstanding activities and handlers before
[Continue-As-New](https://docs.temporal.io/develop/go/workflows/continue-as-new).
Carry compact task IDs, versions, ready and waiting queues, the command cursor,
retry budgets and deadlines. Reconcile visible state with Postgres and re-arm
timers on entry. Do not carry a live activity or stream across runs.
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
after saving the answer, and replay stored histories against the next worker.
Exercise overlapping workers, disconnected readers, expiry and Redis loss.
Verify that increasing the number of text chunks does not increase SQL calls.
Allow lost previews and repeated model work. Assert one saved result per
segment, no stale overwrite and no generation triggered by reconnect.
Later, time-skip pending decisions, archive across due dates, and change the
branch head during background work.
