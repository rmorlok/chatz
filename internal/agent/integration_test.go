package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

// TestStreamAdmittedTurn verifies the checks between admission and the
// first model call using the same stored turn scope the worker receives.
func TestStreamAdmittedTurn(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	store := database.NewConversations(db, time.Now)
	owner := id.New(id.PrefixUser)
	_, err := db.ExecContext(ctx, `INSERT INTO users (id, display_name, email, created_at)
		VALUES ($1, 'Owner', 'owner@example.test', now())`, owner)
	require.NoError(t, err)

	// Promote each prompt through the inbox on the same branch.
	chat, err := store.Create(ctx, owner, "chat", "")
	require.NoError(t, err)
	admit := func(key, text string, head id.ID) database.TurnPlan {
		t.Helper()
		_, err := store.SendMessage(ctx, owner, chat.ConversationID, key, database.SendMessageInput{
			BranchID: chat.BranchID, ClientMessageID: key, Text: text, ExpectedHeadID: head,
		})
		require.NoError(t, err)
		state, err := store.Reconcile(ctx, chat.ConversationID, nil)
		require.NoError(t, err)
		require.NotNil(t, state.Next)
		started, err := store.StartTurn(ctx, *state.Next)
		require.NoError(t, err)
		require.True(t, started)
		return *state.Next
	}

	d, err := Current(Assistant)
	require.NoError(t, err)
	model := NewScripted()

	// A valid send can exceed the model's budget. Never silently trim it.
	large := admit("large", strings.Repeat("x", database.MaxMessageBytes), id.Nil)
	_, err = d.Stream(ctx, store, large.Segment.TurnScope, model)
	require.ErrorIs(t, err, ErrInputTooLarge)
	require.Zero(t, model.Calls())

	// The failed turn left its oversized question in the transcript. A new,
	// shorter question must still be answerable without starting another chat.
	settled, err := store.SettleTurn(ctx, large.Segment, large.Through, "input_too_large")
	require.NoError(t, err)
	require.Equal(t, database.Settlement{Closed: true, State: "failed"}, settled)
	scope := admit("normal", "Hello", large.Segment.ExpectedHeadID).Segment.TurnScope
	resp, err := d.Stream(ctx, store, scope, model)
	require.NoError(t, err)
	require.Equal(t, omittedNotice, resp.Notice)

	// Only the scripted answer should appear in the text iterator.
	var answer strings.Builder
	for chunk, err := range resp.Text {
		require.NoError(t, err)
		answer.WriteString(chunk)
	}
	require.Equal(t, "This is a scripted response.", answer.String())
	require.Equal(t, 1, model.Calls())

	// Revocation between attempts prevents another invocation for this scope.
	require.NoError(t, database.NewAccounts(db, time.Now).RevokeUser(ctx, owner))
	_, err = d.Stream(ctx, store, scope, model)
	require.ErrorIs(t, err, database.ErrAccessDenied)
	require.Equal(t, 1, model.Calls())
}
