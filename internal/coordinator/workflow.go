// Package coordinator runs one long-lived Temporal workflow per conversation.
package coordinator

import (
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/relay"
)

const stubVersion = "stub.v1"

// A step owns the slot until its future finishes and the turn settles.
// Keep the original reservation and epochs even during cancellation.
type modelStep struct {
	segment database.AssistantSegment
	future  workflow.Future
	cancel  workflow.CancelFunc
}

func generate(
	ctx workflow.Context,
	s database.AssistantSegment,
	version string,
) *modelStep {
	ctx, cancel := workflow.WithCancel(ctx)
	ctx = workflow.WithActivityOptions(
		ctx,
		workflow.ActivityOptions{
			StartToCloseTimeout:    15 * time.Second,
			ScheduleToCloseTimeout: time.Minute,
			WaitForCancellation:    true,
			RetryPolicy: &temporal.RetryPolicy{
				MaximumAttempts: 3,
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
		future:  f,
		cancel:  cancel,
	}
}

// Conversation treats every signal as a hint, including late or repeated
// ones. Only the database decides the order and effects of commands.
func Conversation(ctx workflow.Context, in relay.Input) error {
	info := workflow.GetInfo(ctx)

	if in.ConversationID.ValidatePrefix(id.PrefixConversation) != nil ||
		info.WorkflowExecution.ID != relay.WorkflowID(in.ConversationID) {
		return temporal.NewNonRetryableApplicationError("invalid conversation workflow", "InvalidConversation", nil)
	}

	if in.AgentVersion == "" {
		in.AgentVersion = stubVersion
	}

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
		drain(wake)

		req := reconcileRequest{
			Input: in,
		}
		if step != nil {
			req.Running = &step.segment
		}

		var state database.CoordinatorState
		if err := workflow.ExecuteActivity(
			control,
			reconcileName,
			req,
		).Get(ctx, &state); err != nil {
			return err
		}

		in.AppliedThrough = state.Through

		if step != nil {
			finished, err := step.advance(control, wake, state)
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
			continue
		case state.Active != nil:
			// On recovery a committed answer may already exist even if
			// the original generation never returned a result.
			active := state.Active
			if active.Saved || active.Stopping {
				if _, err := settle(
					control,
					active.Segment,
					state.Through,
					false, // failed
				); err != nil {
					return err
				}
				continue
			}
			step = generate(ctx, active.Segment, in.AgentVersion)
		case state.Deleted || workflow.GetInfo(ctx).GetContinueAsNewSuggested():
			// No outstanding futures. Check for signals received during
			// reconciliation immediately before closing or rolling over.
			if drain(wake) {
				continue
			}
			if state.Deleted {
				return nil
			}
			return workflow.NewContinueAsNewError(ctx, relay.WorkflowName, in)
		case state.Next == nil:
			if err := workflow.Await(ctx, func() bool { return wake.Len() > 0 }); err != nil {
				return err
			}
			continue
		default:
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

		step.wait(ctx, wake)
	}
}

// Advance returns true only when the slot can be released. Keep a finished
// future across a command race so a stale watermark never causes regeneration.
func (step *modelStep) advance(
	ctx workflow.Context,
	wake workflow.ReceiveChannel,
	state database.CoordinatorState,
) (bool, error) {
	current := state.Active != nil && state.Active.Segment.TurnID == step.segment.TurnID
	if !current || state.Active.Stopping || state.Suspended || state.Deleted {
		step.cancel()
	}

	if state.More {
		return false, nil
	}

	if !step.future.IsReady() {
		step.wait(ctx, wake)
		return false, nil
	}

	failed := step.future.Get(ctx, nil) != nil
	step.cancel()

	if !current {
		return true, nil
	}

	return settle(ctx, step.segment, state.Through, failed)
}

func settle(
	ctx workflow.Context,
	segment database.AssistantSegment,
	through int64,
	failed bool,
) (bool, error) {
	var settled bool

	req := settleRequest{
		Segment: segment,
		Through: through,
		Failed:  failed,
	}
	err := workflow.ExecuteActivity(ctx, settleName, req).Get(ctx, &settled)

	return settled, err
}

func drain(wake workflow.ReceiveChannel) bool {
	drained := false
	for wake.ReceiveAsync(nil) {
		drained = true
	}
	return drained
}

func (step *modelStep) wait(ctx workflow.Context, wake workflow.ReceiveChannel) {
	sel := workflow.NewSelector(ctx)
	sel.AddReceive(wake, func(ch workflow.ReceiveChannel, _ bool) { ch.Receive(ctx, nil) })
	sel.AddFuture(step.future, func(workflow.Future) {})
	sel.Select(ctx)
}
