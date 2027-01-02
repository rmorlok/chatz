package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/preview"
	"github.com/rmorlok/chatz/internal/preview/redispreview"
)

// TestLiveViewerCapacity fills the API's entire subscription pool with a
// quiet viewer. Other conversations must still load and Redis must stay ready.
func TestLiveViewerCapacity(t *testing.T) {
	ctx := t.Context()
	clients := liveTestClients(t, 1)
	f := newConversationFixtureWithLive(t, clients.live)
	first, err := f.store.Create(ctx, f.alice.owner, "first", "")
	require.NoError(t, err)
	second, err := f.store.Create(ctx, f.bob.owner, "second", "")
	require.NoError(t, err)
	server := httptest.NewServer(f.alice.server)
	t.Cleanup(server.Close)

	// Replay opens the only connection. XREAD checks it out again and
	// holds it while Alice waits for the first frame.
	require.Equal(t, 1, clients.subscriptions.Options().PoolSize)
	require.Equal(t, 1, clients.subscriptions.Options().MaxActiveConns)
	const events = "/events?after=0-0"
	reader := openEvents(t, f.alice, server.URL, chats+"/"+first.ConversationID.String()+events, "")
	require.Eventually(t, func() bool {
		stats := clients.subscriptions.PoolStats()
		return stats.Hits > 0 && stats.TotalConns == 1 && stats.IdleConns == 0
	}, time.Second, time.Millisecond)

	// Check ownership before exposing capacity. Bob gets a retryable HTTP
	// response for his own chat before any SSE headers have been sent.
	path := chats + "/" + second.ConversationID.String()
	f.alice.request("GET", path+events, "", "", http.StatusNotFound)
	attach, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(attach, http.MethodGet, conversationOrigin+path+events, nil)
	req.AddCookie(&http.Cookie{Name: "__Host-chatz-session", Value: f.bob.token})
	w := httptest.NewRecorder()
	f.bob.server.ServeHTTP(w, req)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Equal(t, "5", w.Header().Get("Retry-After"))
	require.JSONEq(t, `{"error":"stream_capacity"}`, w.Body.String())

	// The ordinary pool can still retrieve a live cursor and ping Redis.
	var detail conversationDetail
	f.bob.get(path, &detail)
	require.Equal(t, "0-0", detail.StreamCursor)
	clients.probeRedis(ctx, NewLogger(io.Discard))
	require.False(t, clients.degraded.Load())

	// Rejecting Bob leaves Alice's subscription intact. Disconnecting
	// Alice releases the slot so Bob can attach with his saved cursor.
	publisher := redispreview.New(clients.redis)
	scope := preview.Scope{ConversationID: first.ConversationID, BranchID: first.BranchID}
	require.NoError(t, publisher.Publish(ctx, scope.Status("working")))
	require.Contains(t, readFrame(t, reader), `"status":"working"`)
	server.CloseClientConnections()
	require.Eventually(t, func() bool { return len(clients.live.slots) == 0 }, 2*eventWait, 10*time.Millisecond)
	resumed := openEvents(t, f.bob, server.URL, path+events, detail.StreamCursor)
	other := preview.Scope{ConversationID: second.ConversationID, BranchID: second.BranchID}
	require.NoError(t, publisher.Publish(ctx, other.Status("working")))
	require.Contains(t, readFrame(t, resumed), `"status":"working"`)
}
