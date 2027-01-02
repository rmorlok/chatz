package database

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

// TestRetryTurnConcurrentClicks races identical commands after a partial
// save. Every caller should see one receipt and the same unmodified history.
func TestRetryTurnConcurrentClicks(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	c := NewConversations(db, time.Now)
	s := startAssistant(t, c)

	// Preserve an interrupted prefix on the original branch.
	partial := NewMessage{ID: s.MessageID, TurnID: s.TurnID, Role: "assistant", Content: "unfinished", Disposition: "failed"}
	require.NoError(t, c.withTurn(ctx, s.TurnScope, func(tx DB, current Conversation, b Branch) error {
		_, err := appendMessage(ctx, tx, current, b, partial, c.timestamp())
		return err
	}))
	schemaExec(t, db, "", "UPDATE turns SET state = 'failed', ended_at = now() WHERE id = $1", s.TurnID)

	// Send the identical request from several connections at once.
	var receipts [4]RetryReceipt
	var errs [4]error
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range receipts {
		wg.Go(func() {
			<-start
			receipts[i], errs[i] = c.RetryTurn(ctx, s.OwnerID, s.ConversationID, s.TurnID, "retry")
		})
	}
	close(start)
	wg.Wait()

	// All callers share a single reserved turn and a single wake-up.
	first := receipts[0]
	for i := range receipts {
		require.NoError(t, errs[i])
		require.Equal(t, first, receipts[i])
	}
	require.NotEqual(t, s.TurnID, first.TurnID)
	require.Equal(t, int64(1), first.CommandSeq)
	original, err := c.Snapshot(ctx, s.OwnerID, s.ConversationID, id.Nil)
	require.NoError(t, err)
	require.Equal(t, first.CommandSeq, original.Conversation.CommandSeq)
	require.Len(t, original.Branches, 2)
	require.Equal(t, s.BranchID, original.Branch.ID)
	require.Len(t, original.Messages, 2)
	require.Equal(t, partial, original.Messages[1].NewMessage)

	// The fork shares only the instruction and has no second user message.
	retry, err := c.Snapshot(ctx, s.OwnerID, s.ConversationID, first.BranchID)
	require.NoError(t, err)
	require.Equal(t, s.BranchID, retry.Branch.ForkedFromID)
	require.Equal(t, s.ExpectedHeadID, retry.Branch.ForkPointMessageID)
	require.Equal(t, original.Messages[:1], retry.Messages)
	require.True(t, retry.RetryQueued)
	require.Empty(t, retry.QueuedInputs)

	// Keys cannot be retargeted, and even a valid replay requires ownership.
	_, err = c.RetryTurn(ctx, s.OwnerID, s.ConversationID, first.TurnID, "retry")
	require.ErrorIs(t, err, ErrConversationConflict)
	_, err = c.RetryTurn(ctx, conversationOwner(t, db), s.ConversationID, s.TurnID, "retry")
	require.ErrorIs(t, err, ErrConversationNotFound)

	// Admission uses the reserved turn and a fresh answer ID. A different
	// key cannot start another retry while this one is active on the fork.
	state, err := c.Reconcile(ctx, s.ConversationID, nil)
	require.NoError(t, err)
	require.NotNil(t, state.Next)
	plan := *state.Next
	require.True(t, plan.Retry)
	require.Equal(t, first.TurnID, plan.Segment.TurnID)
	require.Equal(t, first.BranchID, plan.Segment.BranchID)
	require.NotEqual(t, s.MessageID, plan.Segment.MessageID)
	started, err := c.StartTurn(ctx, plan)
	require.NoError(t, err)
	require.True(t, started)
	_, err = c.RetryTurn(ctx, s.OwnerID, s.ConversationID, s.TurnID, "another")
	require.ErrorIs(t, err, ErrConversationConflict)

	// Only the original instruction enters model context. Commit a complete
	// replacement without concatenating the partial prefix from the old path.
	history, err := c.ModelHistory(ctx, plan.Segment.TurnScope, 10)
	require.NoError(t, err)
	require.Equal(t, []ModelMessage{{Role: "user", Content: "question", Disposition: "complete"}}, history.Messages)
	inserted, err := c.SaveAssistant(ctx, plan.Segment, "replacement")
	require.NoError(t, err)
	require.True(t, inserted)
	settled, err := c.SettleTurn(ctx, plan.Segment, plan.Through, "")
	require.NoError(t, err)
	require.Equal(t, Settlement{Closed: true, State: "complete"}, settled)

	// A late resubmission still returns the one receipt. Both paths keep
	// their own answer to the same immutable user message.
	replayed, err := c.RetryTurn(ctx, s.OwnerID, s.ConversationID, s.TurnID, "retry")
	require.NoError(t, err)
	require.Equal(t, first, replayed)
	unchanged, err := c.Snapshot(ctx, s.OwnerID, s.ConversationID, id.Nil)
	require.NoError(t, err)
	require.Equal(t, original.Messages, unchanged.Messages)
	require.Equal(t, first.CommandSeq, unchanged.Conversation.CommandSeq)
	finished, err := c.Snapshot(ctx, s.OwnerID, s.ConversationID, first.BranchID)
	require.NoError(t, err)
	require.Len(t, finished.Messages, 2)
	require.Equal(t, original.Messages[0], finished.Messages[0])
	require.Equal(t, plan.Segment.MessageID, finished.Messages[1].ID)
	require.Equal(t, s.ExpectedHeadID, finished.Messages[1].ParentID)
	require.Equal(t, "replacement", finished.Messages[1].Content)
}

// TestRetryAdmissionOrder verifies the retry's reserved input survives a
// stale workflow plan, a later send and loss of the admission response.
func TestRetryAdmissionOrder(t *testing.T) {
	ctx := t.Context()
	c := NewConversations(runtimeDB(t), time.Now)
	s := startAssistant(t, c)
	_, err := c.SettleTurn(ctx, s, 0, "generation_timeout")
	require.NoError(t, err)
	retry, err := c.RetryTurn(ctx, s.OwnerID, s.ConversationID, s.TurnID, "retry")
	require.NoError(t, err)
	stale, err := c.Reconcile(ctx, s.ConversationID, nil)
	require.NoError(t, err)
	require.NotNil(t, stale.Next)

	// Idle appends cannot bypass the queue. A send can still join it,
	// invalidating the first plan without changing the reserved turn ID.
	view, err := c.Snapshot(ctx, s.OwnerID, s.ConversationID, s.BranchID)
	require.NoError(t, err)
	require.True(t, view.RetryQueued)
	_, err = c.Append(ctx, s.OwnerID, view.Branch, userMessage("bypass"))
	require.ErrorIs(t, err, ErrConversationConflict)
	send := queuePrompt(t, c, s.OwnerID, view.Branch, "next")
	started, err := c.StartTurn(ctx, *stale.Next)
	require.NoError(t, err)
	require.False(t, started)

	// The retry stays first. It can fail without producing a message of
	// its own and still be retried from its inherited input head.
	state, err := c.Reconcile(ctx, s.ConversationID, nil)
	require.NoError(t, err)
	require.NotNil(t, state.Next)
	plan := *state.Next
	require.Equal(t, retry.TurnID, plan.Segment.TurnID)
	started, err = c.StartTurn(ctx, plan)
	require.NoError(t, err)
	require.True(t, started)
	settled, err := c.SettleTurn(ctx, plan.Segment, state.Through, "generation_timeout")
	require.NoError(t, err)
	require.Equal(t, "failed", settled.State)
	again, err := c.RetryTurn(ctx, s.OwnerID, s.ConversationID, retry.TurnID, "again")
	require.NoError(t, err)
	require.NotEqual(t, s.BranchID, again.BranchID)

	// A late activity redelivery confirms the past admission. The queued
	// send still precedes the next retry, even across branches.
	started, err = c.StartTurn(ctx, plan)
	require.NoError(t, err)
	require.True(t, started)
	state, err = c.Reconcile(ctx, s.ConversationID, nil)
	require.NoError(t, err)
	require.NotNil(t, state.Next)
	require.Equal(t, send.CommandSeq, state.Next.Seq)
	require.False(t, state.Next.Retry)
	require.NoError(t, c.CancelInput(ctx, s.OwnerID, s.ConversationID, send.CommandID, "withdraw"))
	state, err = c.Reconcile(ctx, s.ConversationID, nil)
	require.NoError(t, err)
	require.NotNil(t, state.Next)
	require.Equal(t, again.TurnID, state.Next.Segment.TurnID)
	require.Equal(t, s.ExpectedHeadID, state.Next.Segment.ExpectedHeadID)
}

// TestRetryTurnAfterSteering uses the last applicable instruction even
// when an earlier segment of the same turn has a complete answer.
func TestRetryTurnAfterSteering(t *testing.T) {
	for _, scenario := range []string{"unanswered", "saved", "advanced"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			db := dbtest.New(t)
			c := NewConversations(db, time.Now)
			s := startAssistant(t, c)

			// A later instruction changes the input for the second segment.
			_, err := c.SaveAssistant(ctx, s, "first answer")
			require.NoError(t, err)
			follow := userMessage("clarification")
			follow.TurnID = s.TurnID
			s.ExpectedHeadID = s.MessageID
			var head Branch
			require.NoError(t, c.withTurn(ctx, s.TurnScope, func(tx DB, current Conversation, b Branch) error {
				var err error
				head, err = appendMessage(ctx, tx, current, b, follow, c.timestamp())
				return err
			}))

			// The last instruction may have its own saved answer, no answer,
			// or a subsequent unrelated prompt that moved the branch head.
			if scenario == "saved" {
				s.ExpectedHeadID, s.MessageID = follow.ID, id.New(id.PrefixMessage)
				_, err = c.SaveAssistant(ctx, s, "second answer")
				require.NoError(t, err)
			}
			schemaExec(t, db, "", "UPDATE turns SET state = 'interrupted', ended_at = now() WHERE id = $1", s.TurnID)
			if scenario == "advanced" {
				_, err = c.Append(ctx, s.OwnerID, head, userMessage("unrelated"))
				require.NoError(t, err)
			}

			// Only an unchanged, unanswered head can be reused directly.
			receipt, err := c.RetryTurn(ctx, s.OwnerID, s.ConversationID, s.TurnID, "retry")
			require.NoError(t, err)
			require.Equal(t, scenario == "unanswered", receipt.BranchID == s.BranchID)
			retry, err := c.Snapshot(ctx, s.OwnerID, s.ConversationID, receipt.BranchID)
			require.NoError(t, err)
			require.Equal(t, follow.ID, retry.Branch.HeadMessageID)
			require.Len(t, retry.Messages, 3)
			require.Equal(t, follow, retry.Messages[2].NewMessage)
		})
	}
}

// TestRetryTurnBehindEarlierWork protects a retry's input when an earlier
// command or generation can still change the currently matching branch.
func TestRetryTurnBehindEarlierWork(t *testing.T) {
	for _, scenario := range []string{"send", "retry", "running"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			db := dbtest.New(t)
			c := NewConversations(db, time.Now)
			s := startAssistant(t, c)

			// A stopping source must finish before the user can retry it.
			schemaExec(t, db, "", "UPDATE turns SET state = 'stopping' WHERE id = $1", s.TurnID)
			_, err := c.RetryTurn(ctx, s.OwnerID, s.ConversationID, s.TurnID, "retry")
			require.ErrorIs(t, err, ErrConversationConflict)
			schemaExec(t, db, "", "UPDATE turns SET state = 'cancelled', ended_at = now() WHERE id = $1", s.TurnID)

			// Reserve the branch for unrelated work before the retry arrives.
			b := Branch{ConversationID: s.ConversationID, ID: s.BranchID, HeadMessageID: s.ExpectedHeadID}
			switch scenario {
			case "send":
				queuePrompt(t, c, s.OwnerID, b, "next")
			case "retry":
				other := seedTurn(t, db, b)
				schemaExec(t, db, "", "UPDATE turns SET state = 'failed', ended_at = now() WHERE id = $1", other)
				earlier, err := c.RetryTurn(ctx, s.OwnerID, s.ConversationID, other, "earlier")
				require.NoError(t, err)
				require.Equal(t, b.ID, earlier.BranchID)
			case "running":
				seedTurn(t, db, b)
			}

			// Preserve the instruction on an independent branch before delivery.
			receipt, err := c.RetryTurn(ctx, s.OwnerID, s.ConversationID, s.TurnID, "retry")
			require.NoError(t, err)
			require.NotEqual(t, b.ID, receipt.BranchID)
			retry, err := c.Snapshot(ctx, s.OwnerID, s.ConversationID, receipt.BranchID)
			require.NoError(t, err)
			require.Equal(t, b.HeadMessageID, retry.Branch.HeadMessageID)
			require.True(t, retry.RetryQueued)
		})
	}
}
