// Package relay wakes a Temporal coordinator for committed conversation
// commands. Delivery runs in the worker process, outside workflow execution.
package relay

import (
	"context"
	"log/slog"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
)

const (
	WorkflowName = "Conversation.v1"
	TaskQueue    = "chatz-conversations"
	SignalName   = "commands_available"
)

// The relay supplies only the conversation ID. A coordinator can checkpoint
// the cursor and pinned agent version when continuing as new.
type Input struct {
	ConversationID id.ID  `json:"conversationId"`
	AppliedThrough int64  `json:"appliedThrough,omitempty"`
	AgentVersion   string `json:"agentVersion,omitempty"`
}

// Through is a hint. The coordinator reads the inbox from applied_through.
type CommandsAvailable struct {
	Through int64 `json:"through"`
}

func WorkflowID(conversation id.ID) string {
	return "conversation/" + conversation.String()
}

func signal(ctx context.Context, temporal client.Client, conversation id.ID, through int64) error {
	workflowID := WorkflowID(conversation)
	options := client.StartWorkflowOptions{
		ID: workflowID, TaskQueue: TaskQueue,
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
	}
	_, err := temporal.SignalWithStartWorkflow(ctx, workflowID, SignalName, CommandsAvailable{Through: through},
		options, WorkflowName, Input{ConversationID: conversation})
	return err
}

type Relay struct {
	store    *database.Conversations
	temporal client.Client
	logger   *slog.Logger
}

func New(store *database.Conversations, temporal client.Client, logger *slog.Logger) *Relay {
	return &Relay{store: store, temporal: temporal, logger: logger}
}

// Run drains ready conversations, polling when idle. Log only transitions,
// without exposing database or RPC diagnostics.
func (r *Relay) Run(ctx context.Context) {
	unavailable := false
	for ctx.Err() == nil {
		leased, err := r.deliver(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil && !unavailable {
			unavailable = true
			r.logger.Warn("command delivery failed, will retry")
		}
		if leased && err == nil {
			if unavailable {
				unavailable = false
				r.logger.Info("command delivery recovered")
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Bound the whole attempt inside the lease, leaving time after the RPC to
// schedule the next attempt. A crash or failed write leaves an expiring lease.
func (r *Relay) deliver(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lease, err := r.store.LeaseCommands(ctx)
	if err != nil || lease == nil {
		return false, err
	}
	rpc, stop := context.WithTimeout(ctx, 5*time.Second)
	err = signal(rpc, r.temporal, lease.ConversationID, lease.Through)
	stop()
	if finishErr := r.store.FinishDelivery(ctx, *lease, err == nil); finishErr != nil {
		return true, finishErr
	}
	return true, err
}
