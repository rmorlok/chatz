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

type activities struct {
	store *database.Conversations
}

type reconcileRequest struct {
	Input   relay.Input
	Running *database.AssistantSegment
}

func (a *activities) Reconcile(ctx context.Context, req reconcileRequest) (database.CoordinatorState, error) {
	state, err := a.store.Reconcile(ctx, req.Input.ConversationID, req.Running)
	return state, activityError(err)
}

func (a *activities) Start(ctx context.Context, plan database.TurnPlan) (bool, error) {
	started, err := a.store.StartTurn(ctx, plan)
	return started, activityError(err)
}

type generateRequest struct {
	Segment      database.AssistantSegment
	AgentVersion string
}

// Generate exercises the answer reservation and commit path without calling
// a provider. The answer and all preview data stay inside this activity.
func (a *activities) Generate(
	ctx context.Context,
	req generateRequest,
) error {
	if req.AgentVersion != stubVersion {
		return temporal.NewNonRetryableApplicationError("unsupported agent version", "UnsupportedAgent", nil)
	}

	saved, err := a.store.AssistantSaved(ctx, req.Segment)
	if err != nil || saved {
		return activityError(err)
	}

	g := answer.Start(ctx, nil, req.Segment)
	g.Append(ctx, "This is a stub response.")
	return activityError(g.Save(ctx, a.store))
}

type settleRequest struct {
	Segment database.AssistantSegment
	Through int64
	Failed  bool
}

func (a *activities) Settle(ctx context.Context, req settleRequest) (bool, error) {
	settled, err := a.store.SettleTurn(ctx, req.Segment, req.Through, req.Failed)
	return settled, activityError(err)
}

// Raw database errors can contain row contents or connection details.
// Only fixed, safe messages may reach Temporal history and worker logs.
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
