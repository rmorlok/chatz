package coordinator

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/rmorlok/chatz/internal/agent"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/relay"
)

// TestTemporalCoordinatorReplay uses real activities and replays both completed
// histories without a database or activity implementations in the replayer.
func TestTemporalCoordinatorReplay(t *testing.T) {
	address := os.Getenv("CHATZ_TEST_TEMPORAL_ADDRESS")
	if address == "" {
		t.Skip("set CHATZ_TEST_TEMPORAL_ADDRESS to a test server with a chatz namespace")
	}
	db := dbtest.New(t)
	store := database.NewConversations(db, time.Now)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	c, err := client.DialContext(ctx, client.Options{HostPort: address, Namespace: "chatz"})
	require.NoError(t, err)
	defer c.Close()
	owner := id.New(id.PrefixUser)
	// Keep the worker off the shared queue used by relay-only tests.
	queue := relay.TaskQueue + "-" + owner.String()
	w, _ := newWorker(c, queue, &activities{store: store, model: agent.NewScripted()})
	require.NoError(t, w.Start())
	defer w.Stop()

	_, err = db.ExecContext(ctx, `INSERT INTO users (id, display_name, email, created_at)
		VALUES ($1, 'Owner', 'owner@example.test', now())`, owner)
	require.NoError(t, err)
	a, err := store.Create(ctx, owner, "a", "")
	require.NoError(t, err)
	b, err := store.Create(ctx, owner, "b", "")
	require.NoError(t, err)
	const prompt = "private prompt for replay test"
	const reply = "This is a scripted response."
	send := func(chat database.CreatedConversation, key string, parent id.ID) id.ID {
		t.Helper()
		receipt, err := store.SendMessage(ctx, owner, chat.ConversationID, key, database.SendMessageInput{
			BranchID: chat.BranchID, ClientMessageID: key, ExpectedHeadID: parent, Text: prompt + " " + key,
		})
		require.NoError(t, err)
		return receipt.MessageID
	}
	wake := func(chat database.CreatedConversation, through int64) client.WorkflowRun {
		t.Helper()
		workflowID := "conversation/" + chat.ConversationID.String()
		run, err := c.SignalWithStartWorkflow(ctx, workflowID,
			relay.SignalName, relay.CommandsAvailable{Through: through}, client.StartWorkflowOptions{
				ID: workflowID, TaskQueue: queue,
				WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
				WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
			}, relay.WorkflowName, relay.Input{ConversationID: chat.ConversationID})
		require.NoError(t, err)
		return run
	}
	runs := make(map[id.ID]client.WorkflowRun)
	awaitIdle := func(chat database.CreatedConversation, prompts ...id.ID) id.ID {
		t.Helper()
		run := runs[chat.ConversationID]
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			var complete int
			err := db.QueryRowContext(ctx, "SELECT count(*) FROM turns WHERE conversation_id = $1 AND state = 'complete'",
				chat.ConversationID).Scan(&complete)
			require.NoError(check, err)
			require.Equal(check, len(prompts), complete)
			// The last commit can precede the workflow returning to its signal wait.
			desc, err := c.DescribeWorkflowExecution(ctx, run.GetID(), run.GetRunID())
			require.NoError(check, err)
			require.Equal(check, enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, desc.WorkflowExecutionInfo.Status)
			require.Empty(check, desc.PendingActivities)
			require.Nil(check, desc.PendingWorkflowTask)
		}, 10*time.Second, 25*time.Millisecond)
		var through, applied, pending int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT applied_through,
			(SELECT count(*) FROM conversation_commands WHERE conversation_id = $1 AND applied_at IS NOT NULL),
			(SELECT count(*) FROM pending_inputs WHERE conversation_id = $1)
			FROM conversations WHERE id = $1`, chat.ConversationID).Scan(&through, &applied, &pending))
		require.Equal(t, len(prompts), through)
		require.Equal(t, through, applied)
		require.Zero(t, pending)
		s, err := store.Snapshot(ctx, owner, chat.ConversationID, chat.BranchID)
		require.NoError(t, err)
		require.Len(t, s.Messages, len(prompts)*2)
		for i, msg := range prompts {
			input, answer := s.Messages[2*i], s.Messages[2*i+1]
			require.Equal(t, msg, input.ID)
			require.Equal(t, input.TurnID, answer.TurnID)
			require.Equal(t, reply, answer.Content)
		}
		return s.Branch.HeadMessageID
	}

	first := send(a, "first", id.Nil)
	other := send(b, "other", id.Nil)
	queued := send(b, "queued", id.Nil)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		for _, run := range runs {
			_ = c.TerminateWorkflow(cleanup, run.GetID(), run.GetRunID(), "coordinator test cleanup")
		}
	}()

	// One busy conversation cannot prevent an independent chat from finishing.
	lock, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer lock.Rollback()
	_, err = lock.ExecContext(ctx, "SELECT id FROM conversations WHERE id = $1 FOR UPDATE", a.ConversationID)
	require.NoError(t, err)
	runs[a.ConversationID] = wake(a, 1)
	require.Equal(t, runs[a.ConversationID].GetRunID(), wake(a, 1).GetRunID())
	runs[b.ConversationID] = wake(b, 1)
	awaitIdle(b, other, queued)
	require.NoError(t, lock.Commit())
	head := awaitIdle(a, first)

	// Even a stale hint must discover the next committed command after idle.
	second := send(a, "second", head)
	run := runs[a.ConversationID]
	require.NoError(t, c.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), relay.SignalName, relay.CommandsAvailable{Through: 1}))
	awaitIdle(a, first, second)
	require.Equal(t, run.GetRunID(), wake(a, 2).GetRunID())

	// Retry a saved segment in the same workflow. Repeated signals must
	// produce one answer on the new branch and leave the source untouched.
	source, err := store.Snapshot(ctx, owner, a.ConversationID, a.BranchID)
	require.NoError(t, err)
	retry, err := store.RetryTurn(ctx, owner, a.ConversationID, source.Turn.ID, "retry")
	require.NoError(t, err)
	for range 2 {
		require.Equal(t, run.GetRunID(), wake(a, retry.CommandSeq).GetRunID())
	}
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		fork, err := store.Snapshot(ctx, owner, a.ConversationID, retry.BranchID)
		require.NoError(check, err)
		require.NotNil(check, fork.Turn)
		require.Equal(check, retry.TurnID, fork.Turn.ID)
		require.Equal(check, "complete", fork.Turn.State)
		require.Len(check, fork.Messages, 4)
		require.Equal(check, source.Messages[:3], fork.Messages[:3])
		require.NotEqual(check, source.Messages[3].ID, fork.Messages[3].ID)
		require.Equal(check, reply, fork.Messages[3].Content)
	}, 10*time.Second, 25*time.Millisecond)
	original, err := store.Snapshot(ctx, owner, a.ConversationID, a.BranchID)
	require.NoError(t, err)
	require.Equal(t, source.Messages, original.Messages)

	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflowWithOptions(Conversation, workflow.RegisterOptions{Name: relay.WorkflowName})
	for conversation, run := range runs {
		_, err := db.ExecContext(ctx, "UPDATE conversations SET deleted_at = now(), execution_epoch = execution_epoch + 1 WHERE id = $1", conversation)
		require.NoError(t, err)
		require.NoError(t, c.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), relay.SignalName, relay.CommandsAvailable{Through: 1}))
		require.NoError(t, run.Get(ctx, nil))
		delete(runs, conversation)

		events := c.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		history := &historypb.History{}
		for events.HasNext() {
			event, err := events.Next()
			require.NoError(t, err)
			history.Events = append(history.Events, event)
		}
		// Search the binary history, including failure details and raw payloads.
		raw, err := history.Marshal()
		require.NoError(t, err)
		for _, text := range []string{prompt, reply, "a scripted response.", "You are the Chatz assistant"} {
			require.False(t, bytes.Contains(raw, []byte(text)), "chat text leaked into Temporal history")
		}
		require.NoError(t, replayer.ReplayWorkflowHistoryWithOptions(nil, history, worker.ReplayWorkflowHistoryOptions{
			OriginalExecution: workflow.Execution{ID: run.GetID(), RunID: run.GetRunID()},
		}))
	}
}
