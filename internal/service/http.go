package service

import (
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/rmorlok/chatz/internal/auth"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/web"
)

// NewLogger admits only operational fields. Use constant log messages, never
// raw request data, config values or arbitrary error text.
func NewLogger(out io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 {
				switch a.Key {
				case slog.TimeKey, slog.LevelKey, slog.MessageKey,
					"component", "request_id", "route", "status", "elapsed_ms":
					return a
				}
			}
			return slog.Attr{}
		},
	}))
}

const requestID = "X-Request-ID"

// apiRouter puts the browser guard ahead of every private handler. The
// streams context allows graceful shutdown to release long-lived readers.
func apiRouter(streams context.Context, logger *slog.Logger, now func() time.Time, browser *auth.Browser,
	conversations *database.Conversations, live *liveDelivery) http.Handler {
	r := router(logger, now, web.Handler())
	// Gin captures the active middleware when each route is registered.
	browser.Register(r)
	if conversations != nil {
		registerConversations(streams, r, conversations, live)
	}
	return r
}

func router(logger *slog.Logger, now func() time.Time, fallback http.Handler) *gin.Engine {
	r := gin.New()
	r.RedirectTrailingSlash = false
	_ = r.SetTrustedProxies(nil)
	// Gin's default access and recovery middleware can log URLs and headers.
	r.Use(func(c *gin.Context) {
		start := now()
		id := rand.Text()
		c.Header(requestID, id)
		c.Set(requestID, id)
		defer func() {
			if recover() != nil {
				c.AbortWithStatus(http.StatusInternalServerError)
			}
			// FullPath is a registered template or empty for unmatched routes.
			logger.Info("request", "request_id", id, "route", c.FullPath(),
				"status", c.Writer.Status(), "elapsed_ms", now().Sub(start).Milliseconds())
		}()
		c.Next()
	})
	r.NoRoute(gin.WrapH(fallback))
	return r
}

func probes(ready *atomic.Bool, clients *roleClients) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case clients.redis == nil:
			io.WriteString(w, `{"status":"ready"}`)
		case clients.degraded.Load():
			// Loss of the live delivery cache must not evict a healthy API.
			io.WriteString(w, `{"status":"degraded","redis":"unavailable"}`)
		default:
			io.WriteString(w, `{"status":"ready","redis":"connected"}`)
		}
	})
	return mux
}
