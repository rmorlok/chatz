// Package coordinator runs one long-lived Temporal workflow per conversation.
// The workflow decides what to do next. Activities read and write the chat,
// allocate IDs and run the agent. Temporal records their results so replay
// can reconstruct the same decisions without repeating completed activities.
package coordinator

import (
	"errors"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/relay"
)

// stubVersion is the implicit pin in histories from before Reconcile
// recorded the worker's choice of agent.
const stubVersion = "stub.v1"

// modelStep tracks one Generate activity, including all of its retries.
// A segment is the single assistant message those attempts are trying to
// produce. Its reservation identifies the message, its parent and the turn.
// The future is Temporal's handle to the eventual activity result.
type modelStep struct {
	segment   database.AssistantSegment
	version   string
	future    workflow.Future
	cancel    workflow.CancelFunc
	suspended bool // Missing definition. Retain the reservation until a wake-up.
}

// generate starts a model step and immediately returns control to the loop.
// A child context lets us cancel just this step while the workflow keeps
// processing commands and can still close the turn.
func generate(
	ctx workflow.Context,
	s database.AssistantSegment,
	version string,
) *modelStep {
	ctx, cancel := workflow.WithCancel(ctx)
	// Each attempt has its own deadline. The overall deadline also covers
	// queueing and retry delays. WaitForCancellation keeps the future pending
	// until Temporal reports an outcome, even after we request cancellation.
	ctx = workflow.WithActivityOptions(
		ctx,
		workflow.ActivityOptions{
			HeartbeatTimeout:       5 * time.Second,
			StartToCloseTimeout:    2 * time.Minute,
			ScheduleToCloseTimeout: stepBudget,
			WaitForCancellation:    true,
			RetryPolicy: &temporal.RetryPolicy{
				InitialInterval:    time.Second,
				BackoffCoefficient: 2,
				MaximumInterval:    10 * time.Second,
				MaximumAttempts:    3,
			},
		},
	)

	f := workflow.ExecuteActivity(
		ctx,
		generateName,
		generateRequest{
			Segment:      s,
			AgentVersion: version,
		},
	)

	return &modelStep{
		segment: s,
		version: version,
		future:  f,
		cancel:  cancel,
	}
}

// Conversation coordinates every branch of a chat from the first send
// through deletion. The API records sends, withdrawals and retries as numbered
// commands in the conversation's inbox. The relay signals this workflow
// to check that inbox.
//
// A send starts a turn by promoting a queued input to a user message.
// An explicit retry starts a new turn from a previously saved instruction.
// Both claim the one execution slot shared by all branches. A running or
// stopping turn holds that slot until its final state is recorded.
//
// On the usual path, Reconcile selects the oldest queued input, Start opens
// its turn, Generate saves an assistant message, and Settle closes the turn.
// The text agent currently produces one assistant message per turn.
//
// One turn can span several passes through the loop. A signal can wake us
// while Generate is running. We reconcile again before deciding whether to
// wait, cancel the step, or settle the turn.
func Conversation(ctx workflow.Context, in relay.Input) error {
	info := workflow.GetInfo(ctx)

	// The relay uses the same workflow ID for every wake-up, regardless of
	// which branch received the command. Reject a mismatched start request.
	if in.ConversationID.ValidatePrefix(id.PrefixConversation) != nil ||
		info.WorkflowExecution.ID != relay.WorkflowID(in.ConversationID) {
		return temporal.NewNonRetryableApplicationError("invalid conversation workflow", "InvalidConversation", nil)
	}

	// Reconcile, Start and Settle make short, ordered database changes.
	// Wait for each decision and retry transient storage errors with backoff.
	// Generate has a separate retry budget and runs while we listen for signals.
	control := workflow.WithActivityOptions(
		ctx,
		workflow.ActivityOptions{
			StartToCloseTimeout: 15 * time.Second,
			RetryPolicy: &temporal.RetryPolicy{
				InitialInterval:    time.Second,
				BackoffCoefficient: 2,
				MaximumInterval:    30 * time.Second,
			},
		},
	)

	wake := workflow.GetSignalChannel(ctx, relay.SignalName)

	var step *modelStep
	for {
		// A signal means the inbox may have changed. Several signals can
		// refer to the same commands or arrive out of order. Coalesce them
		// into one read, even on entry when we may have no signal at all.
		drain(wake)

		req := reconcileRequest{
			Input: in,
		}
		if step != nil {
			// Let Reconcile compare the original reservation and access
			// versions with the current turn while the step is in flight.
			req.Running = &step.segment
		}

		var state reconcileResult
		if err := workflow.ExecuteActivity(
			control,
			reconcileName,
			req,
		).Get(ctx, &state); err != nil {
			return err
		}

		// Through is a checkpoint in command order. If it is 7, the store
		// has processed commands 1 through 7. Any of those sends may still
		// be queued and withdrawable until Start admits it.
		in.AppliedThrough = state.Through
		// Use the choice recorded with the proposal, never a registry
		// lookup during replay. Continue-As-New carries the pin forward.
		if state.AgentVersion != "" {
			in.AgentVersion = state.AgentVersion
		} else if in.AgentVersion == "" {
			in.AgentVersion = stubVersion
		}

		if step != nil {
			// Handle the existing step before considering new work. Even if
			// it finishes here, the snapshot above predates settlement.
			// Read the inbox again before choosing the next turn.
			finished, err := step.advance(control, wake, state.CoordinatorState)
			if err != nil {
				return err
			}

			if finished {
				step = nil
			}

			continue
		}

		switch {
		case state.More:
			// Reconcile processes a bounded page. A later page may contain
			// a withdrawal, so catch up before admitting a queued input.
			continue
		case state.Active != nil:
			// A new run can find an open turn without a local future. If
			// the answer was saved or work must stop, only settlement remains.
			// Otherwise resume generation for the already admitted input.
			active := state.Active
			if active.Saved || active.Stopping {
				if _, err := settle(
					control,
					active.Segment,
					state.Through,
					"", // No model failure to report.
				); err != nil {
					return err
				}
				// Either the turn closed or the snapshot changed. In both
				// cases Reconcile tells us what is still open.
				continue
			}
			step = generate(ctx, active.Segment, in.AgentVersion)
		case state.Deleted || workflow.GetInfo(ctx).GetContinueAsNewSuggested():
			// No turn or activity is outstanding. Check for signals received
			// during Reconcile one last time before returning. Deletion ends
			// the workflow. Continue-As-New keeps the workflow ID but starts
			// a fresh history and recovers queued inputs on entry.
			if drain(wake) {
				continue
			}
			if state.Deleted {
				return nil
			}
			return workflow.NewContinueAsNewError(ctx, relay.WorkflowName, in)
		case state.Next == nil:
			// An idle or suspended chat needs no polling timer. A signal
			// buffered since Reconcile also satisfies this wait.
			if err := workflow.Await(ctx, func() bool { return wake.Len() > 0 }); err != nil {
				return err
			}
			continue
		default:
			// Next is a proposal. Start rechecks it under lock because a
			// command, branch update or access change can race this decision.
			var started bool
			if err := workflow.ExecuteActivity(
				control,
				startName,
				*state.Next,
			).Get(ctx, &started); err != nil {
				return err
			}

			if !started {
				continue
			}

			step = generate(ctx, state.Next.Segment, in.AgentVersion)
		}

		// Both a freshly admitted turn and a recovered turn arrive here.
		step.wait(ctx, wake)
	}
}

// advance reports whether the loop can forget this step. A ready future
// means Temporal has an activity result. The turn can still be open in
// PostgreSQL, so keep the result until settlement or loss of the slot.
func (step *modelStep) advance(
	ctx workflow.Context,
	wake workflow.ReceiveChannel,
	state database.CoordinatorState,
) (bool, error) {
	current := state.Active != nil && state.Active.Segment.TurnID == step.segment.TurnID
	stopping := !current || state.Active.Stopping || state.Suspended || state.Deleted
	if stopping {
		// Request cancellation promptly, even if more commands remain.
		// The request itself does not release the conversation's slot.
		step.cancel()
	}

	if state.More {
		return false, nil
	}

	// A signal after a missing version lets the operator resume the same
	// task once the definition is restored. Recheck Stop and saved state
	// before resubmitting the original reservation and pin.
	if step.suspended && !stopping && !state.Active.Saved {
		*step = *generate(ctx, step.segment, step.version)
	}
	if !step.future.IsReady() {
		// Calling Get here would prevent the loop from handling the next
		// command until generation finished. Wake on either event instead.
		step.wait(ctx, wake)
		return false, nil
	}

	// Get can now return immediately. Remember the outcome and release
	// the child context. Settle checks for an answer that may have been
	// saved before Temporal reported a timeout.
	err := step.future.Get(ctx, nil)
	step.cancel()

	if !current {
		// A late result must never close a different turn.
		return true, nil
	}

	failure := failureReason(err)
	if failure == "agent_version_unavailable" && !stopping && !state.Active.Saved {
		// Keep the slot and remain responsive to commands without polling
		// or silently switching this turn to the current definition.
		step.suspended = true
		return false, workflow.Await(ctx, func() bool { return wake.Len() > 0 })
	}
	return settle(ctx, step.segment, state.Through, failure)
}

// failureReason reduces Temporal's final error to a safe turn diagnostic.
// Never store exception messages, arbitrary error types or provider data.
func failureReason(err error) string {
	if err == nil {
		return ""
	}
	if temporal.IsTimeoutError(err) {
		return "generation_timeout"
	}
	var app *temporal.ApplicationError
	if errors.As(err, &app) {
		switch app.Type() {
		case "AgentVersionUnavailable":
			return "agent_version_unavailable"
		case "InvalidCredentials":
			return "invalid_credentials"
		case "UnsupportedModel":
			return "unsupported_model"
		case "InputTooLarge":
			return "input_too_large"
		case "EmptyResponse":
			return "empty_response"
		}
	}
	return "generation_failed"
}

// settle asks PostgreSQL to record the turn's final outcome and free its
// slot. A settled turn may be complete, cancelled, interrupted or failed.
// A retry can also confirm that the turn already closed.
//
// For example, if we reconciled through command 7 and command 8 arrived
// before settlement, Settle returns false. The loop keeps the finished
// future, processes command 8 and retries settlement without running the
// model again.
func settle(
	ctx workflow.Context,
	segment database.AssistantSegment,
	through int64,
	failure string,
) (bool, error) {
	var settled bool

	req := settleRequest{
		Segment: segment,
		Through: through,
		Failed:  failure != "",
		Failure: failure,
	}
	err := workflow.ExecuteActivity(ctx, settleName, req).Get(ctx, &settled)

	return settled, err
}

// drain consumes all buffered wake-ups without blocking. Its result tells
// the loop whether a decision to exit needs another inbox check.
func drain(wake workflow.ReceiveChannel) bool {
	drained := false
	for wake.ReceiveAsync(nil) {
		drained = true
	}
	return drained
}

// wait yields until a signal arrives or Generate finishes. If both are
// ready, the order in which the selector wakes us does not decide the
// outcome. The next pass reads the inbox and checks the same future.
func (step *modelStep) wait(ctx workflow.Context, wake workflow.ReceiveChannel) {
	sel := workflow.NewSelector(ctx)
	sel.AddReceive(wake, func(ch workflow.ReceiveChannel, _ bool) { ch.Receive(ctx, nil) })
	sel.AddFuture(step.future, func(workflow.Future) {})
	sel.Select(ctx)
}
