# Text agent

The [agent package](../internal/agent) prepares one model call for a running
turn. It has no tools, credentials, connector metadata or provider conversation
ID. The [Temporal coordinator](clients.md#command-delivery) still uses its
fixed stub. Issue [#19](https://github.com/rmorlok/chatz/issues/19) connects
the activity to this stream. The [live Fantasy adapter](https://github.com/rmorlok/chatz/issues/29)
will implement the same `Model` interface.

## Pinning a task

1. Call `agent.Current(agent.Assistant)` when creating a task and keep its
   `Ref()` in workflow state. The reference contains only a name and version.
2. On resume or retry call `agent.Resolve(ref)` with that exact reference.
   Each version selects a system prompt, model and input policy. Add new
   versions alongside the old entries in [registry.go](../internal/agent/registry.go)
   and advance the default separately.
3. If the agent or prompt is missing, suspend the task with
   `agent.ErrVersionUnavailable`. Restore the missing definition before
   resuming. A retry must never silently change instructions.

## Building a request

Call `definition.Stream(ctx, store, scope, model)` inside the activity.
PostgreSQL verifies the owner, access and execution epochs, running turn
and expected branch head. The query follows parent IDs back through shared
fork history. Turn IDs keep consecutive instructions from the same turn
together. Only roles and text enter the model transcript, oldest first.
The transaction ends before the first provider call.

The initial policy includes up to 129 messages. It reads one extra parent
to detect a cutoff between consecutive user instructions. The agent sets
aside 4,096 output tokens from a budget of 32,768 units per round. It
estimates the remaining input cost locally at one unit per UTF-8 byte
plus eight per message, including the system prompt. This conservative
estimate lets the scripted model run without a provider tokenizer.

The system prompt and current user instructions must fit in full. Otherwise
the agent returns `agent.ErrInputTooLarge` before invoking the model. It
keeps each earlier answer with the instructions it followed and marks
user-stopped answers as interrupted. A retry fork starts at the input
that preceded the failed answer. Failed drafts stay out of the request.

Show `Response.Notice` when present so the user knows some earlier context
was omitted. Keep it separate from the assistant text. Read `Response.Text`
until completion, a terminal error or cancellation. Each attempt uses a
fresh request. Provider adapters must disable response storage and chaining.

## Exercising a stream locally

Run `go test -race ./internal/agent` for version, prompt and stream tests.
Use the [disposable PostgreSQL setup](database.md#testing) to also run
the access, ancestry and admission tests in `internal/database` and
`internal/agent`.

`agent.NewScripted()` returns a fixed answer in two chunks. Pass a sequence
of `Script` values to exercise retries. Each call claims the next script and
the last one repeats. `FirstTokenDelay` delays the first chunk, and closing
a chunk's `Wait` channel releases it. Set `Err` alone for a startup failure or
combine it with chunks for a failure after partial output. Cancellation
interrupts either wait. `Calls()` counts invocations without retaining user
input. See [the tests](../internal/agent/scripted_test.go) for examples
using Go's virtual clock.
