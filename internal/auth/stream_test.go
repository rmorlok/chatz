package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database"
)

// guardedRequest supplies the already authenticated principal and a
// controllable stand-in for the single passive session query.
func guardedRequest(initial database.Session, check func(context.Context) (database.Session, error)) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/api/live", nil)
	c.Header("Content-Type", "text/event-stream")
	c.Set(sessionKey, initial)
	c.Set(streamKey, streamChecks{now: time.Now, session: check})
	return c
}

// TestStreamCheckCadence gives a quiet, sparse and busy stream identical
// lifetimes. Only elapsed time can trigger either authorization query.
func TestStreamCheckCadence(t *testing.T) {
	for _, count := range []int{0, 1, 1000} {
		synctest.Test(t, func(t *testing.T) {
			expires := time.Now().Add(time.Hour)
			session := database.Session{IdleExpiresAt: expires, ExpiresAt: expires}
			var sessions, conversations int
			c := guardedRequest(session, func(context.Context) (database.Session, error) {
				sessions++
				return session, nil
			})
			stop := GuardStream(c, func(context.Context) error {
				conversations++
				return nil
			})
			defer stop()

			// Spread the frames over two check intervals, or stay silent
			// throughout. The middleware already authorized attachment.
			duration := 2*streamCheckInterval + time.Second
			if count == 0 {
				time.Sleep(duration)
			}
			for range count {
				_, err := c.Writer.WriteString("data: delta\n\n")
				require.NoError(t, err)
				c.Writer.Flush()
				time.Sleep(duration / time.Duration(count))
			}

			// Join the monitor before inspecting its counters.
			require.NoError(t, c.Request.Context().Err())
			stop()
			require.Equal(t, 2, sessions, "session queries for %d writes", count)
			require.Equal(t, 2, conversations, "conversation queries for %d writes", count)
		})
	}
}

// TestStreamDeadlines checks that expiration interrupts even a silent
// stream before its next periodic database check.
func TestStreamDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// An idle session expires before the first recheck is due.
		session := database.Session{IdleExpiresAt: time.Now().Add(time.Second), ExpiresAt: time.Now().Add(time.Hour)}
		c := guardedRequest(session, func(context.Context) (database.Session, error) {
			return session, nil
		})
		stop := GuardStream(c, func(context.Context) error { return nil })
		defer stop()
		<-c.Request.Context().Done()
		require.Equal(t, session.IdleExpiresAt, time.Now())
	})

	synctest.Test(t, func(t *testing.T) {
		// Activity in another tab moves the idle deadline forward.
		// Even so, the absolute session deadline still takes precedence.
		next := time.Now().Add(streamCheckInterval)
		session := database.Session{IdleExpiresAt: next.Add(time.Second), ExpiresAt: next.Add(2 * time.Second)}
		c := guardedRequest(session, func(context.Context) (database.Session, error) {
			renewed := session
			renewed.IdleExpiresAt = next.Add(time.Hour)
			return renewed, nil
		})
		stop := GuardStream(c, func(context.Context) error { return nil })
		defer stop()
		<-c.Request.Context().Done()
		require.Equal(t, session.ExpiresAt, time.Now())
	})
}

// TestStreamRevalidationFailure ends delivery on query failures and
// invalidation, without waiting for another frame.
func TestStreamRevalidationFailure(t *testing.T) {
	for _, reason := range []string{"session error", "revocation", "conversation error", "timeout"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Start with a valid session and fail the first periodic check.
				start := time.Now()
				expires := start.Add(time.Hour)
				initial := database.Session{IdleExpiresAt: expires, ExpiresAt: expires}
				c := guardedRequest(initial, func(ctx context.Context) (database.Session, error) {
					switch reason {
					case "session error":
						return database.Session{}, errors.New("database unavailable")
					case "revocation":
						changed := initial
						changed.AccessEpoch++
						return changed, nil
					}
					return initial, nil
				})
				stop := GuardStream(c, func(ctx context.Context) error {
					if reason == "timeout" {
						<-ctx.Done()
						return ctx.Err()
					}
					return database.ErrConversationNotFound
				})
				defer stop()

				// A stalled query gets only the combined check budget.
				<-c.Request.Context().Done()
				want := streamCheckInterval
				if reason == "timeout" {
					want += sessionCheckTimeout
				}
				require.Equal(t, want, time.Since(start))
			})
		})
	}
}
