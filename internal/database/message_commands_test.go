package database

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/id"
)

func TestMessageCommandReceipts(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "chat")
	require.NoError(t, c.Rename(ctx, owner, b.ConversationID, 0, "Manual title"))
	input := SendMessageInput{BranchID: b.ID, ClientMessageID: "first", Text: "First prompt"}
	first, err := c.SendMessage(ctx, owner, b.ConversationID, "send", input)
	require.NoError(t, err)

	for _, change := range []func(*SendMessageInput){
		func(in *SendMessageInput) { in.BranchID = id.New(id.PrefixBranch) },
		func(in *SendMessageInput) { in.ExpectedHeadID = id.New(id.PrefixMessage) },
		func(in *SendMessageInput) { in.TurnID = id.New(id.PrefixTurn) },
		func(in *SendMessageInput) { in.ClientMessageID = "different" },
		func(in *SendMessageInput) { in.Text += " " },
	} {
		changed := input
		change(&changed)
		_, err = c.SendMessage(ctx, owner, b.ConversationID, "send", changed)
		require.ErrorIs(t, err, ErrConversationConflict)
	}
	_, err = c.SendMessage(ctx, owner, b.ConversationID, "different-key", input)
	require.ErrorIs(t, err, ErrConversationConflict)
	require.ErrorIs(t, c.CancelInput(ctx, owner, b.ConversationID, first.CommandID, "send"), ErrConversationConflict)

	// A delivered send can still be queued for its turn.
	schemaExec(t, db, "", `UPDATE conversation_commands SET disposition = 'queued', applied_at = now()`)
	schemaExec(t, db, "", `UPDATE conversations SET applied_through = 1`)
	require.NoError(t, c.CancelInput(ctx, owner, b.ConversationID, first.CommandID, "cancel"))
	require.NoError(t, c.CancelInput(ctx, owner, b.ConversationID, first.CommandID, "cancel"))
	require.ErrorIs(t, c.CancelInput(ctx, owner, b.ConversationID, first.CommandID, "again"), ErrConversationConflict)
	var state string
	var applied bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT disposition, applied_at IS NOT NULL
		FROM conversation_commands WHERE command_id = $1`, first.CommandID).Scan(&state, &applied))
	require.Equal(t, "cancelled", state)
	require.True(t, applied)

	input.ClientMessageID = "second"
	second, err := c.SendMessage(ctx, owner, b.ConversationID, "next", input)
	require.NoError(t, err)
	require.Equal(t, int64(3), second.CommandSeq)
	require.ErrorIs(t, c.CancelInput(ctx, owner, b.ConversationID, second.CommandID, "cancel"), ErrConversationConflict)
	snapshot, err := c.Snapshot(ctx, owner, b.ConversationID, b.ID)
	require.NoError(t, err)
	require.Equal(t, "Manual title", snapshot.Conversation.Title)
	require.Equal(t, int64(3), snapshot.Conversation.EventSeq)
	require.Equal(t, int64(3), snapshot.Branch.LastEventSeq)
	require.Zero(t, snapshot.Branch.Revision)
	require.Empty(t, snapshot.Messages)
}

func TestFollowUpAcrossTurnCompletion(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b, err := c.Append(ctx, owner, initialBranch(t, c, owner, "chat"), userMessage("question"))
	require.NoError(t, err)
	sibling, err := c.Fork(ctx, owner, b, b.HeadMessageID)
	require.NoError(t, err)
	turn := seedTurn(t, db, b)
	send := func(key string, branch, head id.ID) (MessageReceipt, error) {
		return c.SendMessage(ctx, owner, b.ConversationID, key, SendMessageInput{
			BranchID: branch, ExpectedHeadID: head, TurnID: turn, ClientMessageID: key, Text: "follow up",
		})
	}
	checkTarget := func(seq int64, head, target id.ID) {
		t.Helper()
		var queuedHead, queuedTurn, commandTurn id.ID
		require.NoError(t, db.QueryRowContext(ctx, `SELECT expected_head_id, target_turn_id, target_ids->>'turnId'
			FROM pending_inputs JOIN conversation_commands USING (conversation_id, command_seq)
			WHERE conversation_id = $1 AND command_seq = $2`, b.ConversationID, seq).
			Scan(&queuedHead, &queuedTurn, &commandTurn))
		require.Equal(t, head, queuedHead)
		require.Equal(t, target, queuedTurn)
		require.Equal(t, target, commandTurn)
	}
	_, err = send("wrong-branch", sibling.ID, b.HeadMessageID)
	require.ErrorIs(t, err, ErrConversationNotFound)
	first, err := send("before", b.ID, b.HeadMessageID)
	require.NoError(t, err)
	checkTarget(1, b.HeadMessageID, turn)

	answer := NewMessage{ID: id.New(id.PrefixMessage), Role: "assistant", TurnID: turn, Content: "answer", Disposition: "complete"}
	require.NoError(t, c.withTurn(ctx, scopeFor(owner, b, turn), func(tx DB, current Conversation, branch Branch) error {
		_, err := appendMessage(ctx, tx, current, branch, answer, c.timestamp())
		return err
	}))
	_, err = send("saving", b.ID, b.HeadMessageID)
	require.NoError(t, err)
	checkTarget(2, answer.ID, turn)

	schemaExec(t, db, "", `UPDATE turns SET state = 'complete', ended_at = now() WHERE id = $1`, turn)
	_, err = send("late", b.ID, b.HeadMessageID)
	require.NoError(t, err)
	checkTarget(3, answer.ID, id.Nil)
	_, err = send("seen-answer", b.ID, answer.ID)
	require.NoError(t, err)
	checkTarget(4, answer.ID, id.Nil)
	_, err = send("stale", b.ID, id.Nil)
	require.ErrorIs(t, err, ErrConversationConflict)

	next := b
	next.HeadMessageID = answer.ID
	seedTurn(t, db, next)
	_, err = send("superseded", b.ID, answer.ID)
	require.ErrorIs(t, err, ErrConversationConflict)
	retry, err := send("before", b.ID, b.HeadMessageID)
	require.NoError(t, err)
	require.Equal(t, first, retry)
}
