package coordinator

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"

	"github.com/rmorlok/chatz/internal/agent"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/relay"
)

// waitingModel simulates a provider still opening its stream. It reports
// cancellation to the test and waits for permission to finish cleanup.
type waitingModel struct {
	cancelled chan error
	release   <-chan struct{}
}

// Stream holds the activity inside provider setup, before any token or
// stream callback could drive a heartbeat. Release also unblocks teardown.
func (m waitingModel) Stream(ctx context.Context, _ agent.Request) (agent.Stream, error) {
	select {
	case <-ctx.Done():
		m.cancelled <- ctx.Err()
		<-m.release
	case <-m.release:
	}
	return nil, context.Canceled
}

// TestTemporalStopBeforeFirstToken exercises real heartbeat delivery and
// cancellation while a provider has yet to return a stream.
func TestTemporalStopBeforeFirstToken(t *testing.T) {
	address := os.Getenv("CHATZ_TEST_TEMPORAL_ADDRESS")
	if address == "" {
		t.Skip("set CHATZ_TEST_TEMPORAL_ADDRESS to a test server with a chatz namespace")
	}
	db := dbtest.New(t)
	store := database.NewConversations(db, time.Now)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	c, err := client.DialContext(ctx, client.Options{HostPort: address, Namespace: "chatz"})
	require.NoError(t, err)
	defer c.Close()

	// Isolate this worker so only our blocked provider can claim the turn.
	owner, chat, receipt := queuePrompt(t, db, store)
	queue := relay.TaskQueue + "-" + owner.String()
	release := make(chan struct{})
	model := waitingModel{cancelled: make(chan error, 1), release: release}
	w, _ := newWorker(c, queue, &activities{store: store, model: model})
	require.NoError(t, w.Start())
	defer w.Stop()
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()

	// Wake the coordinator using the relay contract.
	workflowID := relay.WorkflowID(chat.ConversationID)
	wake := relay.CommandsAvailable{Through: receipt.CommandSeq}
	run, err := c.SignalWithStartWorkflow(ctx, workflowID, relay.SignalName, wake,
		client.StartWorkflowOptions{ID: workflowID, TaskQueue: queue},
		relay.WorkflowName, relay.Input{ConversationID: chat.ConversationID})
	require.NoError(t, err)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = c.TerminateWorkflow(cleanup, workflowID, run.GetRunID(), "stop test cleanup")
	}()

	// Observe two distinct heartbeats on the first attempt. No prompt or
	// draft text should be sent to Temporal in the heartbeat details.
	var first time.Time
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		desc, err := c.DescribeWorkflowExecution(ctx, workflowID, run.GetRunID())
		require.NoError(check, err)
		require.Len(check, desc.PendingActivities, 1)
		pending := desc.PendingActivities[0]
		require.Equal(check, generateName, pending.GetActivityType().GetName())
		require.EqualValues(check, 1, pending.GetAttempt())
		require.Empty(check, pending.GetHeartbeatDetails().GetPayloads())
		require.NotNil(check, pending.GetLastHeartbeatTime())
		beat := pending.GetLastHeartbeatTime().AsTime()
		if first.IsZero() {
			first = beat
		}
		require.True(check, beat.After(first))
	}, 10*time.Second, 100*time.Millisecond)

	// Simulate the durable Stop transition and wake the blocked coordinator.
	var turn id.ID
	require.NoError(t, db.QueryRowContext(ctx, `UPDATE turns SET state = 'stopping'
		WHERE conversation_id = $1 AND state = 'running' RETURNING id`, chat.ConversationID).Scan(&turn))
	require.NoError(t, c.SignalWorkflow(ctx, workflowID, run.GetRunID(), relay.SignalName, wake))
	select {
	case err := <-model.cancelled:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(8 * time.Second):
		t.Fatal("provider did not receive cancellation")
	}

	// Cancellation is acknowledged by the provider, but its activity is
	// still running. The slot must remain occupied through cleanup.
	var state string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT state FROM turns WHERE id = $1", turn).Scan(&state))
	require.Equal(t, "stopping", state)
	finish()

	// Only after the provider returns can the workflow settle. The original
	// input remains the branch head without an empty assistant message.
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		var status string
		require.NoError(check, db.QueryRowContext(ctx, "SELECT state FROM turns WHERE id = $1", turn).Scan(&status))
		require.Equal(check, "cancelled", status)
	}, 5*time.Second, 25*time.Millisecond)
	snapshot, err := store.Snapshot(ctx, owner, chat.ConversationID, chat.BranchID)
	require.NoError(t, err)
	require.Len(t, snapshot.Messages, 1)
	require.Equal(t, receipt.MessageID, snapshot.Branch.HeadMessageID)
}
