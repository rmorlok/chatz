package redispreview

import (
	"context"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
)

// testStore creates an isolated pool and a fresh conversation on real
// Redis. Tests can expire or remove their own keys without flushing Redis.
func testStore(t *testing.T) (*Store, preview.Segment) {
	t.Helper()
	address := os.Getenv("CHATZ_TEST_REDIS_ADDRESS")
	if address == "" {
		t.Skip("set CHATZ_TEST_REDIS_ADDRESS for real Redis preview tests")
	}
	client := redis.NewClient(&redis.Options{
		Addr: address, Password: os.Getenv("CHATZ_TEST_REDIS_PASSWORD"),
		PoolSize: 6, ContextTimeoutEnabled: true, MaxRetries: -1, DialerRetries: 1,
	})
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Ping(t.Context()).Err())
	segment := preview.Segment{
		Scope: preview.Scope{ConversationID: id.New(id.PrefixConversation),
			BranchID: id.New(id.PrefixBranch), TurnID: id.New(id.PrefixTurn)},
		ParentID: id.New(id.PrefixMessage), MessageID: id.New(id.PrefixMessage),
		GenerationID: id.New(id.PrefixResponse),
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = client.Del(ctx, streamKey(segment.ConversationID), draftKey(segment.Scope)).Err()
	})
	return New(client), segment
}

// dropReply loses a single server response on a test-owned Redis socket.
// The second read waits for the real socket deadline just as it would
// during a network outage. No other Redis clients are affected.
type dropReply struct {
	net.Conn
	drop *atomic.Bool
}

// Read simulates a lost acknowledgement after Redis executes the command.
func (c dropReply) Read(b []byte) (int, error) {
	if c.drop.Swap(false) {
		if _, err := c.Conn.Read(b); err != nil {
			return 0, err
		}
	}
	return c.Conn.Read(b)
}

// TestLostAcknowledgement checks that a stalled publisher fails promptly
// and that the next full replacement repairs an ambiguous delivery.
func TestLostAcknowledgement(t *testing.T) {
	reader, s := testStore(t)
	ctx := t.Context()
	var drop atomic.Bool
	opts := *reader.client.Options()
	dial := opts.Dialer
	opts.Dialer = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return dropReply{Conn: conn, drop: &drop}, nil
	}
	client := redis.NewClient(&opts)
	defer client.Close()
	writer := New(client)
	require.NoError(t, writer.Publish(ctx, s.Start()))

	// Lose the reply to the delta. A viewer can already see that text.
	drop.Store(true)
	start := time.Now()
	require.Error(t, writer.Publish(ctx, s.Content("abc", "abc")))
	require.Less(t, time.Since(start), time.Second)
	seen, err := reader.Snapshot(ctx, s.Scope)
	require.NoError(t, err)
	require.NotNil(t, seen.Draft)
	require.Equal(t, "abc", seen.Draft.Text)

	// The client reconnects. Replace the preview once, with no duplicate
	// suffix from replaying the lost acknowledgement.
	require.NoError(t, writer.Publish(ctx, s.Reset("abcdef")))
	page, err := reader.Read(ctx, s.ConversationID, seen.Cursor, 0)
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
	require.Equal(t, "TEXT_RESET", page.Events[0].Data.Event.Type)
	require.Equal(t, "abcdef", page.Events[0].Data.Event.Text)
}

// TestPublishDraft verifies that one expiring draft follows its text
// events even when the conversation receives later status hints.
func TestPublishDraft(t *testing.T) {
	store, s := testStore(t)
	ctx := t.Context()
	require.NoError(t, store.Publish(ctx, s.RunStarted()))
	require.NoError(t, store.Publish(ctx, s.Start()))
	require.NoError(t, store.Publish(ctx, s.Content("Meet", "Meet")))
	before, err := store.Snapshot(ctx, s.Scope)
	require.NoError(t, err)
	require.NotNil(t, before.Draft)
	require.Equal(t, s, before.Draft.Segment)
	require.Equal(t, "Meet", before.Draft.Text)
	require.Equal(t, before.Cursor, before.Draft.Cursor)

	// Each append refreshes the draft TTL. The stream contains only the
	// delta, while the draft carries the accumulated message.
	key := draftKey(s.Scope)
	require.NoError(t, store.client.PExpire(ctx, key, time.Second).Err())
	require.NoError(t, store.Publish(ctx, s.Content(" later", "Meet later")))
	require.Greater(t, store.client.PTTL(ctx, key).Val(), time.Minute)
	require.NoError(t, store.Publish(ctx, s.Status("working")))
	after, err := store.Snapshot(ctx, s.Scope)
	require.NoError(t, err)
	require.NotNil(t, after.Draft)
	require.Equal(t, "Meet later", after.Draft.Text)
	require.NotEqual(t, after.Draft.Cursor, after.Cursor)
	replay, err := store.Read(ctx, s.ConversationID, before.Cursor, 0)
	require.NoError(t, err)
	require.Len(t, replay.Events, 2)
	require.Equal(t, after.Draft.Cursor, replay.Events[0].Cursor)
	require.Equal(t, " later", replay.Events[0].Data.Event.Delta)
	require.Nil(t, replay.Events[0].Draft)
	require.Equal(t, after.Cursor, replay.Events[1].Cursor)

	// A different branch or turn never sees this draft.
	other := s.Scope
	other.BranchID = id.New(id.PrefixBranch)
	for _, scope := range []preview.Scope{other, {ConversationID: s.ConversationID}} {
		snapshot, err := store.Snapshot(ctx, scope)
		require.NoError(t, err)
		require.Nil(t, snapshot.Draft)
		require.Equal(t, after.Cursor, snapshot.Cursor)
	}

	// End removes the matching draft. Final notifications remain readable.
	require.NoError(t, store.Publish(ctx, s.End()))
	require.NoError(t, store.Publish(ctx, s.Refresh()))
	require.NoError(t, store.Publish(ctx, s.RunFinished(false)))
	require.Zero(t, store.client.Exists(ctx, key).Val())
	replay, err = store.Read(ctx, s.ConversationID, after.Cursor, 0)
	require.NoError(t, err)
	require.Len(t, replay.Events, 3)
	require.Equal(t, "TEXT_MESSAGE_END", replay.Events[0].Data.Event.Type)
	require.Equal(t, "REFRESH", replay.Events[1].Data.Event.Type)
	require.Equal(t, "RUN_FINISHED", replay.Events[2].Data.Event.Type)
}

// TestLatePublishers simulates Temporal retrying after the first worker
// lost its heartbeats. That worker can still finish provider setup late.
func TestLatePublishers(t *testing.T) {
	store, first := testStore(t)
	ctx := t.Context()
	replacement := first
	replacement.GenerationID = id.New(id.PrefixResponse)
	publish := func(u preview.Update) error {
		u.AttemptOrder = "100-1"
		if u.Data.GenerationID == replacement.GenerationID {
			u.AttemptOrder = "100-2"
		}
		return store.Publish(ctx, u)
	}

	// A replacement can recover a missed start via a complete reset.
	require.NoError(t, publish(first.Start()))
	require.NoError(t, publish(first.Content("old", "old")))
	require.NoError(t, publish(replacement.Reset("new")))
	before, err := store.Snapshot(ctx, first.Scope)
	require.NoError(t, err)
	require.NotNil(t, before.Draft)
	require.Equal(t, replacement.GenerationID, before.Draft.GenerationID)
	require.Equal(t, "new", before.Draft.Text)

	// Neither the superseded worker nor an ambiguous duplicate delta
	// can append, replace or remove the newer generation.
	for _, late := range []preview.Update{
		first.Content(" suffix", "old suffix"), first.Start(), first.Reset("old"),
		first.End(), first.Refresh(), replacement.Content("new", "new"),
	} {
		require.Error(t, publish(late))
	}
	after, err := store.Snapshot(ctx, first.Scope)
	require.NoError(t, err)
	require.Equal(t, before, after)

	// Evict just the stream. Ordering survives in the draft. Rebuild
	// the stream with a full replacement before resuming live deltas.
	key := streamKey(first.ConversationID)
	require.NoError(t, store.client.Del(ctx, key).Err())
	require.Error(t, publish(first.Start()))
	require.Error(t, publish(first.Reset("late")))
	require.Error(t, publish(replacement.Content("!", "new!")))
	require.NoError(t, publish(replacement.Reset("new!")))
	require.NoError(t, publish(replacement.Content("!", "new!!")))
	repaired, err := store.Snapshot(ctx, replacement.Scope)
	require.NoError(t, err)
	require.NotNil(t, repaired.Draft)
	require.Equal(t, "new!!", repaired.Draft.Text)

	// A matching refresh alone is enough if the end was lost. Closing
	// the span also prevents a late reset from reopening it.
	require.NoError(t, publish(replacement.Refresh()))
	require.Zero(t, store.client.Exists(ctx, draftKey(first.Scope)).Val())
	require.Error(t, publish(replacement.Reset("late")))
}

// TestTerminalBeforeStart protects a turn that timed out while the
// provider was opening its stream. No draft existed at settlement.
func TestTerminalBeforeStart(t *testing.T) {
	store, s := testStore(t)
	ctx := t.Context()
	require.NoError(t, store.Publish(ctx, s.RunStarted()))
	require.NoError(t, store.Publish(ctx, s.RunError()))

	// A worker that missed cancellation cannot revive the terminal turn.
	require.Error(t, store.Publish(ctx, s.Start()))
	require.Error(t, store.Publish(ctx, s.Reset("late")))
	require.Zero(t, store.client.Exists(ctx, draftKey(s.Scope)).Val())
}

// TestRetention checks exact trimming and expiry independently. A reader
// cannot keep a quiet stream or its draft alive.
func TestRetention(t *testing.T) {
	store, s := testStore(t)
	store.maxLen = 3
	store.draftTTL, store.streamTTL = 100*time.Millisecond, 500*time.Millisecond
	ctx := t.Context()
	require.NoError(t, store.Publish(ctx, s.Start()))
	for range 5 {
		require.NoError(t, store.Publish(ctx, s.Status("working")))
	}
	key := streamKey(s.ConversationID)
	require.EqualValues(t, 3, store.client.XLen(ctx, key).Val())

	// Losing a draft alone requires a reset. The producer can recover
	// without resending the original start event.
	require.Eventually(t, func() bool {
		n, err := store.client.Exists(ctx, draftKey(s.Scope)).Result()
		return err == nil && n == 0
	}, time.Second, 10*time.Millisecond)
	require.Error(t, store.Publish(ctx, s.Content("hello", "hello")))
	require.NoError(t, store.Publish(ctx, s.Reset("hello")))
	require.NoError(t, store.Publish(ctx, s.End()))

	// Repeated reads leave the stream's original idle deadline in place.
	require.Eventually(t, func() bool {
		baseline, err := store.Snapshot(ctx, s.Scope)
		return err == nil && baseline.Cursor == emptyCursor
	}, 2*time.Second, 25*time.Millisecond)
}

// TestReadPages bounds the work of a single reader regardless of how far
// it fell behind while retaining an exact suffix for its next request.
func TestReadPages(t *testing.T) {
	store, s := testStore(t)
	ctx := t.Context()
	for range batchSize + 1 {
		require.NoError(t, store.Publish(ctx, s.Status("working")))
	}
	first, err := store.Read(ctx, s.ConversationID, emptyCursor, 0)
	require.NoError(t, err)
	require.Len(t, first.Events, batchSize)

	// Requesting the remainder must not duplicate the last event.
	cursor := first.Events[batchSize-1].Cursor
	last, err := store.Read(ctx, s.ConversationID, cursor, 0)
	require.NoError(t, err)
	require.Len(t, last.Events, 1)
	require.NotEqual(t, cursor, last.Events[0].Cursor)
}
