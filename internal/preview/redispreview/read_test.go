package redispreview

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
)

// TestIndependentReaders checks that both waiting viewers receive the
// same Redis entry and can each resume from its cursor.
func TestIndependentReaders(t *testing.T) {
	store, segment := testStore(t)
	ctx, conversation := t.Context(), segment.ConversationID
	initial, err := store.Snapshot(ctx, segment.Scope)
	require.NoError(t, err)
	require.Equal(t, "0-0", initial.Cursor)

	// Block both viewers on the empty stream. The test owns this pool,
	// so two checked-out connections indicate both reads are underway.
	var readers sync.WaitGroup
	var batches [2]Batch
	var errs [2]error
	for i := range batches {
		readers.Go(func() {
			batches[i], errs[i] = store.Read(ctx, conversation, initial.Cursor, 2*time.Second)
		})
	}
	defer readers.Wait()
	require.Eventually(t, func() bool {
		stats := store.client.PoolStats()
		return stats.TotalConns >= stats.IdleConns+2
	}, time.Second, 5*time.Millisecond)
	require.NoError(t, store.Publish(ctx, segment.Start()))
	readers.Wait()

	// A single publish wakes both readers. No consumer acknowledges or
	// removes an entry for another viewer.
	for i, batch := range batches {
		require.NoError(t, errs[i])
		require.False(t, batch.Reset)
		require.Len(t, batch.Events, 1)
		require.Equal(t, "TEXT_MESSAGE_START", batch.Events[0].Data.Event.Type)
	}
	require.Equal(t, batches[0], batches[1])

	// Replay the new suffix from each viewer's cursor, excluding the
	// already delivered start event.
	require.NoError(t, store.Publish(ctx, segment.Content("hello", "hello")))
	latest, err := store.Snapshot(ctx, segment.Scope)
	require.NoError(t, err)
	for _, batch := range batches {
		next, err := store.Read(ctx, conversation, batch.Events[0].Cursor, 0)
		require.NoError(t, err)
		require.False(t, next.Reset)
		require.Len(t, next.Events, 1)
		require.Equal(t, latest.Cursor, next.Events[0].Cursor)
		require.Equal(t, "hello", next.Events[0].Data.Event.Delta)
	}
}

// TestReadDeadlines distinguishes an idle stream from a caller timeout.
func TestReadDeadlines(t *testing.T) {
	store, segment := testStore(t)
	ctx, conversation := t.Context(), segment.ConversationID

	// A quiet interval gives the subscriber a chance to send a heartbeat.
	start := time.Now()
	idle, err := store.Read(ctx, conversation, "0-0", 50*time.Millisecond)
	require.NoError(t, err)
	require.GreaterOrEqual(t, time.Since(start), 25*time.Millisecond)
	require.False(t, idle.Reset)
	require.Empty(t, idle.Events)

	// A shorter request deadline must interrupt a longer Redis wait.
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	start = time.Now()
	_, err = store.Read(short, conversation, "0-0", 2*time.Second)
	require.Error(t, err)
	require.Less(t, time.Since(start), time.Second)
}

// requireReset checks that a viewer must refresh the snapshot before
// applying any more deltas to an unverifiable prefix.
func requireReset(t *testing.T, store *Store, conversation id.ID, after string) {
	t.Helper()
	batch, err := store.Read(t.Context(), conversation, after, 0)
	require.NoError(t, err)
	require.True(t, batch.Reset, "cursor %q", after)
	require.Empty(t, batch.Events)
}

// TestReplayGap rejects invalid cursors, trimmed prefixes and lost streams.
func TestReplayGap(t *testing.T) {
	store, segment := testStore(t)
	ctx, conversation := t.Context(), segment.ConversationID
	store.maxLen = 2

	// Even a well-formed Redis ID is unusable if it never existed here.
	require.NoError(t, store.Publish(ctx, segment.Start()))
	first, err := store.Snapshot(ctx, segment.Scope)
	require.NoError(t, err)
	requireReset(t, store, conversation, "$")
	requireReset(t, store, conversation, "1-0")

	// Neither the initial empty snapshot nor the trimmed start event
	// gives the reader a safe baseline for the remaining suffix.
	require.NoError(t, store.Publish(ctx, segment.Content("a", "a")))
	require.NoError(t, store.Publish(ctx, segment.Content("b", "ab")))
	requireReset(t, store, conversation, "0-0")
	requireReset(t, store, conversation, first.Cursor)

	// Losing the stream alone invalidates even its most recent cursor.
	latest, err := store.Snapshot(ctx, segment.Scope)
	require.NoError(t, err)
	require.NoError(t, store.client.Del(ctx, streamKey(conversation)).Err())
	requireReset(t, store, conversation, latest.Cursor)
}

// TestMissingDelta keeps both the requested cursor and the tail, but
// loses a frame in between. Replaying just the suffix would corrupt text.
func TestMissingDelta(t *testing.T) {
	store, s := testStore(t)
	ctx := t.Context()
	require.NoError(t, store.Publish(ctx, s.Start()))
	start, err := store.Snapshot(ctx, s.Scope)
	require.NoError(t, err)

	// Drop the middle delta even though the latest draft is intact.
	require.NoError(t, store.Publish(ctx, s.Content("a", "a")))
	require.NoError(t, store.Publish(ctx, s.Content("b", "ab")))
	middle, err := store.Snapshot(ctx, s.Scope)
	require.NoError(t, err)
	require.NoError(t, store.Publish(ctx, s.Content("c", "abc")))
	require.NoError(t, store.client.XDel(ctx, streamKey(s.ConversationID), middle.Cursor).Err())

	// The reader must discard the whole batch and reload the replacement.
	requireReset(t, store, s.ConversationID, start.Cursor)
	recovered, err := store.Snapshot(ctx, s.Scope)
	require.NoError(t, err)
	require.NotNil(t, recovered.Draft)
	require.Equal(t, "abc", recovered.Draft.Text)
}

// TestDraftBaselineChanged requires a new snapshot after a replacement
// or expiry, even when the original cursor still exists in the stream.
func TestDraftBaselineChanged(t *testing.T) {
	store, segment := testStore(t)
	ctx, conversation := t.Context(), segment.ConversationID

	// A viewer disconnects after seeing a prefix and a status event.
	require.NoError(t, store.Publish(ctx, segment.Start()))
	require.NoError(t, store.Publish(ctx, segment.Content("old", "old")))
	require.NoError(t, store.Publish(ctx, segment.Status("working")))
	before, err := store.Snapshot(ctx, segment.Scope)
	require.NoError(t, err)
	require.NotNil(t, before.Draft)

	// A replacement starts on the same message while the viewer is away.
	segment.GenerationID = id.New(id.PrefixResponse)
	require.NoError(t, store.Publish(ctx, segment.Start()))
	require.NoError(t, store.Publish(ctx, segment.Content("new", "new")))
	requireReset(t, store, conversation, before.Cursor)
	after, err := store.Snapshot(ctx, segment.Scope)
	require.NoError(t, err)
	require.NotNil(t, after.Draft)
	require.Equal(t, "new", after.Draft.Text)

	// Saved state may already show no turn or a different one. Both
	// viewers can follow a healthy stream without seeing this draft.
	other := segment.Scope
	other.TurnID = id.New(id.PrefixTurn)
	requireCursorOnly := func(cursor string) {
		t.Helper()
		for _, scope := range []preview.Scope{{ConversationID: conversation}, other} {
			snapshot, err := store.Snapshot(ctx, scope)
			require.NoError(t, err)
			require.Equal(t, Snapshot{Cursor: cursor}, snapshot, "requested turn %q", scope.TurnID)
		}
	}
	requireCursorOnly(after.Cursor)

	// Let only the draft expire. The stream can no longer prove that
	// the viewer's provisional text is still current.
	key := draftKey(segment.Scope)
	require.NoError(t, store.client.PExpire(ctx, key, 25*time.Millisecond).Err())
	require.Eventually(t, func() bool {
		n, err := store.client.Exists(ctx, key).Result()
		return err == nil && n == 0
	}, time.Second, 10*time.Millisecond)
	requireReset(t, store, conversation, after.Cursor)

	// The missing draft has no resumable baseline. A reconnect should
	// wait for a newer snapshot instead of requesting this cursor again.
	requireCursorOnly("")
	expired, err := store.Snapshot(ctx, segment.Scope)
	require.NoError(t, err)
	require.Empty(t, expired.Cursor)
	require.Nil(t, expired.Draft)

	// A stale generation at the same key cannot restore the cursor.
	require.NoError(t, store.client.HSet(ctx, key, "gen", before.Draft.GenerationID.String()).Err())
	requireReset(t, store, conversation, after.Cursor)
	requireCursorOnly("")

	// Once the terminal hint arrives, replay no longer needs a draft.
	require.NoError(t, store.Publish(ctx, segment.RunFinished(false)))
	finished, err := store.Snapshot(ctx, segment.Scope)
	require.NoError(t, err)
	require.NotEmpty(t, finished.Cursor)
	requireCursorOnly(finished.Cursor)
	batch, err := store.Read(ctx, conversation, finished.Cursor, 0)
	require.NoError(t, err)
	require.False(t, batch.Reset)
}
