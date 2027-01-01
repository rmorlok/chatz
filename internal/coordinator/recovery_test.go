package coordinator

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/agent"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
)

// attemptPreviews observes a single worker's drafts. Tests can interrupt
// the attempt at a precise publication boundary or simulate a Redis outage.
type attemptPreviews struct {
	drafts   []preview.Update
	events   []string
	cancelOn string
	cancel   context.CancelFunc
	offline  bool
}

// Publish records attempted updates even when the preview transport fails.
func (p *attemptPreviews) Publish(_ context.Context, u preview.Update) error {
	p.events = append(p.events, u.Data.Event.Type)
	if u.Draft != nil {
		p.drafts = append(p.drafts, u)
	}
	if u.Data.Event.Type == p.cancelOn {
		p.cancel()
	}
	if p.offline {
		return errors.New("preview transport unavailable")
	}
	return nil
}

// queuePrompt creates one isolated chat with a committed command waiting
// for admission. Tests can wake its workflow or drive each activity by hand.
func queuePrompt(t *testing.T, db *sql.DB, store *database.Conversations) (id.ID, database.CreatedConversation, database.MessageReceipt) {
	t.Helper()
	ctx := t.Context()
	owner := id.New(id.PrefixUser)
	_, err := db.ExecContext(ctx, `INSERT INTO users (id, display_name, email, created_at)
		VALUES ($1, 'Owner', 'owner@example.test', now())`, owner)
	require.NoError(t, err)

	chat, err := store.Create(ctx, owner, "chat", "")
	require.NoError(t, err)
	receipt, err := store.SendMessage(ctx, owner, chat.ConversationID, "send", database.SendMessageInput{
		BranchID: chat.BranchID, ClientMessageID: "client", Text: "question",
	})
	require.NoError(t, err)
	return owner, chat, receipt
}

// TestGenerateRecovery replays the same reservation on fresh workers after
// losing a stream, a visible prefix and finally the completion acknowledgement.
func TestGenerateRecovery(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	store := database.NewConversations(db, time.Now)
	// Admit a real command so each attempt must pass the live turn checks.
	owner, chat, _ := queuePrompt(t, db, store)
	state, err := store.Reconcile(ctx, chat.ConversationID, nil)
	require.NoError(t, err)
	require.NotNil(t, state.Next)
	started, err := store.StartTurn(ctx, *state.Next)
	require.NoError(t, err)
	require.True(t, started)
	req := generateRequest{Segment: state.Next.Segment, AgentVersion: "v1"}
	snapshot := func() database.ConversationSnapshot {
		t.Helper()
		s, err := store.Snapshot(ctx, owner, chat.ConversationID, chat.BranchID)
		require.NoError(t, err)
		return s
	}
	before := snapshot()

	// Block the first two scripts so only cancellation can end them. The
	// third invocation deliberately produces a different answer.
	blocked := make(chan struct{})
	model := agent.NewScripted(
		agent.Script{Chunks: []agent.Chunk{{Wait: blocked}}},
		agent.Script{Chunks: []agent.Chunk{{Text: "abandoned"}, {Wait: blocked}}},
		agent.Script{Chunks: []agent.Chunk{{Text: "replacement"}, {Text: " answer"}}},
	)
	var generations []id.ID
	for _, loss := range []struct{ event, prefix string }{
		{"TEXT_MESSAGE_START", ""},
		{"TEXT_MESSAGE_CONTENT", "abandoned"},
	} {
		// Discard the worker's in-memory state before or after first content.
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		sink := &attemptPreviews{cancelOn: loss.event, cancel: cancel}
		worker := &activities{store: store, model: model, publisher: sink}
		_, err := worker.generate(attempt, req)
		cancel()
		require.Error(t, err)
		require.NotEmpty(t, sink.drafts)
		last := sink.drafts[len(sink.drafts)-1]
		require.Equal(t, loss.event, last.Data.Event.Type)
		require.Equal(t, loss.prefix, last.Draft.Text)
		require.Equal(t, req.Segment.MessageID, last.Data.Event.MessageID)
		require.NoError(t, last.Data.GenerationID.ValidatePrefix(id.PrefixResponse))
		require.NotContains(t, generations, last.Data.GenerationID)
		generations = append(generations, last.Data.GenerationID)
		require.Equal(t, before, snapshot(), "a provisional stream must not advance saved chat state")
	}

	// Redis is now unavailable. A new generation still starts empty and
	// commits only its own text under the original assistant message ID.
	sink := &attemptPreviews{offline: true}
	worker := &activities{store: store, model: model, publisher: sink}
	result, err := worker.generate(ctx, req)
	require.NoError(t, err)
	require.Equal(t, req.Segment.MessageID, result.MessageID)
	require.Equal(t, 3, model.Calls())
	require.NotEmpty(t, sink.drafts)
	first := sink.drafts[0]
	require.Equal(t, "TEXT_MESSAGE_START", first.Data.Event.Type)
	require.Equal(t, req.Segment.MessageID, first.Data.Event.MessageID)
	require.NotContains(t, generations, first.Data.GenerationID)
	require.Empty(t, first.Draft.Text)
	saved := snapshot()
	require.Len(t, saved.Messages, 2)
	require.Equal(t, req.Segment.MessageID, saved.Messages[1].ID)
	require.Equal(t, "replacement answer", saved.Messages[1].Content)

	// Drop the successful reply. Recovery finds the immutable answer before
	// opening another stream, even though saving already moved the head.
	recovered := &activities{store: store, model: model}
	result, err = recovered.generate(ctx, req)
	require.NoError(t, err)
	require.Equal(t, req.Segment.MessageID, result.MessageID)
	require.Equal(t, 3, model.Calls())
	require.Equal(t, saved, snapshot())

	// The durable rows describe one send and its answer, regardless of how
	// many workers attempted the provider call.
	var commands, turns, messages int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM conversation_commands),
		(SELECT count(*) FROM turns),
		(SELECT count(*) FROM messages)`).Scan(&commands, &turns, &messages))
	require.Equal(t, 1, commands)
	require.Equal(t, 1, turns)
	require.Equal(t, 2, messages)
}
