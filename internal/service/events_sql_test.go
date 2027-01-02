package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
	"github.com/rmorlok/chatz/internal/preview/redispreview"
)

// streamQueries counts all SQL issued through the API's private test pool.
type streamQueries struct{ atomic.Int64 }

// TraceQueryStart counts each statement without retaining arguments.
func (q *streamQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	q.Add(1)
	return ctx
}

// TraceQueryEnd leaves the count independent of the query outcome.
func (*streamQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// frameBurst serves a fixed response in Redis-sized pages, then ends
// the subscription at the same elapsed time regardless of chunk count.
type frameBurst struct {
	frames []redispreview.Event
	until  time.Time
}

// Snapshot supplies no draft. Each viewer already has a cursor.
func (*frameBurst) Snapshot(context.Context, preview.Scope) (redispreview.Snapshot, error) {
	return redispreview.Snapshot{}, nil
}

// Read drains at most one page per call and simulates a final reset.
func (b *frameBurst) Read(ctx context.Context, _ id.ID, _ string, _ time.Duration) (redispreview.Batch, error) {
	if n := min(len(b.frames), 32); n > 0 {
		page := b.frames[:n]
		b.frames = b.frames[n:]
		return redispreview.Batch{Events: page}, nil
	}
	select {
	case <-ctx.Done():
		return redispreview.Batch{}, ctx.Err()
	case <-time.After(time.Until(b.until)):
		return redispreview.Batch{Reset: true}, nil
	}
}

// TestStreamSQLIndependentOfChunkCount checks the authenticated SSE route
// within one check interval, including the session and ownership queries.
func TestStreamSQLIndependentOfChunkCount(t *testing.T) {
	// Trace the API pool against the same isolated PostgreSQL clone.
	ctx := t.Context()
	conn, err := dbtest.New(t).Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	var cfg *pgx.ConnConfig
	require.NoError(t, conn.Raw(func(raw any) error {
		cfg = raw.(*stdlib.Conn).Conn().Config()
		return nil
	}))
	var queries streamQueries
	cfg.Tracer = &queries
	db := stdlib.OpenDB(*cfg)
	defer db.Close()
	live := &frameBurst{}
	f := newConversationFixtureOn(t, db, live)
	chat, err := f.store.Create(ctx, f.alice.owner, "chat", "")
	require.NoError(t, err)
	segment := preview.Segment{
		Scope:    preview.Scope{ConversationID: chat.ConversationID, BranchID: chat.BranchID, TurnID: id.New(id.PrefixTurn)},
		ParentID: id.New(id.PrefixMessage), MessageID: id.New(id.PrefixMessage), GenerationID: id.New(id.PrefixResponse),
	}
	path := conversationOrigin + chats + "/" + chat.ConversationID.String() + "/events?after=1-0"

	for _, count := range []int{1, 1000} {
		// Only the number of frames changes between subscriptions.
		delta := strings.Repeat("x", 1000/count)
		for i := range count {
			live.frames = append(live.frames, redispreview.Event{
				Cursor: fmt.Sprintf("1-%d", i+1), Update: segment.Content(delta, strings.Repeat(delta, i+1)),
			})
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: "__Host-chatz-session", Value: f.alice.token})
		w := httptest.NewRecorder()
		live.until = time.Now().Add(200 * time.Millisecond)
		queries.Store(0)
		f.alice.server.ServeHTTP(w, req)

		// Both requests deliver every frame using just the two attach queries.
		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, count, strings.Count(w.Body.String(), "event: agui\n"))
		require.True(t, strings.HasSuffix(w.Body.String(), resetStream))
		require.EqualValues(t, 2, queries.Load(), "SQL calls for %d frames", count)
	}

	// Opening and reconnecting must never submit work.
	var commands int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM conversation_commands").Scan(&commands))
	require.Zero(t, commands)
}
