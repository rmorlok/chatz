package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/rmorlok/chatz/internal/database"
)

// An event stream can outlive the session that opened it. Check each outgoing
// batch or heartbeat without extending idle time. Stop forwarding on logout,
// disable, expiry or database failure, including across API replicas.
func (b *Browser) guardStream(c *gin.Context, token string) {
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	c.Request = c.Request.WithContext(ctx)
	c.Writer = &streamWriter{ResponseWriter: c.Writer, check: func() error {
		_, err := b.accounts.CheckSession(ctx, token, 0)
		if err != nil {
			cancel()
			return database.ErrAccessDenied
		}
		return nil
	}}
	c.Next()
}

type streamWriter struct {
	gin.ResponseWriter
	check func() error
}

func (w *streamWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *streamWriter) beforeWrite() error {
	mime, _, _ := strings.Cut(w.Header().Get("Content-Type"), ";")
	if strings.EqualFold(strings.TrimSpace(mime), "text/event-stream") {
		return w.check()
	}
	return nil
}

func (w *streamWriter) Write(p []byte) (int, error) {
	if err := w.beforeWrite(); err != nil {
		return 0, err
	}
	return w.ResponseWriter.Write(p)
}

func (w *streamWriter) WriteString(s string) (int, error) {
	if err := w.beforeWrite(); err != nil {
		return 0, err
	}
	return w.ResponseWriter.WriteString(s)
}
