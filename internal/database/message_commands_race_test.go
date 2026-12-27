package database

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

func TestConcurrentSendMessage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "chat")
	input := SendMessageInput{BranchID: b.ID, ClientMessageID: "client", Text: "hello"}

	const n = 8
	var receipts [n]MessageReceipt
	var errs [n]error
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-start
			receipts[i], errs[i] = c.SendMessage(ctx, owner, b.ConversationID, "send", input)
		})
	}
	close(start)
	wg.Wait()
	first := receipts[0]
	for i := range n {
		require.NoError(t, errs[i])
		require.Equal(t, first, receipts[i])
	}
	require.Equal(t, int64(1), first.CommandSeq)
	var commands, pending, wakeups int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*), (SELECT count(*) FROM pending_inputs),
		count(*) FILTER (WHERE applied_at IS NULL AND lease_until IS NULL AND next_delivery_at <= created_at)
		FROM conversation_commands`).Scan(&commands, &pending, &wakeups))
	require.Equal(t, 1, commands)
	require.Equal(t, 1, pending)
	require.Equal(t, 1, wakeups)
	var reserved id.ID
	require.NoError(t, db.QueryRowContext(ctx, `SELECT p.message_id FROM pending_inputs p
		JOIN conversation_commands c USING (conversation_id, command_seq)
		WHERE c.conversation_id = $1 AND c.command_id = $2 AND c.command_seq = $3 AND p.disposition = 'queued'`,
		b.ConversationID, first.CommandID, first.CommandSeq).Scan(&reserved))
	require.Equal(t, first.MessageID, reserved)
}

func TestSendMessageRollback(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "chat")
	input := SendMessageInput{BranchID: b.ID, ClientMessageID: "client", Text: "first prompt"}

	// The pending input has a foreign key to the already inserted command.
	schemaExec(t, db, "", "ALTER TABLE pending_inputs ADD CONSTRAINT reject_input CHECK (false)")
	receipt, err := c.SendMessage(ctx, owner, b.ConversationID, "send", input)
	require.Error(t, err)
	require.Zero(t, receipt)
	snapshot, err := c.Snapshot(ctx, owner, b.ConversationID, b.ID)
	require.NoError(t, err)
	require.Zero(t, snapshot.Conversation.CommandSeq)
	require.Empty(t, snapshot.Conversation.Title)
	var commands int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM conversation_commands").Scan(&commands))
	require.Zero(t, commands)

	schemaExec(t, db, "", "ALTER TABLE pending_inputs DROP CONSTRAINT reject_input")
	receipt, err = c.SendMessage(ctx, owner, b.ConversationID, "send", input)
	require.NoError(t, err)
	require.Equal(t, int64(1), receipt.CommandSeq)

	// A failed withdrawal must restore the input and the send disposition.
	schemaExec(t, db, "", "ALTER TABLE conversation_commands ADD CONSTRAINT reject_cancel CHECK (kind <> 'cancel')")
	require.Error(t, c.CancelInput(ctx, owner, b.ConversationID, receipt.CommandID, "withdraw"))
	var disposition string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT c.disposition FROM conversation_commands c
		JOIN pending_inputs p USING (conversation_id, command_seq) WHERE p.message_id = $1`,
		receipt.MessageID).Scan(&disposition))
	require.Equal(t, "pending", disposition)
	schemaExec(t, db, "", "ALTER TABLE conversation_commands DROP CONSTRAINT reject_cancel")
	require.NoError(t, c.CancelInput(ctx, owner, b.ConversationID, receipt.CommandID, "withdraw"))
}

func TestCancelInputRacesAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "chat")
	input := SendMessageInput{BranchID: b.ID, ClientMessageID: "client", Text: "hello"}
	receipt, err := c.SendMessage(ctx, owner, b.ConversationID, "send", input)
	require.NoError(t, err)

	withdraw := make(chan error, 1)
	go func() {
		withdraw <- c.CancelInput(ctx, owner, b.ConversationID, receipt.CommandID, "withdraw")
	}()
	// Simulate the worker promoting the same input under the conversation lock.
	turn := id.New(id.PrefixTurn)
	admitted := false
	err = c.withBranch(ctx, owner, b.ConversationID, b.ID, func(tx DB, current Conversation, branch Branch) error {
		msg := NewMessage{Role: "user", Disposition: "complete", TurnID: turn}
		err := tx.QueryRowContext(ctx, `DELETE FROM pending_inputs
			WHERE conversation_id = $1 AND command_seq = $2 AND disposition = 'queued'
			RETURNING message_id, client_message_id, content`, current.ID, receipt.CommandSeq).
			Scan(&msg.ID, &msg.ClientMessageID, &msg.Content)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		admitted = true
		if _, err := appendMessage(ctx, tx, current, branch, msg, c.timestamp()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, insertTurn, turn, current.ID, branch.ID, msg.ID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE conversation_commands SET disposition = 'admitted', applied_at = now()
			WHERE conversation_id = $1 AND command_seq = $2`, current.ID, receipt.CommandSeq)
		return err
	})
	cancelErr := <-withdraw
	require.NoError(t, err)
	var pending int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM pending_inputs").Scan(&pending))
	require.Zero(t, pending)
	snapshot, err := c.Snapshot(ctx, owner, b.ConversationID, b.ID)
	require.NoError(t, err)
	if !admitted {
		require.NoError(t, cancelErr)
		require.Empty(t, snapshot.Messages)
		return
	}
	var conflict *InputAdmittedError
	require.ErrorAs(t, cancelErr, &conflict)
	require.Equal(t, turn, conflict.TurnID)
	require.Len(t, snapshot.Messages, 1)
	require.Equal(t, receipt.MessageID, snapshot.Messages[0].ID)
	var state string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT state FROM turns WHERE id = $1", turn).Scan(&state))
	require.Equal(t, "running", state)
}
