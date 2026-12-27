package relay

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

// The hook runs synchronously while the first relay is waiting on Temporal.
// It lets the second relay claim work without sleeps or racing a real clock.
type relayFixture struct {
	client.Client
	t             *testing.T
	ctx           context.Context
	now           time.Time
	db            *sql.DB
	store         *database.Conversations
	owner         id.ID
	chat          database.CreatedConversation
	first, second *Relay
	onSignal      func(int64) error
}

func newRelayFixture(t *testing.T) *relayFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	f := &relayFixture{t: t, ctx: ctx, now: time.Now().UTC(), db: dbtest.New(t), owner: id.New(id.PrefixUser)}
	_, err := f.db.ExecContext(ctx, `INSERT INTO users (id, display_name, email, created_at)
		VALUES ($1, 'Owner', 'owner@example.test', now())`, f.owner)
	require.NoError(t, err)
	f.store = database.NewConversations(f.db, func() time.Time { return f.now })
	f.chat, err = f.store.Create(ctx, f.owner, "chat", "")
	require.NoError(t, err)
	logger := slog.New(slog.DiscardHandler)
	f.first = New(f.store, f, logger)
	f.second = New(f.store, f, logger)
	return f
}

func (f *relayFixture) SignalWithStartWorkflow(_ context.Context, workflowID, name string, arg any,
	options client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error) {
	f.t.Helper()
	require.Equal(f.t, "conversation/"+f.chat.ConversationID.String(), workflowID)
	require.Equal(f.t, workflowID, options.ID)
	require.Equal(f.t, TaskQueue, options.TaskQueue)
	require.Equal(f.t, enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING, options.WorkflowIDConflictPolicy)
	require.Equal(f.t, enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY, options.WorkflowIDReusePolicy)
	require.Equal(f.t, WorkflowName, workflow)
	require.Equal(f.t, []any{Input{ConversationID: f.chat.ConversationID}}, args)
	require.Equal(f.t, SignalName, name)
	require.IsType(f.t, CommandsAvailable{}, arg)
	return nil, f.onSignal(arg.(CommandsAvailable).Through)
}

func (f *relayFixture) send(key string) {
	f.t.Helper()
	_, err := f.store.SendMessage(f.ctx, f.owner, f.chat.ConversationID, key, database.SendMessageInput{
		BranchID: f.chat.BranchID, ClientMessageID: key, Text: "private prompt",
	})
	require.NoError(f.t, err)
}

func (f *relayFixture) check(r *Relay, wantWork bool) {
	f.t.Helper()
	didWork, err := r.deliver(f.ctx)
	require.NoError(f.t, err)
	require.Equal(f.t, wantWork, didWork)
}

func (f *relayFixture) checkInbox(want int) {
	f.t.Helper()
	var pending int
	require.NoError(f.t, f.db.QueryRowContext(f.ctx, `SELECT count(*) FROM conversation_commands c
		JOIN pending_inputs p USING (conversation_id, command_seq)
		JOIN conversations chat ON chat.id = c.conversation_id
		WHERE chat.applied_through = 0 AND c.applied_at IS NULL AND c.disposition = 'pending'
		AND p.content = 'private prompt' AND c.receipt->>'messageId' = p.message_id`).Scan(&pending))
	require.Equal(f.t, want, pending)
}

func TestReversedDelivery(t *testing.T) {
	f := newRelayFixture(t)
	f.send("one")
	f.send("two")
	var received []int64
	f.onSignal = func(through int64) error {
		require.Equal(t, int64(2), through)
		f.onSignal = func(newer int64) error {
			received = append(received, newer)
			return nil
		}
		f.check(f.second, false) // The lease on command 2 covers the prefix.
		f.send("three")
		f.check(f.second, true)
		received = append(received, through)
		return nil
	}
	f.check(f.first, true)
	require.Equal(t, []int64{3, 2}, received)
	f.check(f.second, false)
	f.checkInbox(3)
}

func TestRelayRecovery(t *testing.T) {
	f := newRelayFixture(t)
	f.send("one")
	var received []int64
	record := func(through int64) error {
		received = append(received, through)
		return nil
	}
	f.onSignal = func(int64) error { return errors.New("Temporal unavailable") }
	_, err := f.first.deliver(f.ctx)
	require.Error(t, err)
	f.check(f.second, false)

	// Temporal accepted the RPC, but the reply was lost.
	f.now = f.now.Add(5 * time.Minute)
	f.onSignal = func(through int64) error {
		record(through)
		return context.DeadlineExceeded
	}
	_, err = f.second.deliver(f.ctx)
	require.Error(t, err)
	f.check(f.first, false)

	// Crash after Temporal accepts the retry, before saving its success.
	f.now = f.now.Add(5 * time.Minute)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.onSignal = func(through int64) error {
		cancel()
		return record(through)
	}
	_, err = f.first.deliver(ctx)
	require.Error(t, err)
	f.check(f.second, false)
	var leased bool
	require.NoError(t, f.db.QueryRowContext(f.ctx, "SELECT lease_until IS NOT NULL FROM conversation_commands").Scan(&leased))
	require.True(t, leased)

	f.onSignal = record
	f.now = f.now.Add(5 * time.Minute)
	f.check(f.second, true) // Expired lease.
	f.check(f.first, false)
	f.now = f.now.Add(5 * time.Minute)
	f.check(f.first, true) // Acknowledged but still unapplied.
	f.checkInbox(1)
	require.Equal(t, []int64{1, 1, 1, 1}, received)

	_, err = f.db.ExecContext(f.ctx, "UPDATE conversations SET applied_through = 1")
	require.NoError(t, err)
	f.now = f.now.Add(5 * time.Minute)
	f.check(f.second, false)
}
