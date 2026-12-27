package database

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/id"
)

func TestLeaseCommittedPrefix(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := runtimeDB(t)
	owner := conversationOwner(t, db)
	now := time.Now().UTC()
	c := NewConversations(db, func() time.Time { return now })
	b := initialBranch(t, c, owner, "chat")
	_, err := c.SendMessage(ctx, owner, b.ConversationID, "first", SendMessageInput{
		BranchID: b.ID, ClientMessageID: "first", Text: "hello",
	})
	require.NoError(t, err)

	// A competing claim skips a locked row instead of waiting on it.
	require.NoError(t, Transaction(ctx, db, nil, func(tx DB) error {
		_, err := tx.ExecContext(ctx, "SELECT command_seq FROM conversation_commands FOR UPDATE")
		require.NoError(t, err)
		lease, err := c.LeaseCommands(ctx)
		require.NoError(t, err)
		require.Nil(t, lease)
		return nil
	}))

	// Use a second connection to claim work while a newer command is
	// uncommitted. Both claims intentionally have the same expiry.
	var first *CommandLease
	err = c.withConversation(ctx, owner, b.ConversationID, func(tx DB, current Conversation) error {
		cmd := command{id: id.New(id.PrefixCommand), key: "archive", kind: "archive",
			hash: digest("archive"), receipt: []byte("{}")}
		require.NoError(t, recordCommand(ctx, tx, current, b.ID, cmd, c.timestamp()))
		first, err = c.LeaseCommands(ctx)
		require.NoError(t, err)
		require.NotNil(t, first)
		require.Equal(t, int64(1), first.Through)
		return nil
	})
	require.NoError(t, err)
	second, err := c.LeaseCommands(ctx)
	require.NoError(t, err)
	require.NotNil(t, second)
	require.Equal(t, int64(2), second.Through)
	require.NoError(t, c.FinishDelivery(ctx, *first, true))
	var held bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT lease_until IS NOT NULL
		FROM conversation_commands WHERE command_seq = 2`).Scan(&held))
	require.True(t, held)
}

func TestCommandRedelivery(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	owner := conversationOwner(t, db)
	now := time.Now().UTC()
	c := NewConversations(db, func() time.Time { return now })
	b := initialBranch(t, c, owner, "chat")
	_, err := c.SendMessage(ctx, owner, b.ConversationID, "send", SendMessageInput{
		BranchID: b.ID, ClientMessageID: "first", Text: "hello",
	})
	require.NoError(t, err)
	claim := func() *CommandLease {
		t.Helper()
		lease, err := c.LeaseCommands(ctx)
		require.NoError(t, err)
		return lease
	}
	old := claim()
	require.NotNil(t, old)
	now = old.until
	fresh := claim()
	require.NotNil(t, fresh)
	require.NoError(t, c.FinishDelivery(ctx, *old, true))
	require.NoError(t, c.FinishDelivery(ctx, *fresh, false))
	for _, seconds := range []int{1, 2, 4, 8, 16, 30, 30} {
		now = now.Add(time.Duration(seconds)*time.Second - time.Microsecond)
		require.Nil(t, claim())
		now = now.Add(time.Microsecond)
		retry := claim()
		require.NotNil(t, retry)
		require.NoError(t, c.FinishDelivery(ctx, *retry, false))
	}
	now = now.Add(30 * time.Second)
	lease := claim()
	require.NotNil(t, lease)
	require.NoError(t, c.FinishDelivery(ctx, *lease, true))
	now = now.Add(time.Minute - time.Microsecond)
	require.Nil(t, claim())
	now = now.Add(time.Microsecond)
	require.NotNil(t, claim())
}

func TestTerminalDelivery(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	empty := initialBranch(t, c, owner, "empty")
	require.NoError(t, c.Rename(ctx, owner, empty.ConversationID, 0, "Renamed"))
	_, err := c.MarkSeen(ctx, owner, empty.ConversationID, empty.ID, 0)
	require.NoError(t, err)
	lease, err := c.LeaseCommands(ctx)
	require.NoError(t, err)
	require.Nil(t, lease)

	used := initialBranch(t, c, owner, "used")
	input := SendMessageInput{BranchID: used.ID, ClientMessageID: "first", Text: "hello"}
	_, err = c.SendMessage(ctx, owner, used.ConversationID, "send", input)
	require.NoError(t, err)
	schemaExec(t, db, "", "UPDATE conversation_commands SET applied_at = now()")
	schemaExec(t, db, "", "UPDATE conversations SET applied_through = command_seq")

	// Simulate the future deletion command on both chats. Only the chat
	// with a prior send needs its coordinator to reconcile terminal state.
	for _, b := range []Branch{empty, used} {
		require.NoError(t, c.withConversation(ctx, owner, b.ConversationID, func(tx DB, current Conversation) error {
			cmd := command{id: id.New(id.PrefixCommand), kind: "delete", key: "delete",
				hash: digest("delete"), receipt: []byte("{}")}
			require.NoError(t, recordCommand(ctx, tx, current, b.ID, cmd, c.timestamp()))
			_, err := tx.ExecContext(ctx, "UPDATE conversations SET deleted_at = now() WHERE id = $1", current.ID)
			return err
		}))
	}
	lease, err = c.LeaseCommands(ctx)
	require.NoError(t, err)
	require.NotNil(t, lease)
	require.Equal(t, used.ConversationID, lease.ConversationID)
	require.Equal(t, int64(2), lease.Through)
	require.NoError(t, c.FinishDelivery(ctx, *lease, true))
	_, err = c.SendMessage(ctx, owner, used.ConversationID, "again", input)
	require.ErrorIs(t, err, ErrConversationNotFound)
	lease, err = c.LeaseCommands(ctx)
	require.NoError(t, err)
	require.Nil(t, lease)
}
