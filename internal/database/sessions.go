package database

import (
	"context"
	"time"

	"github.com/rmorlok/chatz/internal/id"
)

// Session contains no bearer credential or digest.
type Session struct {
	ID            id.ID
	UserID        id.ID
	AccessEpoch   int64
	IdleExpiresAt time.Time
	ExpiresAt     time.Time
}

type sessionRow struct {
	Session
	tokenDigest []byte
	createdAt   time.Time
}

func (*sessionRow) cols() []string {
	return []string{"id", "user_id", "token_digest", "access_epoch", "created_at", "idle_expires_at", "expires_at"}
}

func (s *sessionRow) fields() []any {
	return []any{&s.ID, &s.UserID, &s.tokenDigest, &s.AccessEpoch, &s.createdAt, &s.IdleExpiresAt, &s.ExpiresAt}
}

func (s *sessionRow) values() []any {
	return []any{s.ID, s.UserID, s.tokenDigest, s.AccessEpoch, s.createdAt, s.IdleExpiresAt, s.ExpiresAt}
}

// CheckSession checks both the session and the account. Pass zero for passive
// checks (such as a stream heartbeat) that should not extend idle time.
func (a *Accounts) CheckSession(ctx context.Context, token string, idle time.Duration) (Session, error) {
	if token == "" || idle < 0 {
		return Session{}, ErrAccessDenied
	}
	now := a.timestamp()
	const valid = `s.token_digest = $1 AND s.revoked_at IS NULL
		AND s.idle_expires_at > $2 AND s.expires_at > $2
		AND u.id = s.user_id AND u.disabled_at IS NULL AND u.access_epoch = s.access_epoch`
	const columns = `s.id, s.user_id, s.access_epoch, s.idle_expires_at, s.expires_at`
	var s Session
	args := []any{digest(token), now}
	query := `SELECT ` + columns + ` FROM sessions s, users u WHERE ` + valid
	if idle > 0 {
		query = `UPDATE sessions s SET idle_expires_at = LEAST(s.expires_at, GREATEST(s.idle_expires_at, $3))
			FROM users u WHERE ` + valid + ` RETURNING ` + columns
		args = append(args, now.Add(idle))
	}
	err := a.db.QueryRowContext(ctx, query, args...).Scan(
		&s.ID, &s.UserID, &s.AccessEpoch, &s.IdleExpiresAt, &s.ExpiresAt)
	return s, accessError(err)
}

// RevokeSession logs out only this browser. Repeated logout is harmless.
func (a *Accounts) RevokeSession(ctx context.Context, token string) error {
	return revokeSession(ctx, a.db, token, a.timestamp())
}

func revokeSession(ctx context.Context, db DB, token string, now time.Time) error {
	_, err := db.ExecContext(ctx, `UPDATE sessions SET revoked_at = $2
		WHERE token_digest = $1 AND revoked_at IS NULL`, digest(token), now)
	return err
}
