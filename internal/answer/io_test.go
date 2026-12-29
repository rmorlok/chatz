package answer

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/preview"
)

type queryCounter struct{ atomic.Int64 }

func (n *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	n.Add(1)
	return ctx
}

func (*queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type unavailablePublisher struct{ calls int }

func (p *unavailablePublisher) Publish(context.Context, preview.Update) error {
	p.calls++
	return errors.New("previews unavailable")
}

func TestAnswerSQLIndependentOfChunkCount(t *testing.T) {
	ctx := t.Context()
	// Trace real queries on a private pool connected to this test's clone.
	conn, err := dbtest.New(t).Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	var cfg *pgx.ConnConfig
	require.NoError(t, conn.Raw(func(raw any) error {
		cfg = raw.(*stdlib.Conn).Conn().Config()
		return nil
	}))
	var queries queryCounter
	cfg.Tracer = &queries
	db := stdlib.OpenDB(*cfg)
	defer db.Close()
	store := database.NewConversations(db, time.Now)

	text := strings.Repeat("x", 1000)
	saveCost := func(chunks int, sink preview.Publisher) int64 {
		t.Helper()
		segment := runningSegment(t, db, store)

		queries.Store(0)
		g := Start(ctx, sink, segment)
		delta := strings.Repeat("x", len(text)/chunks)
		for range chunks {
			g.Append(ctx, delta)
		}
		require.Zero(t, queries.Load())
		require.NoError(t, g.Save(ctx, store))
		cost := queries.Load()
		require.Positive(t, cost)
		t.Logf("For %d chunks the save used %d SQL calls including transaction boundaries", chunks, cost)

		var saved string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT content FROM messages WHERE id = $1", segment.MessageID).Scan(&saved))
		require.Equal(t, text, saved)
		return cost
	}
	baseline := saveCost(1, &recorder{})
	var events recorder
	require.Equal(t, baseline, saveCost(1000, &events))
	require.Len(t, events, 1003) // Start, every delta, end and refresh.
	offline := &unavailablePublisher{}
	require.Equal(t, baseline, saveCost(1000, offline))
	require.Positive(t, offline.calls)
}
