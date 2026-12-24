package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
)

const (
	userID   = "usr_K9mZ3pQ7bR5xV2nL"
	inviteID = "inv_Bs89aJaL0ki6Cq2p"
)

type fakeAccounts struct {
	opened, closed bool
	output         io.Writer
	openErr, err   error
	email          string
	ttl            time.Duration
	users          []database.User
	user, invite   id.ID
}

func (f *fakeAccounts) Invite(_ context.Context, email string, ttl time.Duration) (database.Invitation, string, error) {
	f.email, f.ttl = email, ttl
	expiry := time.Date(2026, 5, 4, 10, 30, 0, 0, time.FixedZone("offset", 3600))
	return database.Invitation{ID: inviteID, ExpiresAt: expiry}, "one-time-proof", f.err
}

func (f *fakeAccounts) ListUsers(context.Context) ([]database.User, error) { return f.users, f.err }
func (f *fakeAccounts) RevokeUser(_ context.Context, target id.ID) error {
	f.user = target
	return f.err
}
func (f *fakeAccounts) RevokeInvitation(_ context.Context, target id.ID) error {
	f.invite = target
	return f.err
}
func (f *fakeAccounts) Close() error {
	f.closed = true
	return nil
}

func (f *fakeAccounts) run(t *testing.T, origin string, args ...string) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "operator.yaml")
	cfg := "database: {provider: postgres, host: localhost, user: chatz_operator, password: test-password, database: chatz}\n"
	if origin != "" {
		cfg += fmt.Sprintf("publicOrigin: %q\n", origin)
	}
	require.NoError(t, os.WriteFile(path, []byte(cfg), 0600))

	root := &cobra.Command{Use: "chatz", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(usersCommand(func(ctx context.Context, cfg config.Database) (accountStore, io.Closer, error) {
		require.Equal(t, config.Value("chatz_operator"), cfg.User)
		f.opened = true
		return f, f, f.openErr
	}))
	root.SetArgs(append(append([]string{"users"}, args...), "--config", path))
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	if f.output != nil {
		root.SetOut(f.output)
	}
	root.SetErr(&stderr)
	err := root.ExecuteContext(t.Context())
	require.Empty(t, stderr.String())
	require.Equal(t, f.opened && f.openErr == nil, f.closed)
	return stdout.String(), err
}

type failedOutput struct{}

func (failedOutput) Write(p []byte) (int, error) {
	return 0, errors.New(string(p)) // Simulate a writer that includes the proof in its error.
}

func TestUsersInviteOutputFailure(t *testing.T) {
	f := &fakeAccounts{output: failedOutput{}}
	_, err := f.run(t, "https://chatz.example", "invite", "private@example.org")
	require.ErrorContains(t, err, inviteID)
	require.NotContains(t, err.Error(), "one-time-proof")
}

func TestUsersInvite(t *testing.T) {
	for _, tc := range []struct {
		origin string
		args   []string
		ttl    time.Duration
	}{
		{"https://chatz.example", nil, 24 * time.Hour},
		{"https://chatz.example/", []string{"--ttl", "720h"}, 720 * time.Hour},
	} {
		f := new(fakeAccounts)
		out, err := f.run(t, tc.origin, append([]string{"invite", "Me+demo@example.org"}, tc.args...)...)
		require.NoError(t, err)
		require.Equal(t, "Me+demo@example.org", f.email)
		require.Equal(t, tc.ttl, f.ttl)
		require.Equal(t, "Invitation\t"+inviteID+"\nExpires\t2026-05-04T09:30:00Z\nhttps://chatz.example/#invite=one-time-proof\n", out)
	}
}

func TestUsersList(t *testing.T) {
	disabled := time.Now()
	f := &fakeAccounts{users: []database.User{
		{ID: userID, Email: "alice@example.org", AccessEpoch: 12345},
		{ID: "usr_Bs89aJaL0ki6Cq2p", Email: "other\n\t\x1b\u202e@example.org", DisabledAt: &disabled},
	}}
	out, err := f.run(t, "", "list")
	require.NoError(t, err)
	require.Equal(t, "ID\tEMAIL\tDISABLED\n"+userID+"\talice@example.org\tfalse\nusr_Bs89aJaL0ki6Cq2p\tother����@example.org\ttrue\n", out)
}

func TestUsersRevoke(t *testing.T) {
	for _, target := range []string{userID, inviteID} {
		f := new(fakeAccounts)
		out, err := f.run(t, "", "revoke", target)
		require.NoError(t, err)
		require.Equal(t, "Revoked\t"+target+"\n", out)
		if target == userID {
			require.Equal(t, id.ID(userID), f.user)
			require.Empty(t, f.invite)
		} else {
			require.Equal(t, id.ID(inviteID), f.invite)
			require.Empty(t, f.user)
		}
	}
}

func TestUsersRejectBadInputBeforeConnecting(t *testing.T) {
	for _, args := range [][]string{
		{"invite", "person@example.org", "--ttl", "0s"},
		{"invite", "person@example.org", "--ttl", "-1h"},
		{"invite", "person@example.org", "--ttl", "private-value"},
		{"list", "private-value"},
		{"revoke", "usr_private-value"},
		{"revoke", "msg_K9mZ3pQ7bR5xV2nL"},
	} {
		f := new(fakeAccounts)
		out, err := f.run(t, "https://chatz.example", args...)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private-value")
		require.Empty(t, out)
		require.False(t, f.opened)
	}
	f := new(fakeAccounts)
	_, err := f.run(t, "", "invite", "person@example.org")
	require.ErrorContains(t, err, "publicOrigin")
	require.False(t, f.opened)
}

func TestUsersRedactFailures(t *testing.T) {
	for _, tc := range []struct {
		f    fakeAccounts
		want string
	}{
		{fakeAccounts{openErr: errors.New("private connection details")}, "operator database"},
		{fakeAccounts{err: errors.New("private database error")}, "operation failed"},
		{fakeAccounts{err: fmt.Errorf("private context: %w", database.ErrInvalidInvite)}, "invalid invitation"},
		{fakeAccounts{err: database.ErrAccessDenied}, "access denied"},
		{fakeAccounts{err: database.ErrInviteConsumed}, "already redeemed"},
		{fakeAccounts{err: database.ErrNotFound}, "not found"},
	} {
		out, err := tc.f.run(t, "https://chatz.example", "invite", "private@example.org")
		require.ErrorContains(t, err, tc.want)
		require.NotContains(t, err.Error(), "private")
		require.NotContains(t, err.Error(), "one-time-proof")
		require.Empty(t, out)
	}
}

func TestUsersCommandRequiresDatabase(t *testing.T) {
	cmd := command()
	cmd.SetArgs([]string{"users", "list"})
	require.ErrorContains(t, cmd.Execute(), "database configuration is required")
}
