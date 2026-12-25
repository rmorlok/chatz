package database

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

const invitedEmail = "Alice.Demo+one@example.org"

func testIdentity() VerifiedIdentity {
	return VerifiedIdentity{
		Issuer: "https://issuer.example", Subject: "User1", DisplayName: "Alice",
		Email: " Alice.Demo+one@EXAMPLE.ORG ", EmailVerified: true,
	}
}

func testRequest(proof string) LoginRequest {
	return LoginRequest{
		BrowserBinding: newSecret(), Nonce: newSecret(), ProtectedVerifier: []byte("encrypted"),
		InvitationSecret: proof, ReturnPath: "/chat",
	}
}

func claim(t *testing.T, a *Accounts, proof string) Login {
	t.Helper()
	request := testRequest(proof)
	state, err := a.BeginLogin(t.Context(), request)
	require.NoError(t, err)
	login, err := a.ConsumeLogin(t.Context(), state, request.BrowserBinding)
	require.NoError(t, err)
	return login
}

func enroll(t *testing.T, a *Accounts) (Session, string) {
	t.Helper()
	_, proof, err := a.Invite(t.Context(), invitedEmail, time.Hour)
	require.NoError(t, err)
	session, token, err := a.FinishLogin(t.Context(), claim(t, a, proof), testIdentity(), "", time.Hour, 2*time.Hour)
	require.NoError(t, err)
	return session, token
}

func TestInvitationInput(t *testing.T) {
	address, err := canonicalEmail(testIdentity().Email)
	require.NoError(t, err)
	require.Equal(t, invitedEmail, address)
	for _, invalid := range []string{"", "@", "Demo <demo@example.org>", "a@b,c@d", "a\nb@example.org"} {
		_, err := canonicalEmail(invalid)
		require.ErrorIs(t, err, ErrInvalidInvite)
	}
	a := NewAccounts(nil, time.Now)
	_, proof, err := a.Invite(t.Context(), invitedEmail, 0)
	require.ErrorIs(t, err, ErrInvalidInvite)
	require.Empty(t, proof)
	for _, invalid := range []string{"", "//evil.example", "https://evil.example", "/%2fhost", "/\\host"} {
		req := testRequest("")
		req.ReturnPath = invalid
		_, err := a.BeginLogin(t.Context(), req)
		require.ErrorIs(t, err, ErrAccessDenied)
	}
}

func TestBrowserBoundLogin(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	a := NewAccounts(db, func() time.Time { return now })
	inv, proof, err := a.Invite(ctx, testIdentity().Email, time.Hour)
	require.NoError(t, err)
	require.Equal(t, invitedEmail, inv.Email)
	req := testRequest(proof)
	state, err := a.BeginLogin(ctx, req)
	require.NoError(t, err)
	var storedState, storedBinding, storedProof []byte
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT l.state_digest, l.browser_binding_digest, i.token_digest
		FROM login_transactions l JOIN invitations i ON i.id = l.invite_id
		WHERE i.id = $1 AND i.consumed_at IS NULL`, inv.ID).Scan(&storedState, &storedBinding, &storedProof))
	require.Equal(t, digest(state), storedState)
	require.Equal(t, digest(req.BrowserBinding), storedBinding)
	require.Equal(t, digest(proof), storedProof)

	_, err = a.ConsumeLogin(ctx, state, newSecret())
	require.ErrorIs(t, err, ErrAccessDenied)
	_, err = a.ConsumeLogin(ctx, newSecret(), req.BrowserBinding)
	require.ErrorIs(t, err, ErrAccessDenied)
	login, err := a.ConsumeLogin(ctx, state, req.BrowserBinding)
	require.NoError(t, err)
	require.Equal(t, req.Nonce, login.Nonce)
	require.Equal(t, req.ProtectedVerifier, login.ProtectedVerifier)
	require.Equal(t, req.ReturnPath, login.ReturnPath)
	_, err = a.ConsumeLogin(ctx, state, req.BrowserBinding)
	require.ErrorIs(t, err, ErrAccessDenied)
	state, err = a.BeginLogin(ctx, req)
	require.NoError(t, err)
	now = now.Add(LoginLifetime)
	_, err = a.ConsumeLogin(ctx, state, req.BrowserBinding)
	require.ErrorIs(t, err, ErrAccessDenied)
	_, _, err = a.FinishLogin(ctx, login, testIdentity(), "", time.Hour, time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)
	_, err = a.BeginLogin(ctx, req)
	require.NoError(t, err)
	var remaining int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM login_transactions").Scan(&remaining))
	require.Equal(t, 1, remaining)
}

func TestInvitationEligibility(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	now := time.Now().UTC()
	a := NewAccounts(db, func() time.Time { return now })
	inv, proof, err := a.Invite(ctx, invitedEmail, time.Minute)
	require.NoError(t, err)
	for _, identity := range []VerifiedIdentity{
		{Issuer: "issuer", Subject: "sub", Email: invitedEmail, EmailVerified: false},
		{Issuer: "issuer", Subject: "sub", Email: "alice.demo+one@example.org", EmailVerified: true},
		{Issuer: "issuer", Subject: "sub", Email: "Alice.Demo@example.org", EmailVerified: true},
	} {
		_, token, err := a.FinishLogin(ctx, claim(t, a, proof), identity, "", time.Hour, time.Hour)
		require.ErrorIs(t, err, ErrAccessDenied)
		require.Empty(t, token)
	}
	for _, invalid := range []string{newSecret(), inv.ID.String()} {
		_, err := a.BeginLogin(ctx, testRequest(invalid))
		require.ErrorIs(t, err, ErrAccessDenied)
	}
	login := claim(t, a, proof)
	now = inv.ExpiresAt
	_, _, err = a.FinishLogin(ctx, login, testIdentity(), "", time.Hour, time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)
	_, err = a.BeginLogin(ctx, testRequest(proof))
	require.ErrorIs(t, err, ErrAccessDenied)

	inv, proof, err = a.Invite(ctx, invitedEmail, time.Hour)
	require.NoError(t, err)
	login = claim(t, a, proof)
	require.NoError(t, a.RevokeInvitation(ctx, inv.ID))
	require.NoError(t, a.RevokeInvitation(ctx, inv.ID))
	_, _, err = a.FinishLogin(ctx, login, testIdentity(), "", time.Hour, time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)
	_, err = a.BeginLogin(ctx, testRequest(proof))
	require.ErrorIs(t, err, ErrAccessDenied)
	require.ErrorIs(t, a.RevokeInvitation(ctx, id.New(id.PrefixInvitation)), ErrNotFound)
	users, err := a.ListUsers(ctx)
	require.NoError(t, err)
	require.Empty(t, users)
}

func TestConcurrentRedemption(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	a := NewAccounts(db, time.Now)
	inv, proof, err := a.Invite(ctx, invitedEmail, time.Hour)
	require.NoError(t, err)
	// Different identities and independent callbacks contend on the invitation.
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, subject := range []string{"first", "second"} {
		login := claim(t, a, proof)
		go func() {
			identity := testIdentity()
			identity.Subject = subject
			<-start
			_, _, err := a.FinishLogin(ctx, login, identity, "", time.Hour, time.Hour)
			results <- err
		}()
	}
	close(start)
	require.ElementsMatch(t, []error{nil, ErrAccessDenied}, []error{<-results, <-results})
	var users, identities, sessions, consumed int
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT (SELECT count(*) FROM users), (SELECT count(*) FROM identities),
			   (SELECT count(*) FROM sessions), (SELECT count(*) FROM invitations WHERE consumed_by IS NOT NULL)`).
		Scan(&users, &identities, &sessions, &consumed))
	require.Equal(t, 1, users)
	require.Equal(t, 1, identities)
	require.Equal(t, 1, sessions)
	require.Equal(t, 1, consumed)
	require.ErrorIs(t, a.RevokeInvitation(ctx, inv.ID), ErrInviteConsumed)
	_, err = a.BeginLogin(ctx, testRequest(proof))
	require.ErrorIs(t, err, ErrAccessDenied)
}

func TestSessionsAndIdentity(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	a := NewAccounts(db, func() time.Time { return now })
	first, token := enroll(t, a)
	var stored []byte
	require.NoError(t, db.QueryRowContext(ctx, "SELECT token_digest FROM sessions WHERE id = $1", first.ID).Scan(&stored))
	require.Equal(t, digest(token), stored)
	_, err := a.CheckSession(ctx, first.ID.String(), 0)
	require.ErrorIs(t, err, ErrAccessDenied)

	// Matching email or a different issuer is insufficient for returning login.
	other := testIdentity()
	other.Subject = "user1"
	_, _, err = a.FinishLogin(ctx, claim(t, a, ""), other, "", time.Hour, time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)
	other = testIdentity()
	other.Issuer += "/different"
	_, _, err = a.FinishLogin(ctx, claim(t, a, ""), other, "", time.Hour, time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)
	identity := testIdentity()
	identity.Email = "changed@example.org"
	login := claim(t, a, "")
	second, next, err := a.FinishLogin(ctx, login, identity, "", time.Hour, 2*time.Hour)
	require.NoError(t, err)
	require.Equal(t, first.UserID, second.UserID)
	require.NotEqual(t, first.ID, second.ID)
	_, _, err = a.FinishLogin(ctx, login, identity, "", time.Hour, 2*time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)
	require.NoError(t, a.RevokeSession(ctx, next))
	require.NoError(t, a.RevokeSession(ctx, next))
	_, err = a.CheckSession(ctx, next, 0)
	require.ErrorIs(t, err, ErrAccessDenied)

	now = now.Add(30 * time.Minute)
	passive, err := a.CheckSession(ctx, token, 0)
	require.NoError(t, err)
	require.True(t, first.IdleExpiresAt.Equal(passive.IdleExpiresAt))
	active, err := a.CheckSession(ctx, token, 2*time.Hour)
	require.NoError(t, err)
	require.True(t, active.IdleExpiresAt.Equal(first.ExpiresAt))
	now = first.ExpiresAt
	_, err = a.CheckSession(ctx, token, time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)

	short, token, err := a.FinishLogin(ctx, claim(t, a, ""), identity, "", time.Minute, time.Hour)
	require.NoError(t, err)
	now = short.IdleExpiresAt
	_, err = a.CheckSession(ctx, token, time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)
}

func TestDisableAccount(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	a := NewAccounts(db, time.Now)
	first, token := enroll(t, a)
	_, second, err := a.FinishLogin(ctx, claim(t, a, ""), testIdentity(), "", time.Hour, time.Hour)
	require.NoError(t, err)
	_, old, err := a.Invite(ctx, invitedEmail, time.Hour)
	require.NoError(t, err)
	pending := claim(t, a, old)
	returning := claim(t, a, "")
	done := make(chan error, 1)
	go func() {
		_, _, err := a.FinishLogin(ctx, returning, testIdentity(), "", time.Hour, time.Hour)
		done <- err
	}()
	require.NoError(t, a.RevokeUser(ctx, first.UserID))
	if err := <-done; err != nil {
		require.ErrorIs(t, err, ErrAccessDenied)
	}
	require.NoError(t, a.RevokeUser(ctx, first.UserID))
	var active int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE revoked_at IS NULL").Scan(&active))
	require.Zero(t, active)
	for _, secret := range []string{token, second} {
		_, err := a.CheckSession(ctx, secret, 0)
		require.ErrorIs(t, err, ErrAccessDenied)
	}
	_, _, err = a.FinishLogin(ctx, claim(t, a, ""), testIdentity(), "", time.Hour, time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)
	_, err = a.BeginLogin(ctx, testRequest(old))
	require.ErrorIs(t, err, ErrAccessDenied)
	other := testIdentity()
	other.Subject = "different"
	_, _, err = a.FinishLogin(ctx, pending, other, "", time.Hour, time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)

	// A fresh invite cannot rebind a disabled identity. The user insert and
	// invite consumption must both roll back on the identity conflict.
	retry, proof, err := a.Invite(ctx, invitedEmail, time.Hour)
	require.NoError(t, err)
	_, _, err = a.FinishLogin(ctx, claim(t, a, proof), testIdentity(), "", time.Hour, time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)
	before, err := a.ListUsers(ctx)
	require.NoError(t, err)

	// Repeating the revocation closes invitations issued since the first one,
	// even for a different identity. It must not alter the disabled account.
	pending = claim(t, a, proof)
	require.NoError(t, a.RevokeUser(ctx, first.UserID))
	_, err = a.BeginLogin(ctx, testRequest(proof))
	require.ErrorIs(t, err, ErrAccessDenied)
	_, _, err = a.FinishLogin(ctx, pending, other, "", time.Hour, time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)
	require.NoError(t, a.RevokeInvitation(ctx, retry.ID))
	users, err := a.ListUsers(ctx)
	require.NoError(t, err)
	require.Equal(t, before, users)
	require.Len(t, users, 1)
	require.NotNil(t, users[0].DisabledAt)
	require.Equal(t, first.AccessEpoch+1, users[0].AccessEpoch)
}

func TestStaleSessionEpoch(t *testing.T) {
	db := dbtest.New(t)
	a := NewAccounts(db, time.Now)
	session, token := enroll(t, a)
	_, err := db.ExecContext(t.Context(), `UPDATE users SET access_epoch = access_epoch + 1 WHERE id = $1`, session.UserID)
	require.NoError(t, err)
	_, err = a.CheckSession(t.Context(), token, time.Hour)
	require.ErrorIs(t, err, ErrAccessDenied)
}

func TestCaseSensitiveUserRevocation(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	a := NewAccounts(db, time.Now)
	upper, lower := id.ID("usr_K9mZ3pQ7bR5xV2nL"), id.ID("usr_k9mZ3pQ7bR5xV2nL")
	_, err := db.ExecContext(ctx, `INSERT INTO users (id, display_name, email, created_at)
		VALUES ($1, 'A', 'alice@example.org', now()), ($2, 'B', 'bob@example.org', now())`, upper, lower)
	require.NoError(t, err)
	require.ErrorIs(t, a.RevokeUser(ctx, id.New(id.PrefixUser)), ErrNotFound)
	require.NoError(t, a.RevokeUser(ctx, upper))
	users, err := a.ListUsers(ctx)
	require.NoError(t, err)
	require.Len(t, users, 2)
	require.Equal(t, upper, users[0].ID)
	require.NotNil(t, users[0].DisabledAt)
	require.Equal(t, lower, users[1].ID)
	require.Nil(t, users[1].DisabledAt)
}
