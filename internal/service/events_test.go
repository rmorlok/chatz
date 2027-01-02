package service

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
	"github.com/rmorlok/chatz/internal/preview/redispreview"
)

// quietReader blocks for the requested interval without delivering a frame.
type quietReader struct{ liveReader }

// Read wakes on either a normal idle interval or subscription cancellation.
func (quietReader) Read(ctx context.Context, _ id.ID, _ string, block time.Duration) (redispreview.Batch, error) {
	select {
	case <-ctx.Done():
		return redispreview.Batch{}, ctx.Err()
	case <-time.After(block):
		return redispreview.Batch{}, nil
	}
}

// TestQuietSubscription checks that a completely idle connection stays
// alive without manufacturing a replay cursor or a transcript change.
func TestQuietSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		w := httptest.NewRecorder()
		time.AfterFunc(2*heartbeatInterval+time.Second, cancel)
		follow(ctx, w, quietReader{}, id.New(id.PrefixConversation), "0-0")

		// A disconnect stops the loop without an extra reset event.
		require.Equal(t, "retry: 5000\n\n: keepalive\n\n: keepalive\n\n", w.Body.String())
	})
}

// slowSocket simulates a client that reads headers but stops consuming
// response data. Only the server's write deadline can interrupt its flush.
type slowSocket struct {
	*httptest.ResponseRecorder
	deadline time.Time
	flushes  int
}

// SetWriteDeadline records the deadline applied to the underlying socket.
func (w *slowSocket) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

// FlushError accepts the opening frame and times out on the first page.
func (w *slowSocket) FlushError() error {
	w.flushes++
	if w.flushes == 1 {
		return nil
	}
	time.Sleep(time.Until(w.deadline))
	return errors.New("write deadline exceeded")
}

// TestSlowSubscriber ensures a failed flush behind Gin stops the reader
// before it can request another page or build up a queue.
func TestSlowSubscriber(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := &slowSocket{ResponseRecorder: httptest.NewRecorder()}
		c, _ := gin.CreateTestContext(socket)
		s := preview.Scope{ConversationID: id.New(id.PrefixConversation), BranchID: id.New(id.PrefixBranch)}
		reader := &frameBurst{}
		for range 33 {
			reader.frames = append(reader.frames, redispreview.Event{Cursor: "1-0", Update: s.Status("working")})
		}

		// The first page exhausts its deadline. One frame remains unread.
		start := time.Now()
		follow(t.Context(), c.Writer, reader, s.ConversationID, "0-0")
		require.Equal(t, writeTimeout, time.Since(start))
		require.Equal(t, 2, socket.flushes)
		require.Len(t, reader.frames, 1)
	})
}
