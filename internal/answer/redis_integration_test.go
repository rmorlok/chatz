package answer

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/agent"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/preview"
	"github.com/rmorlok/chatz/internal/preview/redispreview"
)

// TestRedisLostCompletion cuts the worker's access to Redis after the first
// delta. A viewer can still read that prefix after the full answer commits.
func TestRedisLostCompletion(t *testing.T) {
	address := os.Getenv("CHATZ_TEST_REDIS_ADDRESS")
	if address == "" {
		t.Skip("set CHATZ_TEST_REDIS_ADDRESS to exercise real Redis previews")
	}
	ctx := t.Context()
	db := dbtest.New(t)
	store := database.NewConversations(db, time.Now)
	s := runningSegment(t, db, store)

	// Use independent clients so the outage affects only this publisher.
	connect := func() *redis.Client {
		t.Helper()
		client := redis.NewClient(&redis.Options{
			Addr: address, Password: os.Getenv("CHATZ_TEST_REDIS_PASSWORD"),
			ContextTimeoutEnabled: true, MaxRetries: -1,
		})
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.Ping(ctx).Err())
		return client
	}
	worker := connect()
	writer := redispreview.New(worker)
	reader := redispreview.New(connect())
	sink := publishFunc(func(ctx context.Context, u preview.Update) error {
		err := writer.Publish(ctx, u)
		if err == nil && u.Data.Event.Type == "TEXT_MESSAGE_CONTENT" {
			// Lose the rest of the deltas, repairs and final refresh.
			require.NoError(t, worker.Close())
		}
		return err
	})

	// The worker keeps the complete response despite the failed publisher.
	model := agent.NewScripted(agent.Script{Chunks: []agent.Chunk{{Text: "Meet"}, {Text: " on Friday"}}})
	stream, err := model.Stream(ctx, agent.Request{})
	require.NoError(t, err)
	g := Start(ctx, sink, s)
	require.NoError(t, g.Consume(ctx, stream))
	before, err := reader.Snapshot(ctx, g.live.Scope)
	require.NoError(t, err)
	require.NotNil(t, before.Draft)
	require.Equal(t, "Meet", before.Draft.Text)
	require.NoError(t, g.Save(ctx, store))

	// Redis missed the commit. Each reconnect still sees the old baseline,
	// while the saved head already contains the reserved assistant message.
	for range 2 {
		after, err := reader.Snapshot(ctx, g.live.Scope)
		require.NoError(t, err)
		require.Equal(t, before, after)
	}
	saved, err := store.Snapshot(ctx, s.OwnerID, s.ConversationID, s.BranchID)
	require.NoError(t, err)
	require.Equal(t, s.MessageID, saved.Branch.HeadMessageID)
	require.Len(t, saved.Messages, 2)
	require.Equal(t, "Meet on Friday", saved.Messages[1].Content)
	require.Equal(t, 1, model.Calls())
}
