package database

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/rmorlok/chatz/internal/id"
)

// LoginLifetime also bounds the HTTP callback binding cookie.
const LoginLifetime = 10 * time.Minute

// The OIDC client supplies a fresh binding, nonce, encrypted PKCE verifier and
// allowlisted return path. Only the digests of browser proofs go to PostgreSQL.
type LoginRequest struct {
	BrowserBinding    string
	Nonce             string
	ProtectedVerifier []byte
	InvitationSecret  string
	ReturnPath        string
}

// Login is the server-side result of claiming a callback before code exchange.
// Only FinishLogin can turn it into a session after the caller checks the claims.
type Login struct {
	id                id.ID
	Nonce             string
	ProtectedVerifier []byte
	ReturnPath        string
}

type VerifiedIdentity struct {
	Issuer        string
	Subject       string
	DisplayName   string
	Email         string
	EmailVerified bool
}

func accessError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAccessDenied
	}
	return err
}

func (a *Accounts) BeginLogin(ctx context.Context, req LoginRequest) (string, error) {
	path, err := url.ParseRequestURI(req.ReturnPath)
	if req.BrowserBinding == "" || req.Nonce == "" || len(req.ProtectedVerifier) == 0 ||
		err != nil || path.IsAbs() || !strings.HasPrefix(path.Path, "/") ||
		strings.HasPrefix(path.Path, "//") || strings.ContainsAny(path.Path, "\\\r\n") {
		return "", ErrAccessDenied
	}

	now := a.timestamp()
	var invitation id.ID
	if req.InvitationSecret != "" {
		err := a.db.QueryRowContext(ctx, `
			SELECT id FROM invitations WHERE token_digest = $1
			AND consumed_at IS NULL AND revoked_at IS NULL AND expires_at > $2`,
			digest(req.InvitationSecret), now).Scan(&invitation)
		if err != nil {
			return "", accessError(err)
		}
	}
	state := newSecret()
	// Successful callbacks delete their own transactions. Reap abandoned
	// attempts on the next login so protected verifiers don't accumulate.
	_, err = statements.Insert("login_transactions").
		Prefix("WITH expired AS (DELETE FROM login_transactions WHERE expires_at <= ?)", now).
		Columns("id", "state_digest", "browser_binding_digest", "nonce", "protected_verifier",
			"invite_id", "return_path", "created_at", "expires_at").
		Values(id.New(id.PrefixLoginTransaction), digest(state), digest(req.BrowserBinding),
			req.Nonce, req.ProtectedVerifier, invitation, req.ReturnPath, now, now.Add(LoginLifetime)).
		RunWith(a.db).ExecContext(ctx)
	if err != nil {
		return "", err
	}
	return state, nil
}

// ConsumeLogin spends the state even if the subsequent code exchange fails.
// No database lock is held during the provider round trip.
func (a *Accounts) ConsumeLogin(ctx context.Context, state, binding string) (Login, error) {
	var login Login
	err := a.db.QueryRowContext(ctx, `
		UPDATE login_transactions SET used_at = $3
		WHERE state_digest = $1 AND browser_binding_digest = $2
		  AND used_at IS NULL AND expires_at > $3
		RETURNING id, nonce, protected_verifier, return_path`,
		digest(state), digest(binding), a.timestamp()).
		Scan(&login.id, &login.Nonce, &login.ProtectedVerifier, &login.ReturnPath)
	return login, accessError(err)
}

// FinishLogin accepts only an identity verified by the OIDC client. Binding an
// identity, spending the invitation and rotating the session commit together.
// Pass an empty previousToken for a browser without a session.
func (a *Accounts) FinishLogin(ctx context.Context, login Login, identity VerifiedIdentity, previousToken string, idle, lifetime time.Duration) (Session, string, error) {
	if login.id.IsNil() || identity.Issuer == "" || identity.Subject == "" ||
		idle < time.Microsecond || lifetime < idle {
		return Session{}, "", ErrAccessDenied
	}
	secret := newSecret()
	var session Session
	err := Transaction(ctx, a.db, nil, func(tx DB) error {
		var invitation id.ID
		err := tx.QueryRowContext(ctx, `
			DELETE FROM login_transactions WHERE id = $1 AND used_at IS NOT NULL AND expires_at > $2
			RETURNING invite_id`, login.id, a.timestamp()).Scan(&invitation)
		if err != nil {
			return accessError(err)
		}
		if invitation.IsNil() {
			session.UserID, session.AccessEpoch, err = a.returningUser(ctx, tx, identity)
		} else {
			session.UserID, err = a.redeem(ctx, tx, invitation, identity)
		}
		if err != nil {
			return err
		}
		now := a.timestamp()
		if previousToken != "" {
			if err := revokeSession(ctx, tx, previousToken, now); err != nil {
				return err
			}
		}
		session.ID = id.New(id.PrefixSession)
		session.IdleExpiresAt = now.Add(idle).Truncate(time.Microsecond)
		session.ExpiresAt = now.Add(lifetime).Truncate(time.Microsecond)
		return insert(ctx, tx, "sessions", &sessionRow{Session: session, tokenDigest: digest(secret), createdAt: now})
	})
	if err != nil {
		return Session{}, "", err
	}
	return session, secret, nil
}

// Lock the account before issuing any session, just as RevokeUser does.
func (a *Accounts) returningUser(ctx context.Context, tx DB, identity VerifiedIdentity) (id.ID, int64, error) {
	var userID id.ID
	var epoch int64
	err := tx.QueryRowContext(ctx, `
		SELECT u.id, u.access_epoch FROM users u JOIN identities i ON i.user_id = u.id
		WHERE i.issuer = $1 AND i.subject = $2 AND u.disabled_at IS NULL FOR UPDATE OF u`,
		identity.Issuer, identity.Subject).Scan(&userID, &epoch)
	if err != nil {
		return id.Nil, 0, accessError(err)
	}
	_, err = tx.ExecContext(ctx, `UPDATE identities SET last_login_at = $3
		WHERE issuer = $1 AND subject = $2`, identity.Issuer, identity.Subject, a.timestamp())
	return userID, epoch, err
}

func (a *Accounts) redeem(ctx context.Context, tx DB, invitation id.ID, identity VerifiedIdentity) (id.ID, error) {
	email, err := canonicalEmail(identity.Email)
	if err != nil || !identity.EmailVerified {
		return id.Nil, ErrAccessDenied
	}
	// Recheck expiry after waiting for any concurrent redemption or revocation.
	var expires time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT expires_at FROM invitations WHERE id = $1 AND email = $2
		AND consumed_at IS NULL AND revoked_at IS NULL FOR UPDATE`, invitation, email).Scan(&expires)
	if err != nil {
		return id.Nil, accessError(err)
	}
	now := a.timestamp()
	if !now.Before(expires) {
		return id.Nil, ErrAccessDenied
	}
	userID := id.New(id.PrefixUser)
	_, err = tx.ExecContext(ctx, `INSERT INTO users (id, display_name, email, created_at)
		VALUES ($1, $2, $3, $4)`, userID, identity.DisplayName, email, now)
	if err != nil {
		return id.Nil, err
	}
	// A conflict includes disabled identities. Never rebind or re-enable one.
	var assigned id.ID
	err = tx.QueryRowContext(ctx, `
		INSERT INTO identities (id, user_id, issuer, subject, last_login_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (issuer, subject) DO NOTHING RETURNING user_id`,
		id.New(id.PrefixIdentity), userID, identity.Issuer, identity.Subject, now).Scan(&assigned)
	if err != nil {
		return id.Nil, accessError(err)
	}
	err = tx.QueryRowContext(ctx, `
		UPDATE invitations SET consumed_at = $2, consumed_by = $3
		WHERE id = $1 AND consumed_at IS NULL AND revoked_at IS NULL AND expires_at > $2
		RETURNING consumed_by`, invitation, now, userID).Scan(&assigned)
	return assigned, accessError(err)
}
