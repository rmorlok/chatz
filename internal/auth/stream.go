package auth

import (
	"context"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/rmorlok/chatz/internal/database"
)

const (
	streamKey           = "chatz.stream"
	streamCheckInterval = 5 * time.Second
	sessionCheckTimeout = time.Second
)

// streamChecks binds passive checks to the browser that opened the stream.
// Neither revalidation nor reading a frame can extend the session lifetime.
type streamChecks struct {
	now     func() time.Time
	session func(context.Context) (database.Session, error)
}

// GuardStream monitors an authenticated GET after the handler has checked
// initial resource access. Call it before obtaining the stream's request
// context. Stop delivery on context cancellation and defer the returned
// function to cancel and join the monitor when the handler leaves.
//
// recheck verifies continuing resource access. It runs off the request
// goroutine, so capture immutable IDs rather than using the Gin context.
func GuardStream(c *gin.Context, recheck func(context.Context) error) func() {
	checks := c.MustGet(streamKey).(streamChecks)
	session := Session(c)
	ctx, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(ctx)

	// The initial resource lookup may have outlasted the session. Never
	// open a stream with an expired principal or a missing resource check.
	remaining := checks.remaining(session)
	if remaining <= 0 || recheck == nil {
		cancel()
		return cancel
	}

	// An independent timer cuts off delivery at the known deadline even
	// during a slow query. Real activity in another tab can extend idle
	// time, which we learn on the next successful passive check.
	expiry := time.AfterFunc(remaining, cancel)
	ticker := time.NewTicker(streamCheckInterval)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		defer expiry.Stop()
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				remaining := checks.revalidate(ctx, session, recheck)
				if remaining <= 0 {
					return
				}
				expiry.Reset(remaining)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// remaining bounds delivery by both the idle and absolute expiration.
func (s streamChecks) remaining(session database.Session) time.Duration {
	deadline := session.ExpiresAt
	if session.IdleExpiresAt.Before(deadline) {
		deadline = session.IdleExpiresAt
	}
	return deadline.Sub(s.now())
}

// revalidate shares one timeout between the session and resource checks.
// Any failed query, changed principal or denied resource ends the stream.
func (s streamChecks) revalidate(ctx context.Context, initial database.Session, recheck func(context.Context) error) time.Duration {
	ctx, cancel := context.WithTimeout(ctx, sessionCheckTimeout)
	defer cancel()
	current, err := s.session(ctx)
	if err != nil || current.ID != initial.ID || current.UserID != initial.UserID || current.AccessEpoch != initial.AccessEpoch {
		return 0
	}
	if recheck(ctx) != nil || ctx.Err() != nil {
		return 0
	}
	return s.remaining(current)
}
