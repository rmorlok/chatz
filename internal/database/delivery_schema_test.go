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
	turn := seedTurn(t, db, a)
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
	exec(check, command, a.ConversationID, 0, two, "second", hash)
	exec(check, command, a.ConversationID, 1, a.ID, "first", hash)
	exec(check, command, a.ConversationID, 1, one, "first", hash[:31])
	exec(ok, command, a.ConversationID, 1, one, "first", hash)
	exec(unique, command, a.ConversationID, 2, one, "second", hash)
	exec(unique, command, a.ConversationID, 2, two, "first", hash)
	exec(ok, command, a.ConversationID, 2, two, "second", hash)
	exec(ok, command, b.ConversationID, 1, one, "first", hash)

	const pending = `INSERT INTO pending_inputs (conversation_id, command_seq, message_id, branch_id,
		target_turn_id, expected_head_id, client_message_id, content, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'client', 'pending', now(), now())`
	reserved := id.New(id.PrefixMessage)
	exec(foreignKey, pending, b.ConversationID, 2, reserved, b.ID, nil, nil)
	exec(foreignKey, pending, a.ConversationID, 1, reserved, b.ID, nil, nil)
	exec(foreignKey, pending, a.ConversationID, 1, reserved, fork.ID, turn, nil)
	exec(foreignKey, pending, a.ConversationID, 1, reserved, a.ID, nil, b.HeadMessageID)
	exec(ok, pending, a.ConversationID, 1, reserved, a.ID, turn, a.HeadMessageID)
	exec(unique, pending, a.ConversationID, 2, id.New(id.PrefixMessage), a.ID, nil, nil)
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
