package service

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
	"github.com/rmorlok/chatz/internal/preview/redispreview"
)

// liveTestClients uses production API pools, isolated per test so closing
// one to simulate an outage does not interfere with other viewers.
func liveTestClients(t *testing.T, limit int) *roleClients {
	t.Helper()
	addr := os.Getenv("CHATZ_TEST_REDIS_ADDRESS")
	if addr == "" {
		t.Skip("set CHATZ_TEST_REDIS_ADDRESS to test live conversation delivery")
	}
	cfg := config.Settings{
		API:   &config.APISettings{MaxLiveViewers: limit},
		Redis: &config.Redis{Address: config.Value(addr), Password: config.Value(os.Getenv("CHATZ_TEST_REDIS_PASSWORD"))},
	}
	clients, err := openClients(t.Context(), config.API, cfg, NewLogger(io.Discard))
	require.NoError(t, err)
	t.Cleanup(clients.close)
	require.False(t, clients.degraded.Load())
	return clients
}

// openEvents makes a real streaming HTTP request through the same browser
// guard as the snapshot. Reading the initial retry field verifies that
// headers are flushed even before Redis has a frame for this viewer.
func openEvents(t *testing.T, client conversationClient, server, path, last string) *bufio.Reader {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server+path, nil)
	require.NoError(t, err)
	req.Host = strings.TrimPrefix(conversationOrigin, "https://")
	req.AddCookie(&http.Cookie{Name: "__Host-chatz-session", Value: client.token})
	if last != "" {
		req.Header.Set("Last-Event-ID", last)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	require.Equal(t, "no", resp.Header.Get("X-Accel-Buffering"))
	require.Contains(t, resp.Header.Get("Cache-Control"), "no-store")
	reader := bufio.NewReader(resp.Body)
	require.Equal(t, "retry: 5000\n\n", readFrame(t, reader))
	return reader
}

// readFrame preserves every field and the terminating blank line so
// unexpected duplicate data or an unescaped newline fails the test.
func readFrame(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var frame strings.Builder
	for {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		frame.WriteString(line)
		if line == "\n" {
			return frame.String()
		}
	}
}

// TestLiveViewers verifies independent delivery, resume precedence, repair
// after missed content and reset after a worker replaces a generation.
func TestLiveViewers(t *testing.T) {
	ctx := t.Context()
	clients := liveTestClients(t, 0)
	live := redispreview.New(clients.redis)
	f := newConversationFixtureWithLive(t, clients.live)
	chat, err := f.store.Create(ctx, f.alice.owner, "chat", "")
	require.NoError(t, err)
	path := chats + "/" + chat.ConversationID.String() + "/events?after=0-0"
	server := httptest.NewServer(f.alice.server)
	t.Cleanup(server.Close)
	first := openEvents(t, f.alice, server.URL, path, "")
	second := openEvents(t, f.alice, server.URL, path, "")

	// Redis supplies the event ID. The SSE body carries only the public
	// frame, even when a delta looks like an injected event.
	s := preview.Segment{
		Scope:    preview.Scope{ConversationID: chat.ConversationID, BranchID: chat.BranchID, TurnID: id.New(id.PrefixTurn)},
		ParentID: id.New(id.PrefixMessage), MessageID: id.New(id.PrefixMessage), GenerationID: id.New(id.PrefixResponse),
	}
	publish := func(update preview.Update, readers ...*bufio.Reader) string {
		t.Helper()
		require.NoError(t, live.Publish(ctx, update))
		snap, err := live.Snapshot(ctx, s.Scope)
		require.NoError(t, err)
		data, err := json.Marshal(update.Data)
		require.NoError(t, err)
		want := "id: " + snap.Cursor + "\nevent: " + update.Name + "\ndata: " + string(data) + "\n\n"
		for _, reader := range readers {
			require.Equal(t, want, readFrame(t, reader))
		}
		return snap.Cursor
	}
	publish(s.Start(), first, second)
	text := "first\nevent: fake\n\n"
	last := publish(s.Content(text, text), first, second)

	// A reconnect still has the original URL. Last-Event-ID excludes
	// both previously received frames while the other tab keeps reading.
	resumed := openEvents(t, f.alice, server.URL, path, last)
	publish(s.Content("!", text+"!"), second, resumed)
	before := publish(s.Reset("repaired"), second, resumed)

	// A cursor from the old generation cannot resume after replacement.
	// A Redis outage directs viewers back to saved state as well.
	s.GenerationID = id.New(id.PrefixResponse)
	require.NoError(t, live.Publish(ctx, s.Start()))
	stale := openEvents(t, f.alice, server.URL, path, before)
	require.Equal(t, resetStream, readFrame(t, stale))
	require.NoError(t, clients.subscriptions.Close())
	offline := openEvents(t, f.alice, server.URL, path, before)
	require.Equal(t, resetStream, readFrame(t, offline))

	// None of these connections submitted work or acknowledged history.
	saved, err := f.store.Snapshot(ctx, f.alice.owner, chat.ConversationID, chat.BranchID)
	require.NoError(t, err)
	require.Zero(t, saved.Conversation.CommandSeq)
	require.Zero(t, saved.Branch.SeenThrough)
	require.Empty(t, saved.Messages)
	require.Nil(t, saved.Turn)
}

// TestLiveDisabled keeps saved history accessible without a configured
// Redis client and checks ownership before revealing stream availability.
func TestLiveDisabled(t *testing.T) {
	f := newConversationFixture(t)
	chat, err := f.store.Create(t.Context(), f.alice.owner, "chat", "")
	require.NoError(t, err)
	path := chats + "/" + chat.ConversationID.String()
	var detail conversationDetail
	f.alice.get(path, &detail)
	require.Empty(t, detail.StreamCursor)
	require.Nil(t, detail.Draft)
	f.alice.request("GET", path+"/events", "", "", 503)
	f.bob.request("GET", path+"/events", "", "", 404)
}

// TestLiveAccess checks authorization before exposing stream availability
// and verifies that an archive/restore invalidates an already open reader.
func TestLiveAccess(t *testing.T) {
	clients := liveTestClients(t, 0)
	f := newConversationFixtureWithLive(t, clients.live)
	chat, err := f.store.Create(t.Context(), f.alice.owner, "chat", "")
	require.NoError(t, err)
	path := chats + "/" + chat.ConversationID.String() + "/events?after=0-0"
	f.guest.request("GET", path, "", "", 401)
	f.bob.request("GET", path, "", "", 404)
	f.alice.request("GET", path+"&after=1-0", "", "", 422)
	f.alice.request("GET", path+"&stop=true", "", "", 422)

	// Start a quiet stream, then change the execution epoch underneath
	// the subscriber. Even an immediate restore requires a fresh attach.
	server := httptest.NewServer(f.alice.server)
	t.Cleanup(server.Close)
	reader := openEvents(t, f.alice, server.URL, path, "")
	_, err = f.db.ExecContext(t.Context(), `UPDATE conversations SET archived_at = now(),
		execution_epoch = execution_epoch + 1 WHERE id = $1`, chat.ConversationID)
	require.NoError(t, err)
	f.alice.request("GET", path, "", "", 409)
	_, err = f.db.ExecContext(t.Context(), `UPDATE conversations SET archived_at = NULL,
		execution_epoch = execution_epoch + 1 WHERE id = $1`, chat.ConversationID)
	require.NoError(t, err)
	_, err = reader.ReadByte()
	require.ErrorIs(t, err, io.EOF)

	// An old cursor confers no rights after logout.
	f.alice.request("POST", "/auth/logout", "", "", 204)
	f.alice.request("GET", path, "", "", 401)
}
