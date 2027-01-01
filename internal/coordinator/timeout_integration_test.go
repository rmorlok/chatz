package coordinator

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/rmorlok/chatz/internal/agent"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/relay"
)

// TestTemporalHeartbeatTimeoutAfterSave loses the worker's completion reply
// after commit. Temporal must retry promptly and reuse the saved answer.
func TestTemporalHeartbeatTimeoutAfterSave(t *testing.T) {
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

	// Queue one prompt for the production coordinator to admit.
	owner, chat, _ := queuePrompt(t, db, store)

	// Intercept only Generate. ErrResultPending leaves the first attempt
	// open on the server with no worker left to send further heartbeats.
	model := agent.NewScripted()
	a := &activities{store: store, model: model}
	queue := relay.TaskQueue + "-" + owner.String()
	w := worker.New(c, queue, worker.Options{})
	w.RegisterWorkflowWithOptions(Conversation, workflow.RegisterOptions{Name: relay.WorkflowName})
	w.RegisterActivityWithOptions(a.Reconcile, activity.RegisterOptions{Name: reconcileName})
	w.RegisterActivityWithOptions(a.Start, activity.RegisterOptions{Name: startName})
	w.RegisterActivityWithOptions(a.Settle, activity.RegisterOptions{Name: settleName})
	w.RegisterActivityWithOptions(func(ctx context.Context, req generateRequest) (generateResult, error) {
		result, err := a.Generate(ctx, req)
		assert.NoError(t, err)
		assert.Equal(t, req.Segment.MessageID, result.MessageID)
		if activity.GetInfo(ctx).Attempt == 1 && err == nil {
			return generateResult{}, activity.ErrResultPending
		}
		return result, err
	}, activity.RegisterOptions{Name: generateName})
	require.NoError(t, w.Start())
	defer w.Stop()

	// Settlement must happen well before the two-minute attempt deadline.
	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: relay.WorkflowID(chat.ConversationID), TaskQueue: queue,
	}, relay.WorkflowName, relay.Input{ConversationID: chat.ConversationID})
	require.NoError(t, err)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = c.TerminateWorkflow(cleanup, run.GetID(), run.GetRunID(), "timeout test cleanup")
	}()
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		var state string
		require.NoError(check, db.QueryRowContext(ctx, "SELECT state FROM turns WHERE conversation_id = $1",
			chat.ConversationID).Scan(&state))
		require.Equal(check, "complete", state)
	}, 20*time.Second, 100*time.Millisecond)
	require.Equal(t, 1, model.Calls())

	// The successful attempt records why its predecessor ended. Check
	// that reason directly instead of inferring it from elapsed time.
	events := c.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var scheduled int64
	for events.HasNext() {
		event, err := events.Next()
		require.NoError(t, err)
		if event.GetActivityTaskScheduledEventAttributes().GetActivityType().GetName() == generateName {
			scheduled = event.GetEventId()
		}
		started := event.GetActivityTaskStartedEventAttributes()
		if scheduled != 0 && started.GetScheduledEventId() == scheduled && started.GetAttempt() == 2 {
			failure := started.GetLastFailure().GetTimeoutFailureInfo()
			require.Equal(t, enumspb.TIMEOUT_TYPE_HEARTBEAT, failure.GetTimeoutType())
			return
		}
	}
	t.Fatal("missing Generate retry in workflow history")
}
