package database

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

// TestSavedConversationProgress checks that sidebar and detail agree on
// progress while history, queued inputs and read markers remain branch-local.
func TestSavedConversationProgress(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	root, err := c.Append(ctx, owner, initialBranch(t, c, owner, "chat"), userMessage("shared"))
	require.NoError(t, err)
	fork, err := c.Fork(ctx, owner, root, root.HeadMessageID)
	require.NoError(t, err)
	chat := root.ConversationID
	snapshot := func(branch id.ID, status string, unread id.ID) ConversationSnapshot {
		t.Helper()
		s, err := c.Snapshot(ctx, owner, chat, branch)
		require.NoError(t, err)
		require.Equal(t, status, s.Conversation.Status)
		require.Equal(t, unread, s.Conversation.UnreadBranchID)
		page, _, err := c.List(ctx, owner, false, nil, 10)
		require.NoError(t, err)
		require.Equal(t, []Conversation{s.Conversation}, page)
		return s
	}

	// Inputs are visible in command order before any worker picks them
	// up. Each branch sees its own queue and the shared history.
	initial := snapshot(root.ID, "idle", id.Nil)
	require.Nil(t, initial.Turn)
	require.Equal(t, id.Nil, initial.Conversation.LastActiveBranchID)
	first := queuePrompt(t, c, owner, root, "first")
	second := queuePrompt(t, c, owner, root, "second")
	other := queuePrompt(t, c, owner, fork, "other")
	queued := snapshot(root.ID, "queued", fork.ID)
	require.Equal(t, initial.Messages, queued.Messages)
	require.Len(t, queued.QueuedInputs, 2)
	for i, receipt := range []MessageReceipt{first, second} {
		in := queued.QueuedInputs[i]
		require.Equal(t, receipt.CommandID, in.CommandID)
		require.Equal(t, receipt.CommandSeq, in.CommandSeq)
		require.Equal(t, receipt.MessageID, in.MessageID)
		require.Equal(t, root.ID, in.BranchID)
		require.Equal(t, []string{"first", "second"}[i], in.ClientMessageID)
		require.Equal(t, in.ClientMessageID, in.Content)
		require.False(t, in.CreatedAt.IsZero())
	}

	// Acknowledging the newest branch reveals earlier unread work while
	// the fork remains the most recent destination for a caught-up reader.
	_, err = c.MarkSeen(ctx, owner, chat, fork.ID, queued.Conversation.EventSeq)
	require.NoError(t, err)
	seen := snapshot(fork.ID, "queued", root.ID)
	require.Equal(t, fork.ID, seen.Conversation.LastActiveBranchID)
	require.Len(t, seen.QueuedInputs, 1)
	require.Equal(t, other.MessageID, seen.QueuedInputs[0].MessageID)

	// Promotion moves the first input from the queue into the transcript.
	// A sibling sees the chat's activity but no turn on its own branch.
	state, err := c.Reconcile(ctx, chat, nil)
	require.NoError(t, err)
	require.NotNil(t, state.Next)
	started, err := c.StartTurn(ctx, *state.Next)
	require.NoError(t, err)
	require.True(t, started)
	active := snapshot(root.ID, "running", root.ID)
	require.Equal(t, root.ID, active.Conversation.LastActiveBranchID)
	require.Len(t, active.Messages, 2)
	require.Equal(t, first.MessageID, active.Messages[1].ID)
	require.Len(t, active.QueuedInputs, 1)
	require.Equal(t, second.MessageID, active.QueuedInputs[0].MessageID)
	require.NotNil(t, active.Turn)
	require.Equal(t, state.Next.Segment.TurnID, active.Turn.ID)
	require.Equal(t, first.MessageID, active.Turn.InputHeadID)
	require.Equal(t, "running", active.Turn.State)
	require.Nil(t, active.Turn.EndedAt)
	require.Nil(t, snapshot(fork.ID, "running", root.ID).Turn)

	// After withdrawal and failure, a reload recovers the terminal state
	// and reason without receiving any live notification.
	require.NoError(t, c.CancelInput(ctx, owner, chat, second.CommandID, "cancel-second"))
	require.NoError(t, c.CancelInput(ctx, owner, chat, other.CommandID, "cancel-other"))
	segment := state.Next.Segment
	state, err = c.Reconcile(ctx, chat, &segment)
	require.NoError(t, err)
	_, err = c.SettleTurn(ctx, segment, state.Through, "generation_failed")
	require.NoError(t, err)
	finished := snapshot(root.ID, "failed", root.ID)
	require.Empty(t, finished.QueuedInputs)
	require.NotNil(t, finished.Turn)
	require.Equal(t, "failed", finished.Turn.State)
	require.Equal(t, "generation_failed", finished.Turn.Reason)
	require.NotNil(t, finished.Turn.EndedAt)
}

// TestStreamAccess exercises visibility changes between passive checks.
func TestStreamAccess(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	chat := initialBranch(t, c, owner, "chat").ConversationID

	// An unrelated account cannot distinguish the chat from a missing one.
	before, err := c.StreamAccess(ctx, owner, chat)
	require.NoError(t, err)
	_, err = c.StreamAccess(ctx, conversationOwner(t, db), chat)
	require.ErrorIs(t, err, ErrConversationNotFound)

	// Archive suspends delivery. Restoring before a subscriber checks
	// again still changes the execution epoch.
	schemaExec(t, db, "", "UPDATE conversations SET archived_at = now(), execution_epoch = execution_epoch + 1")
	_, err = c.StreamAccess(ctx, owner, chat)
	require.ErrorIs(t, err, ErrArchived)
	archived, _, err := c.List(ctx, owner, true, nil, 10)
	require.NoError(t, err)
	require.Len(t, archived, 1)
	require.Equal(t, "archived", archived[0].Status)
	schemaExec(t, db, "", "UPDATE conversations SET archived_at = NULL")
	after, err := c.StreamAccess(ctx, owner, chat)
	require.NoError(t, err)
	require.Greater(t, after, before)

	// Only the operator can revoke the account. Keep stream checks on
	// the application's runtime pool throughout the visibility changes.
	cfg := dbtest.Admin(t)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT current_database()").Scan(&cfg.Database))
	cfg.Options += "&role=chatz_operator"
	operator, err := cfg.Connect()
	require.NoError(t, err)
	defer operator.Close()
	require.NoError(t, NewAccounts(operator, time.Now).RevokeUser(ctx, owner))
	_, err = c.StreamAccess(ctx, owner, chat)
	require.ErrorIs(t, err, ErrAccessDenied)

	// A deleted conversation disappears from the lookup entirely.
	schemaExec(t, db, "", "UPDATE conversations SET deleted_at = now()")
	_, err = c.StreamAccess(ctx, owner, chat)
	require.ErrorIs(t, err, ErrConversationNotFound)
}
