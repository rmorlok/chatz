package database

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/mail"
	"strings"
	"time"
	"unicode"

	"github.com/rmorlok/chatz/internal/id"
)

var (
	ErrInvalidInvite  = errors.New("invalid invitation email or lifetime")
	ErrNotFound       = errors.New("user or invitation not found")
	ErrInviteConsumed = errors.New("invitation already used")
	ErrAccessDenied   = errors.New("access denied")
)

// Accounts owns short transactions. External identity verification is performed
// by the caller, outside these transactions.
type Accounts struct {
	db  *sql.DB
	now func() time.Time
}

func NewAccounts(db *sql.DB, now func() time.Time) *Accounts {
	return &Accounts{db: db, now: now}
}

func (a *Accounts) timestamp() time.Time {
	return a.now().UTC().Truncate(time.Microsecond)
}

type User struct {
	ID          id.ID
	Email       string
	DisabledAt  *time.Time
	AccessEpoch int64
}

type Invitation struct {
	ID        id.ID
	Email     string
	ExpiresAt time.Time
}

func newSecret() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func digest(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// Accept a bare email address. Preserve the local part, including case, dots
// and plus tags. Provider-specific aliases must not broaden an invitation.
func canonicalEmail(email string) (string, error) {
	s := strings.TrimSpace(email)
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Address != s || strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", ErrInvalidInvite
	}
	at := strings.LastIndexByte(s, '@')
	if at < 1 || at == len(s)-1 {
		return "", ErrInvalidInvite
	}
	return s[:at+1] + strings.ToLower(s[at+1:]), nil
}

// Invite returns the bearer proof once, separately from the public metadata.
func (a *Accounts) Invite(ctx context.Context, email string, ttl time.Duration) (Invitation, string, error) {
	email, err := canonicalEmail(email)
	if err != nil || ttl < time.Microsecond {
		return Invitation{}, "", ErrInvalidInvite
	}
	now := a.timestamp()
	inv := Invitation{ID: id.New(id.PrefixInvitation), Email: email, ExpiresAt: now.Add(ttl).Truncate(time.Microsecond)}
	secret := newSecret()
	_, err = statements.Insert("invitations").
		Columns("id", "email", "token_digest", "created_at", "expires_at").
		Values(inv.ID, inv.Email, digest(secret), now, inv.ExpiresAt).
		RunWith(a.db).ExecContext(ctx)
	if err != nil {
		return Invitation{}, "", err
	}
	return inv, secret, nil
}

func (a *Accounts) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := a.db.QueryContext(ctx, "SELECT id, email, disabled_at, access_epoch FROM users ORDER BY email, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var users []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Email, &u.DisabledAt, &u.AccessEpoch); err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

func (a *Accounts) RevokeInvitation(ctx context.Context, invitationID id.ID) error {
	if err := invitationID.ValidatePrefix(id.PrefixInvitation); err != nil {
		return err
	}
	var consumed bool
	err := a.db.QueryRowContext(ctx, `
		UPDATE invitations
		SET revoked_at = CASE WHEN consumed_at IS NULL THEN COALESCE(revoked_at, $2) END
		WHERE id = $1 RETURNING consumed_at IS NOT NULL`, invitationID, a.timestamp()).Scan(&consumed)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case consumed:
		return ErrInviteConsumed
	default:
		return err
	}
}

// RevokeUser serializes with session issuance at the user row. Keep identities
// bound and close any other invitations outstanding for this address. Repeating
// it closes invitations issued since, without advancing the epoch again.
func (a *Accounts) RevokeUser(ctx context.Context, userID id.ID) error {
	if err := userID.ValidatePrefix(id.PrefixUser); err != nil {
		return err
	}
	return Transaction(ctx, a.db, nil, func(tx DB) error {
		var email string
		var disabled bool
		err := tx.QueryRowContext(ctx, `
			SELECT email, disabled_at IS NOT NULL FROM users WHERE id = $1 FOR UPDATE`, userID).
			Scan(&email, &disabled)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		now := a.timestamp()
		if !disabled {
			if _, err := tx.ExecContext(ctx, `
				UPDATE users SET disabled_at = $2, access_epoch = access_epoch + 1 WHERE id = $1`,
				userID, now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions SET revoked_at = $2 WHERE user_id = $1 AND revoked_at IS NULL`,
			userID, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE invitations SET revoked_at = $2
			WHERE email = $1 AND consumed_at IS NULL AND revoked_at IS NULL`, email, now)
		return err
	})
}
