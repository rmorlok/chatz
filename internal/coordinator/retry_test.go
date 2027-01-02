package coordinator

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/agent"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
)

// TestExplicitRetryAfterWorkerLoss exercises the boundary between automatic
// recovery of an attempt and the user's decision to start a fresh turn.
func TestExplicitRetryAfterWorkerLoss(t *testing.T) {
	for _, loss := range []string{"TEXT_MESSAGE_START", "TEXT_MESSAGE_CONTENT"} {
		t.Run(loss, func(t *testing.T) {
			ctx := t.Context()
			db := dbtest.New(t)
			store := database.NewConversations(db, time.Now)
			owner, chat, prompt := queuePrompt(t, db, store)
			state, err := store.Reconcile(ctx, chat.ConversationID, nil)
			require.NoError(t, err)
			require.NotNil(t, state.Next)
			original := state.Next.Segment
			started, err := store.StartTurn(ctx, *state.Next)
			require.NoError(t, err)
			require.True(t, started)

			// Lose the worker before output or after a provisional prefix.
			// Simulate an exhausted automatic recovery budget at settlement.
			attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			sink := &attemptPreviews{cancelOn: loss, cancel: cancel}
			model := agent.NewScripted(
				agent.Script{Chunks: []agent.Chunk{{Text: "discarded"}, {Wait: make(chan struct{})}}},
				agent.Script{Chunks: []agent.Chunk{{Text: "fresh answer"}}},
			)
			worker := &activities{store: store, model: model, publisher: sink}
			_, err = worker.generate(attempt, generateRequest{Segment: original, AgentVersion: "v1"})
			require.Error(t, err)
			require.Contains(t, sink.events, loss)
			settled, err := store.SettleTurn(ctx, original, state.Through, "generation_timeout")
			require.NoError(t, err)
			require.Equal(t, "failed", settled.State)

			// A lost receipt and an activity redelivery must both refer to
			// the same new turn on the unchanged original branch.
			receipt, err := store.RetryTurn(ctx, owner, chat.ConversationID, original.TurnID, "retry")
			require.NoError(t, err)
			require.Equal(t, chat.BranchID, receipt.BranchID)
			require.NotEqual(t, original.TurnID, receipt.TurnID)
			state, err = store.Reconcile(ctx, chat.ConversationID, nil)
			require.NoError(t, err)
			require.NotNil(t, state.Next)
			next := state.Next.Segment
			require.Equal(t, receipt.TurnID, next.TurnID)
			require.Equal(t, prompt.MessageID, next.ExpectedHeadID)
			require.NotEqual(t, original.MessageID, next.MessageID)
			live := &attemptPreviews{}
			worker.publisher = live
			for range 2 {
				started, err = worker.Start(ctx, *state.Next)
				require.NoError(t, err)
				require.True(t, started)
			}
			require.NotContains(t, live.events, "INPUT_PROMOTED")
			require.Contains(t, live.events, "RUN_STARTED")

			// The new generation starts empty. Neither losing its completion
			// reply nor repeating the original HTTP command repeats model work.
			for range 2 {
				_, err = worker.generate(ctx, generateRequest{Segment: next, AgentVersion: "v1"})
				require.NoError(t, err)
			}
			require.NotEmpty(t, live.drafts)
			require.Empty(t, live.drafts[0].Draft.Text)
			require.NotEqual(t, sink.drafts[0].Data.GenerationID, live.drafts[0].Data.GenerationID)
			settled, err = store.SettleTurn(ctx, next, state.Through, "")
			require.NoError(t, err)
			require.Equal(t, "complete", settled.State)
			again, err := store.RetryTurn(ctx, owner, chat.ConversationID, original.TurnID, "retry")
			require.NoError(t, err)
			require.Equal(t, receipt, again)
			require.Equal(t, 2, model.Calls())

			// The visible history has one user message and only the replacement.
			saved, err := store.Snapshot(ctx, owner, chat.ConversationID, chat.BranchID)
			require.NoError(t, err)
			require.Len(t, saved.Branches, 1)
			require.Len(t, saved.Messages, 2)
			require.Equal(t, prompt.MessageID, saved.Messages[0].ID)
			require.Equal(t, next.MessageID, saved.Messages[1].ID)
			require.Equal(t, next.TurnID, saved.Messages[1].TurnID)
			require.Equal(t, "fresh answer", saved.Messages[1].Content)
			state, err = store.Reconcile(ctx, chat.ConversationID, nil)
			require.NoError(t, err)
			require.Nil(t, state.Next)
			require.Nil(t, state.Active)
		})
	}
}
