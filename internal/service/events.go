package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/rmorlok/chatz/internal/auth"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
	"github.com/rmorlok/chatz/internal/preview/redispreview"
)

// liveDelivery shares a single admission limit across all conversations
// served by this API. Only the events pool can block waiting for updates.
type liveDelivery struct {
	snapshots snapshotReader
	events    eventReader
	slots     chan struct{} // One occupied slot per attached viewer.
}

// snapshotReader reads a draft and cursor without waiting for new data.
type snapshotReader interface {
	Snapshot(context.Context, preview.Scope) (redispreview.Snapshot, error)
}

// eventReader follows a viewer's cursor without access to the publisher,
// command relay or workflow.
type eventReader interface {
	Read(context.Context, id.ID, string, time.Duration) (redispreview.Batch, error)
}

const (
	// Bound both the time spent waiting for a quiet model and the time
	// a slow viewer can hold up delivery of a single bounded Redis page.
	eventWait         = 2 * time.Second
	writeTimeout      = 3 * time.Second
	heartbeatInterval = 10 * time.Second

	// This transport-level reset discards the resume ID. A TEXT_RESET
	// inside a normal Chatz frame only replaces one generation's text.
	resetStream = "id:\nevent: reset\ndata: {}\n\n"
)

// events attaches a viewer to an existing conversation. Check access
// before looking up any Redis state, including on automatic reconnect.
// A saved history remains available even when live delivery is disabled.
func (a conversationAPI) events(c *gin.Context) {
	query, ok := conversationQuery(c, "after")
	last := c.Request.Header.Values("Last-Event-ID")
	if !ok || len(last) > 1 {
		conversationError(c, database.ErrInvalidConversation)
		return
	}
	after := query.Get("after")
	if len(last) == 1 {
		// EventSource keeps the original URL on reconnect. Its latest
		// delivered ID supersedes the older snapshot cursor in that URL.
		after = last[0]
	}

	owner, conversation := auth.Session(c).UserID, id.ID(c.Param("id"))
	attach, cancel := context.WithTimeout(c.Request.Context(), time.Second)
	epoch, err := a.store.StreamAccess(attach, owner, conversation)
	cancel()
	if err != nil {
		conversationError(c, err)
		return
	}
	if a.live == nil {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "previews_unavailable"})
		return
	}

	// Reserve capacity only after authorization, before opening SSE or
	// starting a monitor. Keep the slot until the last blocking read
	// returns, even if the browser has already disconnected.
	select {
	case a.live.slots <- struct{}{}:
		defer func() { <-a.live.slots }()
	default:
		c.Header("Retry-After", "5")
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "stream_capacity"})
		return
	}

	// The monitor checks the session and conversation on a timer, even
	// during a long silence. An archive and restore between checks still
	// invalidates this subscription via the execution epoch.
	stop := auth.GuardStream(c, func(ctx context.Context) error {
		current, err := a.store.StreamAccess(ctx, owner, conversation)
		if err != nil {
			return err
		}
		if current != epoch {
			return database.ErrAccessDenied
		}
		return nil
	})
	defer stop()
	ctx, detach := context.WithCancel(c.Request.Context())
	defer detach()
	unregister := context.AfterFunc(a.streams, detach)
	defer unregister()
	if ctx.Err() != nil {
		conversationError(c, database.ErrAccessDenied)
		return
	}

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-store, no-transform")
	c.Header("X-Accel-Buffering", "no")
	follow(ctx, c.Writer, a.live.events, conversation, after)
}

// follow pulls one bounded batch at a time, flushing it before requesting
// another. This gives each tab independent backpressure with no unbounded
// queue. Disconnecting only ends this reader.
func follow(ctx context.Context, w http.ResponseWriter, live eventReader, conversation id.ID, after string) {
	// Flush headers even if no frames are available. Give native clients
	// a retry delay in case the connection drops during an outage.
	if !writeEvents(ctx, w, "retry: 5000\n\n", nil) {
		return
	}
	nextHeartbeat := time.Now().Add(heartbeatInterval)
	for ctx.Err() == nil {
		batch, err := live.Read(ctx, conversation, after, eventWait)
		if ctx.Err() != nil {
			return
		}
		if err != nil || batch.Reset {
			// Expired drafts, lost history and outages all need the same
			// recovery. No SQL transcript or provisional suffix is replayed.
			writeEvents(ctx, w, resetStream, nil)
			return
		}
		if len(batch.Events) == 0 {
			if time.Now().Before(nextHeartbeat) {
				continue
			}
			if !writeEvents(ctx, w, ": keepalive\n\n", nil) {
				return
			}
		} else {
			if !writeEvents(ctx, w, "", batch.Events) {
				return
			}
			after = batch.Events[len(batch.Events)-1].Cursor
		}
		nextHeartbeat = time.Now().Add(heartbeatInterval)
	}
}

// writeEvents flushes either a fixed control frame or a page of Redis
// events. The ID and event name come from the validated Redis reader.
// Encode only the public envelope. JSON escaping keeps model newlines
// inside the data line and prevents them from injecting SSE fields.
func writeEvents(ctx context.Context, w http.ResponseWriter, control string, events []redispreview.Event) bool {
	// Write through Gin for headers and byte accounting, but flush the
	// underlying socket directly. Gin's Flush drops net/http's flush error.
	socket := w
	if wrapped, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
		socket = wrapped.Unwrap()
	}
	controller := http.NewResponseController(socket)
	err := controller.SetWriteDeadline(time.Now().Add(writeTimeout))
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		return false
	}
	if control != "" {
		if ctx.Err() != nil {
			return false
		}
		if _, err := w.Write([]byte(control)); err != nil {
			return false
		}
	}
	for _, event := range events {
		data, err := json.Marshal(event.Data)
		if err != nil || ctx.Err() != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", event.Cursor, event.Name, data); err != nil {
			return false
		}
	}
	if ctx.Err() != nil || controller.Flush() != nil {
		return false
	}
	// Only a successful flush starts another idle wait. On failure keep
	// the deadline in force while net/http finishes the response.
	err = controller.SetWriteDeadline(time.Time{})
	return err == nil || errors.Is(err, http.ErrNotSupported)
}
