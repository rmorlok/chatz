package database

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

func TestCommandPages(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "chat")
	send := func(key string) MessageReceipt {
		t.Helper()
		receipt, err := c.SendMessage(ctx, owner, b.ConversationID, key, SendMessageInput{
			BranchID: b.ID, ClientMessageID: key, Text: "question",
		})
		require.NoError(t, err)
		return receipt
	}
	first := send("first")
	require.NoError(t, c.CancelInput(ctx, owner, b.ConversationID, first.CommandID, "withdraw"))
	for seq := 3; seq <= commandPageSize+1; seq++ {
		send(strconv.Itoa(seq))
	}
	schemaExec(t, db, "", "UPDATE conversation_commands SET lease_until = now() + interval '1 minute'")
	page, err := c.Reconcile(ctx, b.ConversationID, nil)
	require.NoError(t, err)
	require.Equal(t, int64(commandPageSize), page.Through)
	require.True(t, page.More)
	require.Nil(t, page.Next)
	var cancelled, applied, queued, pending int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT
		count(*) FILTER (WHERE command_seq = 1 AND disposition = 'cancelled'),
		count(*) FILTER (WHERE command_seq = 2 AND disposition = 'applied'),
		count(*) FILTER (WHERE disposition = 'queued' AND applied_at IS NOT NULL AND lease_until IS NULL),
		count(*) FILTER (WHERE command_seq > $1 AND disposition = 'pending' AND applied_at IS NULL AND lease_until IS NOT NULL)
		FROM conversation_commands`, page.Through).Scan(&cancelled, &applied, &queued, &pending))
	require.Equal(t, []int{1, 1, commandPageSize - 2, 1}, []int{cancelled, applied, queued, pending})

	// A retry after losing a page reply starts from the saved cursor.
	for range 2 {
		page, err = c.Reconcile(ctx, b.ConversationID, nil)
		require.NoError(t, err)
		require.Equal(t, int64(commandPageSize+1), page.Through)
		require.False(t, page.More)
		require.NotNil(t, page.Next)
		require.Equal(t, int64(3), page.Next.Seq)
	}
	require.Equal(t, first, send("first"))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM pending_inputs").Scan(&pending))
	require.Equal(t, commandPageSize-1, pending)
}

func TestRejectMalformedCommandsAndRollBackGaps(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "chat")
	for _, key := range []string{"bad receipt", "unknown kind", "bad target", "valid", "gap", "after gap"} {
		_, err := c.SendMessage(ctx, owner, b.ConversationID, key, SendMessageInput{
			BranchID: b.ID, ClientMessageID: key, Text: "question",
		})
		require.NoError(t, err)
	}
	schemaExec(t, db, "", `UPDATE conversation_commands SET receipt = '{"messageId":"bad"}' WHERE command_seq = 1`)
	schemaExec(t, db, "", "UPDATE conversation_commands SET kind = 'unknown' WHERE command_seq = 2")
	schemaExec(t, db, "", `UPDATE conversation_commands SET target_ids = '{"branchId":"bad"}' WHERE command_seq = 3`)
	schemaExec(t, db, "", "DELETE FROM pending_inputs WHERE command_seq = 5")
	schemaExec(t, db, "", "DELETE FROM conversation_commands WHERE command_seq = 5")
	_, err := c.Reconcile(ctx, b.ConversationID, nil)
	require.ErrorContains(t, err, "not contiguous")
	var cursor int64
	var changed int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT applied_through,
		(SELECT count(*) FROM conversation_commands WHERE applied_at IS NOT NULL)
		FROM conversations WHERE id = $1`, b.ConversationID).Scan(&cursor, &changed))
	require.Zero(t, cursor)
	require.Zero(t, changed)

	// A present but invalid command can be rejected without stranding later work.
	schemaExec(t, db, "", `INSERT INTO conversation_commands (conversation_id, command_seq, command_id,
		idempotency_key, request_hash, kind, receipt, next_delivery_at, created_at, updated_at)
		VALUES ($1, 5, $2, 'gap', $3, 'cancel', '{}', now(), now(), now())`,
		b.ConversationID, id.New(id.PrefixCommand), digest("gap"))
	page, err := c.Reconcile(ctx, b.ConversationID, nil)
	require.NoError(t, err)
	require.Equal(t, int64(6), page.Through)
	require.NotNil(t, page.Next)
	require.Equal(t, int64(4), page.Next.Seq)
	var dispositions string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT string_agg(c.disposition, ',' ORDER BY c.command_seq)
		FROM conversation_commands c LEFT JOIN pending_inputs p USING (conversation_id, command_seq)
		WHERE c.applied_at IS NOT NULL AND (p.disposition IS NULL OR p.disposition = c.disposition)`).Scan(&dispositions))
	require.Equal(t, "rejected,rejected,rejected,queued,rejected,queued", dispositions)
	var remaining int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM pending_inputs").Scan(&remaining))
	require.Equal(t, 2, remaining, "only valid pending inputs retain text")
}
