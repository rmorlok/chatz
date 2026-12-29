package answer

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
)

func runningSegment(t *testing.T, db *sql.DB, store *database.Conversations) database.AssistantSegment {
	t.Helper()
	ctx := t.Context()
	owner := id.New(id.PrefixUser)
	_, err := db.ExecContext(ctx, `INSERT INTO users (id, display_name, email, created_at)
		VALUES ($1, 'Owner', 'owner@example.test', now())`, owner)
	require.NoError(t, err)
	chat, err := store.Create(ctx, owner, "chat", "")
	require.NoError(t, err)
	prompt := database.NewMessage{ID: id.New(id.PrefixMessage), Role: "user", Content: "hello", Disposition: "complete"}
	_, err = store.Append(ctx, owner, database.Branch{ConversationID: chat.ConversationID, ID: chat.BranchID}, prompt)
	require.NoError(t, err)
	scope := database.TurnScope{OwnerID: owner, ConversationID: chat.ConversationID, BranchID: chat.BranchID,
		ExpectedHeadID: prompt.ID, TurnID: id.New(id.PrefixTurn)}
	_, err = db.ExecContext(ctx, `INSERT INTO turns (id, conversation_id, branch_id, input_head_id,
		state, started_at, created_at, updated_at) VALUES ($1, $2, $3, $4, 'running', now(), now(), now())`,
		scope.TurnID, scope.ConversationID, scope.BranchID, scope.ExpectedHeadID)
	require.NoError(t, err)
	return database.AssistantSegment{TurnScope: scope, MessageID: id.New(id.PrefixMessage)}
}

type recorder []preview.Update

func (r *recorder) Publish(_ context.Context, u preview.Update) error {
	*r = append(*r, u)
	return nil
}

type stalledPublisher struct{ recorder }

func (p *stalledPublisher) Publish(ctx context.Context, u preview.Update) error {
	p.recorder = append(p.recorder, u)
	if len(p.recorder) == 2 {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func TestPreviewTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		p := &stalledPublisher{}
		g := Start(ctx, p, database.AssistantSegment{})
		start := time.Now()
		for range 1000 {
			g.Append(ctx, "x")
		}
		require.Equal(t, 100*time.Millisecond, time.Since(start))
		require.Len(t, p.recorder, 2)
		time.Sleep(time.Second)
		g.Append(ctx, "y")
		require.Len(t, p.recorder, 3)
		require.Equal(t, strings.Repeat("x", 1000)+"y", p.recorder[2].Draft.Text)
	})
}

func TestReplacementPreview(t *testing.T) {
	ctx := t.Context()
	s := database.AssistantSegment{MessageID: id.New(id.PrefixMessage), TurnScope: database.TurnScope{
		ConversationID: id.New(id.PrefixConversation), BranchID: id.New(id.PrefixBranch),
		TurnID: id.New(id.PrefixTurn), ExpectedHeadID: id.New(id.PrefixMessage),
	}}
	var events recorder
	first := Start(ctx, &events, s)
	first.Append(ctx, "old")
	retry := Start(ctx, &events, s)
	retry.Append(ctx, "")
	retry.Append(ctx, "new")
	retry.Append(ctx, " answer")
	require.Len(t, events, 5)
	for _, u := range events {
		require.Equal(t, s.ConversationID, u.ConversationID)
		require.Equal(t, s.BranchID, u.Data.BranchID)
		require.Equal(t, s.TurnID, u.Data.TurnID)
		require.Equal(t, s.MessageID, u.Data.Event.MessageID)
		require.Equal(t, s.ExpectedHeadID, u.Draft.ParentID)
		require.NoError(t, u.Data.GenerationID.ValidatePrefix(id.PrefixResponse))
	}
	require.NotEqual(t, events[1].Data.GenerationID, events[2].Data.GenerationID)
	require.Equal(t, events[2].Data.GenerationID, events[4].Data.GenerationID)
	require.Empty(t, events[2].Draft.Text)
	require.Equal(t, "new", events[3].Draft.Text)
	require.Equal(t, "new answer", events[4].Draft.Text)
	require.Equal(t, " answer", events[4].Data.Event.Delta)
}

func TestCompletionHints(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	store := database.NewConversations(db, time.Now)
	s := runningSegment(t, db, store)
	var events recorder
	first := Start(ctx, &events, s)
	first.Append(ctx, "saved")
	other := Start(ctx, &events, s)
	other.Append(ctx, "different")
	events = nil

	require.NoError(t, first.Save(ctx, store))
	first.Append(ctx, "late")
	require.NoError(t, first.Save(ctx, store))
	require.Equal(t, recorder{first.live.End(), first.live.Refresh()}, events)
	events = nil
	require.NoError(t, other.Save(ctx, store))
	require.Equal(t, recorder{other.live.Refresh()}, events)

	stale := s
	stale.MessageID = id.New(id.PrefixMessage)
	late := Start(ctx, &events, stale)
	late.Append(ctx, "stale")
	events = nil
	require.ErrorIs(t, late.Save(ctx, store), database.ErrConversationConflict)
	require.Empty(t, events)
}
