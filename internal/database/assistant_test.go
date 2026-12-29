package database

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

func startAssistant(t *testing.T, c *Conversations) AssistantSegment {
	t.Helper()
	owner := conversationOwner(t, c.db)
	b, err := c.Append(t.Context(), owner, initialBranch(t, c, owner, "chat"), userMessage("question"))
	require.NoError(t, err)
	return AssistantSegment{TurnScope: scopeFor(owner, b, seedTurn(t, c.db, b)), MessageID: id.New(id.PrefixMessage)}
}

func TestAssistantSegmentsAndRecovery(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	c := NewConversations(db, time.Now)
	first := startAssistant(t, c)
	snapshot := func() ConversationSnapshot {
		t.Helper()
		s, err := c.Snapshot(ctx, first.OwnerID, first.ConversationID, first.BranchID)
		require.NoError(t, err)
		return s
	}
	save := func(segment AssistantSegment, text string) {
		t.Helper()
		before := snapshot()
		saved, err := c.AssistantSaved(ctx, segment)
		require.NoError(t, err)
		require.False(t, saved)
		inserted, err := c.SaveAssistant(ctx, segment, text)
		require.NoError(t, err)
		require.True(t, inserted)
		after := snapshot()
		require.Equal(t, before.Conversation.EventSeq+1, after.Conversation.EventSeq)
		require.Equal(t, after.Conversation.EventSeq, after.Branch.LastEventSeq)
		require.Equal(t, before.Branch.SeenThrough, after.Branch.SeenThrough)
		require.Equal(t, before.Branch.Revision+1, after.Branch.Revision)
		require.Equal(t, segment.MessageID, after.Branch.HeadMessageID)
		require.Len(t, after.Messages, len(before.Messages)+1)
		m := after.Messages[len(before.Messages)]
		require.Equal(t, segment.ExpectedHeadID, m.ParentID)
		require.Equal(t, NewMessage{ID: segment.MessageID, TurnID: first.TurnID,
			Role: "assistant", Content: text, Disposition: "complete"}, m.NewMessage)
	}
	save(first, "first answer")

	// Steering promotes the next instruction on the same running turn.
	follow := userMessage("clarification")
	follow.TurnID = first.TurnID
	next := first
	next.ExpectedHeadID = first.MessageID
	require.NoError(t, c.withTurn(ctx, next.TurnScope, func(tx DB, current Conversation, branch Branch) error {
		_, err := appendMessage(ctx, tx, current, branch, follow, c.timestamp())
		return err
	}))
	next.ExpectedHeadID, next.MessageID = follow.ID, id.New(id.PrefixMessage)
	save(next, "second answer")
	var state string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT state FROM turns WHERE id = $1", first.TurnID).Scan(&state))
	require.Equal(t, "running", state)

	// A retry can recover the first save even after the head has advanced.
	before := snapshot()
	saved, err := c.AssistantSaved(ctx, first)
	require.NoError(t, err)
	require.True(t, saved)
	inserted, err := c.SaveAssistant(ctx, first, "different retry output")
	require.NoError(t, err)
	require.False(t, inserted)
	stale := first
	stale.MessageID = id.New(id.PrefixMessage)
	_, err = c.SaveAssistant(ctx, stale, "stale")
	require.ErrorIs(t, err, ErrConversationConflict)
	require.Equal(t, before, snapshot())

	fork, err := c.Fork(ctx, first.OwnerID, before.Branch, first.MessageID)
	require.NoError(t, err)
	for _, change := range []func(*AssistantSegment){
		func(s *AssistantSegment) { s.BranchID = fork.ID }, // inherits the answer
		func(s *AssistantSegment) { s.TurnID = id.New(id.PrefixTurn) },
		func(s *AssistantSegment) { s.ExpectedHeadID = follow.ID },
	} {
		wrong := first
		change(&wrong)
		_, err := c.AssistantSaved(ctx, wrong)
		require.Error(t, err)
		_, err = c.SaveAssistant(ctx, wrong, "mismatched retry")
		require.Error(t, err)
	}
}

func TestCompetingAssistantSaves(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c := NewConversations(dbtest.New(t), time.Now)
	s := startAssistant(t, c)
	var wg sync.WaitGroup
	var inserted [2]bool
	var errs [2]error
	texts := []string{"original", "replacement"}
	start := make(chan struct{})
	for i := range texts {
		wg.Go(func() {
			<-start
			inserted[i], errs[i] = c.SaveAssistant(ctx, s, texts[i])
		})
	}
	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.NotEqual(t, inserted[0], inserted[1])
	got, err := c.Snapshot(ctx, s.OwnerID, s.ConversationID, s.BranchID)
	require.NoError(t, err)
	require.Len(t, got.Messages, 2)
	require.Equal(t, s.MessageID, got.Branch.HeadMessageID)
	for i, won := range inserted {
		if won {
			require.Equal(t, texts[i], got.Messages[1].Content)
		}
	}
}

func TestStopRacesAssistantSave(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c := NewConversations(dbtest.New(t), time.Now)
	s := startAssistant(t, c)
	completion := make(chan error, 1)
	// Let Stop take the locks first. A concurrent completion must recheck
	// the state after Stop commits, even though the head has not changed.
	require.NoError(t, c.withTurn(ctx, s.TurnScope, func(tx DB, _ Conversation, _ Branch) error {
		go func() {
			_, err := c.SaveAssistant(ctx, s, "late answer")
			completion <- err
		}()
		_, err := tx.ExecContext(ctx, "UPDATE turns SET state = 'stopping' WHERE id = $1", s.TurnID)
		return err
	}))
	require.ErrorIs(t, <-completion, ErrStaleTurn)
	got, err := c.Snapshot(ctx, s.OwnerID, s.ConversationID, s.BranchID)
	require.NoError(t, err)
	require.Len(t, got.Messages, 1)
	require.Equal(t, s.ExpectedHeadID, got.Branch.HeadMessageID)
}

func TestAssistantSaveRollback(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	s := startAssistant(t, c)
	before, err := c.Snapshot(ctx, s.OwnerID, s.ConversationID, s.BranchID)
	require.NoError(t, err)

	// Fail the final version update, after the message insert and head move.
	schemaExec(t, db, "", "ALTER TABLE conversations ADD CONSTRAINT freeze_version CHECK (event_seq = 0)")
	inserted, err := c.SaveAssistant(ctx, s, "answer")
	require.Error(t, err)
	require.False(t, inserted)
	after, err := c.Snapshot(ctx, s.OwnerID, s.ConversationID, s.BranchID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	saved, err := c.AssistantSaved(ctx, s)
	require.NoError(t, err)
	require.False(t, saved)
}

func TestAssistantRecoveryGates(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	s := startAssistant(t, c)
	_, err := c.SaveAssistant(ctx, s, "answer")
	require.NoError(t, err)
	// Completion won before Stop. Losing the acknowledgement must not
	// require the turn to still be running to recover the saved answer.
	schemaExec(t, db, "", "UPDATE turns SET state = 'stopping' WHERE id = $1", s.TurnID)
	saved, err := c.AssistantSaved(ctx, s)
	require.NoError(t, err)
	require.True(t, saved)
	reject := func(want error) {
		t.Helper()
		_, err := c.AssistantSaved(ctx, s)
		require.ErrorIs(t, err, want)
		_, err = c.SaveAssistant(ctx, s, "retry")
		require.ErrorIs(t, err, want)
	}
	schemaExec(t, db, "", "UPDATE users SET access_epoch = 1")
	reject(ErrAccessDenied)
	s.OwnerAccessEpoch++
	schemaExec(t, db, "", "UPDATE conversations SET execution_epoch = 1")
	reject(ErrStaleTurn)
	s.ExecutionEpoch++
	schemaExec(t, db, "", "UPDATE conversations SET archived_at = now()")
	reject(ErrArchived)
	schemaExec(t, db, "", "UPDATE conversations SET deleted_at = now()")
	reject(ErrConversationNotFound)
}
