package coordinator

import (
	"context"
	"errors"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/rmorlok/chatz/internal/answer"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/relay"
)

const (
	reconcileName = "Conversation.Reconcile.v1"
	startName     = "Conversation.StartTurn.v1"
	generateName  = "Conversation.Generate.v1"
	settleName    = "Conversation.SettleTurn.v1"
)

// NewWorker returns the poller and a channel closed on fatal polling failure.
// The caller must still call Stop to wait for SDK cleanup.
func NewWorker(
	c client.Client,
	store *database.Conversations,
) (worker.Worker, <-chan struct{}) {
	return newWorker(c, store, relay.TaskQueue)
}

// newWorker registers the conversation loop and the four activities it
// schedules on the same task queue. Tests can supply an isolated queue.
func newWorker(
	c client.Client,
	store *database.Conversations,
	queue string,
) (worker.Worker, <-chan struct{}) {
	failed := make(chan struct{})
	w := worker.New(
		c,
		queue,
		worker.Options{
			// The SDK invokes this once, possibly after shutdown has begun.
			OnFatalError: func(error) { close(failed) },
		},
	)

	w.RegisterWorkflowWithOptions(
		Conversation,
		workflow.RegisterOptions{Name: relay.WorkflowName},
	)

	a := &activities{
		store: store,
	}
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

// activities owns the database operations behind the workflow's decisions.
// Temporal records activity arguments, results and failures in history.
// Pass IDs and outcomes across that boundary and keep message text here.
type activities struct {
	store *database.Conversations
}

// reconcileRequest combines the workflow checkpoint with the reservation
// for any step the workflow is still tracking. Running can be nil even when
// the database has an open turn, for example after a failed run is replaced.
type reconcileRequest struct {
	Input   relay.Input
	Running *database.AssistantSegment
}

// Reconcile brings the workflow up to date with the saved chat. Each call
// starts after PostgreSQL's last applied command, so losing an activity reply
// after commit cannot cause the next attempt to apply that page twice.
//
// The result identifies an open turn or, when caught up and idle, proposes
// the next input. The proposal includes fresh turn and answer IDs. Recording
// them here gives every retry of Start the same IDs without drawing random
// values in workflow code.
func (a *activities) Reconcile(ctx context.Context, req reconcileRequest) (database.CoordinatorState, error) {
	state, err := a.store.Reconcile(ctx, req.Input.ConversationID, req.Running)
	return state, activityError(err)
}

// Start admits a queued input. Admission moves the user's text into the
// branch transcript and opens a running turn in the same transaction.
// True confirms this plan was admitted, including by a previous attempt.
// False with no error tells the workflow to discard the plan and reconcile.
func (a *activities) Start(ctx context.Context, plan database.TurnPlan) (bool, error) {
	started, err := a.store.StartTurn(ctx, plan)
	return started, activityError(err)
}

// generateRequest pins the agent version and the identity of the assistant
// message across retries. An attempt that needs to regenerate starts with
// an empty buffer so it cannot mix text from different attempts.
type generateRequest struct {
	Segment      database.AssistantSegment
	AgentVersion string
}

// Generate produces one assistant segment. The stub takes the same path to
// save the final message as a model would, without contacting a provider.
// Saving advances the branch head and leaves the turn open for Settle.
func (a *activities) Generate(
	ctx context.Context,
	req generateRequest,
) error {
	if req.AgentVersion != stubVersion {
		return temporal.NewNonRetryableApplicationError("unsupported agent version", "UnsupportedAgent", nil)
	}

	// An earlier attempt may have committed its answer and lost the reply
	// to Temporal. Reuse that answer. Otherwise the store checks that the
	// turn, parent message and access permissions still allow generation.
	saved, err := a.store.AssistantSaved(ctx, req.Segment)
	if err != nil || saved {
		return activityError(err)
	}

	// The nil publisher disables live previews. Append buffers text in
	// memory. Only Save writes the full answer after rechecking the turn.
	g := answer.Start(ctx, nil, req.Segment)
	g.Append(ctx, "This is a stub response.")
	return activityError(g.Save(ctx, a.store))
}

// settleRequest ties the activity outcome to the exact turn and the last
// command the workflow has considered. Failed describes Generate's result.
// A saved answer can still prove success after an activity timeout.
type settleRequest struct {
	Segment database.AssistantSegment
	Through int64
	Failed  bool
}

// Settle determines the final turn state from the saved answer, current
// access, any stop request and the activity outcome. It returns true once
// the turn is closed or gone. If the database can no longer confirm the
// decision from this snapshot, false asks the workflow to reconcile again.
func (a *activities) Settle(ctx context.Context, req settleRequest) (bool, error) {
	settled, err := a.store.SettleTurn(ctx, req.Segment, req.Through, req.Failed)
	return settled, activityError(err)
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
	case errors.Is(err, database.ErrAccessDenied),
		errors.Is(err, database.ErrArchived),
		errors.Is(err, database.ErrStaleTurn),
		errors.Is(err, database.ErrConversationNotFound),
		errors.Is(err, database.ErrConversationConflict),
		errors.Is(err, database.ErrInvalidConversation):
		return temporal.NewNonRetryableApplicationError("conversation state changed", "ConversationChanged", nil)
	default:
		return temporal.NewApplicationError("conversation storage unavailable", "StorageUnavailable")
	}
}
