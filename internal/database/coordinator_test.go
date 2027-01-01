package database

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

func queuePrompt(t *testing.T, c *Conversations, owner id.ID, b Branch, key string) MessageReceipt {
	t.Helper()
	receipt, err := c.SendMessage(t.Context(), owner, b.ConversationID, key, SendMessageInput{
		BranchID: b.ID, ExpectedHeadID: b.HeadMessageID, ClientMessageID: key, Text: key,
	})
	require.NoError(t, err)
	return receipt
}

// requireTerminalTurn checks that a closed turn has a reason only on failure.
func requireTerminalTurn(t *testing.T, db DB, turn id.ID, state, reason string) {
	t.Helper()
	var gotState string
	var gotReason *string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT state, reason FROM turns WHERE id = $1", turn).
		Scan(&gotState, &gotReason))
	require.Equal(t, state, gotState)
	if reason == "" {
		require.Nil(t, gotReason)
	} else {
		require.Equal(t, &reason, gotReason)
	}
}

// TestCoordinatorReplayAcrossBranches checks that retries preserve the order
// of queued work and never close a later turn on a different branch.
func TestCoordinatorReplayAcrossBranches(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	root, err := c.Append(ctx, owner, initialBranch(t, c, owner, "chat"), userMessage("shared"))
	require.NoError(t, err)
	fork, err := c.Fork(ctx, owner, root, root.HeadMessageID)
	require.NoError(t, err)
	conversation := root.ConversationID
	first := queuePrompt(t, c, owner, fork, "first")
	second := queuePrompt(t, c, owner, root, "second")

	// Losing the reconciliation reply leaves the same input first in line.
	// Only the plan returned to the workflow reserves the turn and answer IDs.
	var plan TurnPlan
	for range 2 {
		state, err := c.Reconcile(ctx, conversation, nil)
		require.NoError(t, err)
		require.Nil(t, state.Active)
		require.NotNil(t, state.Next)
		plan = *state.Next
		require.Equal(t, second.CommandSeq, plan.Through)
		require.Equal(t, first.CommandSeq, plan.Seq)
		require.Equal(t, first.MessageID, plan.Segment.ExpectedHeadID)
		require.Equal(t, fork.ID, plan.Segment.BranchID)
		require.Equal(t, fork.HeadMessageID, plan.ParentID)
	}
	for range 2 {
		started, err := c.StartTurn(ctx, plan)
		require.NoError(t, err)
		require.True(t, started)
	}
	state, err := c.Reconcile(ctx, conversation, &plan.Segment)
	require.NoError(t, err)
	require.Nil(t, state.Next, "the root branch waits for the fork")
	require.Equal(t, &ActiveTurn{Segment: plan.Segment}, state.Active)
	saved, err := c.SaveAssistant(ctx, plan.Segment, "answer")
	require.NoError(t, err)
	require.True(t, saved)
	// A replacement run has no in-memory reservation. It can still find
	// a committed answer even if the activity completion was lost.
	recovered, err := c.Reconcile(ctx, conversation, nil)
	require.NoError(t, err)
	require.Equal(t, &ActiveTurn{Segment: plan.Segment, Saved: true}, recovered.Active)

	// The workflow must drain any commands that arrived before closing the turn.
	third := queuePrompt(t, c, owner, root, "third")
	settled, err := c.SettleTurn(ctx, plan.Segment, state.Through, "")
	require.NoError(t, err)
	require.Equal(t, Settlement{}, settled)
	state, err = c.Reconcile(ctx, conversation, &plan.Segment)
	require.NoError(t, err)
	require.Equal(t, third.CommandSeq, state.Through)
	require.Nil(t, state.Next)
	require.Equal(t, &ActiveTurn{Segment: plan.Segment, Saved: true}, state.Active)

	// A saved answer wins over a timeout. Only the first call closes the turn.
	for _, want := range []string{"complete", ""} {
		settled, err = c.SettleTurn(ctx, plan.Segment, state.Through, "timeout")
		require.NoError(t, err)
		require.Equal(t, Settlement{Closed: true, State: want}, settled)
	}
	requireTerminalTurn(t, db, plan.Segment.TurnID, "complete", "")

	// The root branch can now take the slot.
	state, err = c.Reconcile(ctx, conversation, nil)
	require.NoError(t, err)
	require.Nil(t, state.Active)
	require.NotNil(t, state.Next)
	require.Equal(t, second.CommandSeq, state.Next.Seq)
	require.Equal(t, root.ID, state.Next.Segment.BranchID)
	require.Equal(t, root.HeadMessageID, state.Next.ParentID)
	started, err := c.StartTurn(ctx, *state.Next)
	require.NoError(t, err)
	require.True(t, started)

	// A stale retry on the fork leaves the new turn untouched.
	settled, err = c.SettleTurn(ctx, plan.Segment, state.Through, "timeout")
	require.NoError(t, err)
	require.Equal(t, Settlement{Closed: true}, settled)
	recovered, err = c.Reconcile(ctx, conversation, nil)
	require.NoError(t, err)
	require.NotNil(t, recovered.Active)
	require.Equal(t, state.Next.Segment.TurnScope, recovered.Active.Segment.TurnScope)
	require.False(t, recovered.Active.Saved)
	require.NoError(t, recovered.Active.Segment.MessageID.ValidatePrefix(id.PrefixMessage))

	snapshot, err := c.Snapshot(ctx, owner, conversation, fork.ID)
	require.NoError(t, err)
	require.Len(t, snapshot.Messages, 3)
	prompt := snapshot.Messages[1]
	require.Equal(t, first.MessageID, prompt.ID)
	require.Equal(t, plan.Segment.TurnID, prompt.TurnID)
	require.Equal(t, "first", prompt.Content)
	require.NotNil(t, prompt.ClientMessageID)
	require.Equal(t, "first", *prompt.ClientMessageID)
	require.Equal(t, plan.Segment.MessageID, snapshot.Messages[2].ID)
}

// TestCoordinatorSettlesUnansweredTurn checks that a concurrent stop takes
// precedence over the failure of an unfinished model call.
func TestCoordinatorSettlesUnansweredTurn(t *testing.T) {
	for _, tc := range []struct{ state, reason string }{
		{"failed", "model_failed"},
		{"cancelled", ""},
	} {
		t.Run(tc.state, func(t *testing.T) {
			// Leave the turn without an answer, optionally requesting a stop.
			db := dbtest.New(t)
			c := NewConversations(db, time.Now)
			s := startAssistant(t, c)
			if tc.state == "cancelled" {
				schemaExec(t, db, "", "UPDATE turns SET state = 'stopping' WHERE id = $1", s.TurnID)
			}

			// A lost acknowledgement can cause a retry with a different error.
			settled, err := c.SettleTurn(t.Context(), s, 0, "model_failed")
			require.NoError(t, err)
			require.Equal(t, Settlement{Closed: true, State: tc.state}, settled)
			retry, err := c.SettleTurn(t.Context(), s, 0, "timeout")
			require.NoError(t, err)
			require.Equal(t, Settlement{Closed: true}, retry)
			requireTerminalTurn(t, db, s.TurnID, tc.state, tc.reason)
		})
	}
}

// TestCoordinatorReleasesSlotAfterRevocation checks that a revoked user
// cannot receive a late answer or start another queued turn.
func TestCoordinatorReleasesSlotAfterRevocation(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "chat")
	queuePrompt(t, c, owner, b, "one")
	queuePrompt(t, c, owner, b, "two")
	state, err := c.Reconcile(ctx, b.ConversationID, nil)
	require.NoError(t, err)
	require.NotNil(t, state.Next)
	started, err := c.StartTurn(ctx, *state.Next)
	require.NoError(t, err)
	require.True(t, started)
	s := state.Next.Segment

	// Revoke access while the first generation is still in progress.
	require.NoError(t, NewAccounts(db, time.Now).RevokeUser(ctx, owner))
	state, err = c.Reconcile(ctx, b.ConversationID, &s)
	require.NoError(t, err)
	require.True(t, state.Suspended)
	require.NotNil(t, state.Active)
	require.True(t, state.Active.Stopping)
	_, err = c.SaveAssistant(ctx, s, "late")
	require.ErrorIs(t, err, ErrAccessDenied)

	// Access loss interrupts the turn even if generation also failed.
	settled, err := c.SettleTurn(ctx, s, state.Through, "model_failed")
	require.NoError(t, err)
	require.Equal(t, Settlement{Closed: true, State: "interrupted"}, settled)
	requireTerminalTurn(t, db, s.TurnID, "interrupted", "")
	state, err = c.Reconcile(ctx, b.ConversationID, nil)
	require.NoError(t, err)
	require.Nil(t, state.Active)
	require.Nil(t, state.Next)
}

func TestCoordinatorSkipsConflictingReservation(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "chat")
	key := "duplicate"
	queuePrompt(t, c, owner, b, key)
	second := queuePrompt(t, c, owner, b, "second")
	msg := userMessage("existing")
	msg.ClientMessageID = &key
	_, err := c.Append(ctx, owner, b, msg)
	require.NoError(t, err)
	state, err := c.Reconcile(ctx, b.ConversationID, nil)
	require.NoError(t, err)
	require.NotNil(t, state.Next)
	started, err := c.StartTurn(ctx, *state.Next)
	require.NoError(t, err)
	require.False(t, started)
	state, err = c.Reconcile(ctx, b.ConversationID, nil)
	require.NoError(t, err)
	require.NotNil(t, state.Next)
	require.Equal(t, second.CommandSeq, state.Next.Seq)
}

func TestCoordinatorRechecksAdmission(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "chat")
	first := queuePrompt(t, c, owner, b, "withdrawn")
	next := func() TurnPlan {
		t.Helper()
		state, err := c.Reconcile(ctx, b.ConversationID, nil)
		require.NoError(t, err)
		require.Nil(t, state.Active)
		require.NotNil(t, state.Next)
		return *state.Next
	}
	stale := func(plan TurnPlan) {
		t.Helper()
		started, err := c.StartTurn(ctx, plan)
		require.NoError(t, err)
		require.False(t, started)
	}

	plan := next()
	b, err := c.Append(ctx, owner, b, userMessage("new head"))
	require.NoError(t, err)
	stale(plan)
	plan = next()
	require.Equal(t, b.HeadMessageID, plan.ParentID)
	second := queuePrompt(t, c, owner, b, "kept")
	stale(plan)
	plan = next()
	require.Equal(t, first.CommandSeq, plan.Seq)
	require.NoError(t, c.CancelInput(ctx, owner, b.ConversationID, first.CommandID, "cancel"))
	stale(plan)

	plan = next()
	require.Equal(t, second.CommandSeq, plan.Seq)
	started, err := c.StartTurn(ctx, plan)
	require.NoError(t, err)
	require.True(t, started)
	snapshot, err := c.Snapshot(ctx, owner, b.ConversationID, b.ID)
	require.NoError(t, err)
	require.Len(t, snapshot.Messages, 2)
	require.Equal(t, second.MessageID, snapshot.Messages[1].ID)
	require.Equal(t, b.HeadMessageID, snapshot.Messages[1].ParentID)
}
