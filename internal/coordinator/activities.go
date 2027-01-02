package coordinator

import (
	"context"
	"errors"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/rmorlok/chatz/internal/agent"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/preview"
	"github.com/rmorlok/chatz/internal/relay"
)

const (
	reconcileName = "Conversation.Reconcile.v1"
	startName     = "Conversation.StartTurn.v1"
	generateName  = "Conversation.Generate.v1"
	settleName    = "Conversation.SettleTurn.v1"
)

// NewWorker returns the poller and a channel closed on fatal polling failure.
// A nil publisher disables live updates without affecting saved answers.
// The caller must still call Stop to wait for SDK cleanup.
func NewWorker(
	c client.Client,
	store *database.Conversations,
	publisher preview.Publisher,
) (worker.Worker, <-chan struct{}) {
	return newWorker(c, relay.TaskQueue, &activities{
		store:     store,
		model:     agent.NewScripted(),
		publisher: publisher,
	})
}

// newWorker registers the conversation loop and the four activities it
// schedules on the same task queue. Tests can supply an isolated queue.
func newWorker(
	c client.Client,
	queue string,
	a *activities,
) (worker.Worker, <-chan struct{}) {
	failed := make(chan struct{})
	w := worker.New(
		c,
		queue,
		worker.Options{
			// The SDK normally batches heartbeats for most of the timeout.
			// Cap that delay so a Stop reaches a quiet provider promptly.
			MaxHeartbeatThrottleInterval: heartbeatInterval,
			// The SDK invokes this once, possibly after shutdown has begun.
			OnFatalError: func(error) { close(failed) },
		},
	)

	w.RegisterWorkflowWithOptions(
		Conversation,
		workflow.RegisterOptions{Name: relay.WorkflowName},
	)

	w.RegisterActivityWithOptions(
		a.Reconcile,
		activity.RegisterOptions{Name: reconcileName},
	)
	w.RegisterActivityWithOptions(
		a.Start,
		activity.RegisterOptions{Name: startName},
	)
	w.RegisterActivityWithOptions(
		a.Generate,
		activity.RegisterOptions{Name: generateName},
	)
	w.RegisterActivityWithOptions(
		a.Settle,
		activity.RegisterOptions{Name: settleName},
	)

	return w, failed
}

// activities shares the store, model and optional preview publisher across
// turns. Each Generate attempt owns its own stream and response buffer.
// Temporal records activity arguments, results and failures in history.
// Pass IDs and outcomes across that boundary and keep message text here.
type activities struct {
	store     *database.Conversations
	model     agent.Model
	publisher preview.Publisher
}

// reconcileRequest combines the workflow checkpoint with the reservation
// for any step the workflow is still tracking. Running can be nil even when
// the database has an open turn, for example after a failed run is replaced.
type reconcileRequest struct {
	Input   relay.Input
	Running *database.AssistantSegment
}

// reconcileResult pins a definition alongside the proposed turn. Keeping
// the registry lookup inside the activity makes the choice replayable even
// after a new worker changes the default. Older histories omit AgentVersion.
type reconcileResult struct {
	database.CoordinatorState
	AgentVersion string
}

// Reconcile brings the workflow up to date with the saved chat. Each call
// starts after PostgreSQL's last applied command, so losing an activity reply
// after commit cannot cause the next attempt to apply that page twice.
//
// The result identifies an open turn or, when caught up and idle, proposes
// the next input. An explicit Retry already reserved a turn in its receipt.
// Recording the plan here gives every attempt of Start the same turn and
// answer IDs without drawing random values in workflow code.
func (a *activities) Reconcile(ctx context.Context, req reconcileRequest) (reconcileResult, error) {
	state, err := a.store.Reconcile(ctx, req.Input.ConversationID, req.Running)
	if err != nil {
		return reconcileResult{}, activityError(err)
	}

	// Select the current definition for new work only. An existing turn
	// must keep its pin, including across cancellation and recovery.
	version := req.Input.AgentVersion
	if state.Next != nil || version == "" {
		definition, err := agent.Current(agent.Assistant)
		if err != nil {
			return reconcileResult{}, modelError(err)
		}
		version = definition.Ref().Version
	}
	return reconcileResult{CoordinatorState: state, AgentVersion: version}, nil
}

// Start admits a queued send or explicit retry. A send promotes the user's
// text into the transcript. A retry starts from an existing instruction.
// True confirms this plan was admitted, including by a previous attempt.
// False with no error tells the workflow to discard the plan and reconcile.
func (a *activities) Start(ctx context.Context, plan database.TurnPlan) (bool, error) {
	started, err := a.store.StartTurn(ctx, plan)
	if started && err == nil {
		// A run spans the turn, including any replacement generations.
		scope := turnPreview(plan.Segment)
		if !plan.Retry {
			preview.Notify(ctx, a.publisher, scope.Promoted(plan.Segment.ExpectedHeadID))
		}
		preview.Notify(ctx, a.publisher, scope.RunStarted())
		preview.Notify(ctx, a.publisher, scope.Status("working"))
	}
	return started, activityError(err)
}

// turnPreview routes lifecycle hints to viewers of the admitted branch.
func turnPreview(s database.AssistantSegment) preview.Scope {
	return preview.Scope{ConversationID: s.ConversationID, BranchID: s.BranchID, TurnID: s.TurnID}
}

// settleRequest ties the activity outcome to the exact turn and the last
// command the workflow has considered. Failure is a safe reason code.
// A saved answer can still prove success after an activity timeout.
type settleRequest struct {
	Segment database.AssistantSegment
	Through int64
	Failure string
	Failed  bool // Accepted from workers predating reason codes.
}

// Settle determines the final turn state from the saved answer, current
// access, any stop request and the activity outcome. It returns true once
// the turn is closed or gone. If the database can no longer confirm the
// decision from this snapshot, false asks the workflow to reconcile again.
func (a *activities) Settle(ctx context.Context, req settleRequest) (bool, error) {
	if req.Failed && req.Failure == "" {
		req.Failure = "generation_failed"
	}
	result, err := a.store.SettleTurn(ctx, req.Segment, req.Through, req.Failure)
	if err != nil {
		return false, activityError(err)
	}

	// Only announce a terminal outcome after the transaction commits.
	// The stored answer can win a race with cancellation or timeout.
	scope := turnPreview(req.Segment)
	switch result.State {
	case "complete":
		preview.Notify(ctx, a.publisher, scope.RunFinished(false))
	case "cancelled", "interrupted":
		preview.Notify(ctx, a.publisher, scope.RunFinished(true))
	case "failed":
		preview.Notify(ctx, a.publisher, scope.RunError())
	}
	if result.State != "" {
		preview.Notify(ctx, a.publisher, scope.Refresh())
	}
	return result.Closed, nil
}

// activityError keeps row contents and connection details out of Temporal
// history and worker logs. Preserve cancellation, avoid retrying decisions
// invalidated by a state change and let Temporal retry storage failures.
func activityError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return temporal.NewCanceledError()
	case conversationChanged(err):
		return temporal.NewNonRetryableApplicationError("conversation state changed", "ConversationChanged", nil)
	default:
		return temporal.NewApplicationError("conversation storage unavailable", "StorageUnavailable")
	}
}

// conversationChanged reports whether a fresh read of the conversation
// is required before this reservation can be used again.
func conversationChanged(err error) bool {
	return errors.Is(err, database.ErrAccessDenied) ||
		errors.Is(err, database.ErrArchived) ||
		errors.Is(err, database.ErrStaleTurn) ||
		errors.Is(err, database.ErrConversationNotFound) ||
		errors.Is(err, database.ErrConversationConflict) ||
		errors.Is(err, database.ErrInvalidConversation)
}
