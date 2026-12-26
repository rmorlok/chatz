package database

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

func TestDeliveryConstraints(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	a, err := c.Append(ctx, owner, initialBranch(t, c, owner, "a"), userMessage("one"))
	require.NoError(t, err)
	fork, err := c.Fork(ctx, owner, a, a.HeadMessageID)
	require.NoError(t, err)
	b, err := c.Append(ctx, owner, initialBranch(t, c, owner, "b"), userMessage("two"))
	require.NoError(t, err)
	first := seedExecution(t, db, a)
	other := seedExecution(t, db, b)
	const (
		ok         = ""
		foreignKey = "23503"
		unique     = "23505"
		check      = "23514"
	)
	exec := func(want, query string, args ...any) {
		t.Helper()
		schemaExec(t, db, want, query, args...)
	}

	const command = `INSERT INTO conversation_commands (conversation_id, command_seq, command_id,
		idempotency_key, request_hash, kind, receipt, next_delivery_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, 'send', '{}', now(), now(), now())`
	one, two := id.New(id.PrefixCommand), id.New(id.PrefixCommand)
	hash := digest("send")
	exec(check, command, a.ConversationID, 2, two, "second", hash)
	exec(check, command, a.ConversationID, 1, a.ID, "first", hash)
	exec(check, command, a.ConversationID, 1, one, "first", hash[:31])
	exec(ok, command, a.ConversationID, 1, one, "first", hash)
	exec(unique, command, a.ConversationID, 2, one, "second", hash)
	exec(unique, command, a.ConversationID, 2, two, "first", hash)
	// A skipped insert must leave sequence 2 available.
	exec(ok, command+" ON CONFLICT DO NOTHING", a.ConversationID, 2, two, "first", hash)
	exec(ok, command, a.ConversationID, 2, two, "second", hash)
	exec(ok, command, b.ConversationID, 1, one, "first", hash)

	const pending = `INSERT INTO pending_inputs (conversation_id, command_seq, message_id, branch_id,
		target_turn_id, expected_head_id, client_message_id, content, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'client', 'pending', now(), now())`
	reserved := id.New(id.PrefixMessage)
	exec(foreignKey, pending, b.ConversationID, 2, reserved, b.ID, nil, nil)
	exec(foreignKey, pending, a.ConversationID, 1, reserved, b.ID, nil, nil)
	exec(foreignKey, pending, a.ConversationID, 1, reserved, fork.ID, first.TurnID, nil)
	exec(foreignKey, pending, a.ConversationID, 1, reserved, a.ID, nil, b.HeadMessageID)
	exec(ok, pending, a.ConversationID, 1, reserved, a.ID, first.TurnID, a.HeadMessageID)
	exec(unique, pending, a.ConversationID, 2, id.New(id.PrefixMessage), a.ID, nil, nil)

	const transition = `INSERT INTO transitions (conversation_id, operation_id, status, result_ids, created_at)
		VALUES ($1, 'claim:1', 'claimed', '{}', now())`
	exec(ok, transition, a.ConversationID)
	exec(unique, transition, a.ConversationID)
	exec(ok, transition, b.ConversationID)

	const event = `INSERT INTO conversation_events (conversation_id, event_seq, event_id, branch_id,
		turn_id, attempt_id, kind, payload, created_at) VALUES ($1, $2, $3, $4, $5, $6, 'delta', '{}', now())`
	prior := id.New(id.PrefixTurn)
	exec(ok, `INSERT INTO turns (id, conversation_id, branch_id, task_id, agent_version, state,
		started_at, ended_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'v1', 'complete', now(), now(), now(), now())`,
		prior, a.ConversationID, a.ID, first.TaskID)
	eventID := id.New(id.PrefixEvent)
	exec(check, event, a.ConversationID, 2, eventID, a.ID, first.TurnID, first.AttemptID)
	exec(foreignKey, event, a.ConversationID, 1, eventID, b.ID, nil, nil)
	exec(foreignKey, event, a.ConversationID, 1, eventID, fork.ID, first.TurnID, nil)
	exec(foreignKey, event, a.ConversationID, 1, eventID, a.ID, first.TurnID, other.AttemptID)
	exec(foreignKey, event, a.ConversationID, 1, eventID, a.ID, prior, first.AttemptID)
	exec(ok, event, a.ConversationID, 1, eventID, a.ID, first.TurnID, first.AttemptID)
	exec(unique, event, a.ConversationID, 2, eventID, nil, nil, nil)
	exec(ok, event, a.ConversationID, 2, id.New(id.PrefixEvent), nil, nil, nil)
	seen, err := c.MarkSeen(ctx, owner, a.ConversationID, a.ID, 2)
	require.NoError(t, err)
	require.Equal(t, int64(1), seen, "a conversation-wide event must not advance a branch")

	const batch = `INSERT INTO response_batches (conversation_id, attempt_id, ordinal, content_digest,
		first_event_seq, last_event_seq, created_at) VALUES ($1, $2, $3, $4, $5, $6, now())`
	exec(foreignKey, batch, b.ConversationID, first.AttemptID, 1, hash, 1, 1)
	exec(check, batch, a.ConversationID, first.AttemptID, 0, hash, 1, 1)
	exec(check, batch, a.ConversationID, first.AttemptID, 1, hash, 2, 1)
	exec(ok, batch, a.ConversationID, first.AttemptID, 1, hash, 1, 1)
	exec(unique, batch, a.ConversationID, first.AttemptID, 1, hash, 1, 1)
}

func TestCleanupJobSurvivesPurge(t *testing.T) {
	db := dbtest.New(t)
	conversation := id.New(id.PrefixConversation)
	schemaExec(t, db, "", `INSERT INTO conversations (id, owner_id, creation_key, creation_hash,
		last_activity_at, deleted_at, created_at, updated_at) VALUES ($1, $2, 'key', $3, now(), now(), now(), now())`,
		conversation, conversationOwner(t, db), digest("create"))
	const job = `INSERT INTO cleanup_jobs (conversation_id, phase, object_prefix, next_attempt_at,
		created_at, updated_at) VALUES ($1, 'pending', $2, now(), now(), now())`
	prefix := "conversations/" + string(conversation) + "/"
	schemaExec(t, db, "", job, conversation, prefix)
	schemaExec(t, db, "", "DELETE FROM conversations WHERE id = $1", conversation)
	schemaExec(t, db, "23505", job, conversation, prefix)
}
