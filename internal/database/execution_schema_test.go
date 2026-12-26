package database

import (
	"testing"
	"testing/fstest"
	"time"

	"github.com/peterldowns/pgtestdb"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/database/migrations"
	"github.com/rmorlok/chatz/internal/id"
)

func TestUpgradeResponseReferences(t *testing.T) {
	ctx := t.Context()
	db := pgtestdb.New(t, dbtest.Admin(t), pgtestdb.NoopMigrator{})
	v3 := fstest.MapFS{}
	for _, file := range []string{"000001_resource_id", "000002_accounts", "000003_conversations"} {
		name := "postgres/" + file + ".up.sql"
		data, err := migrations.Files.ReadFile(name)
		require.NoError(t, err)
		v3[name] = &fstest.MapFile{Data: data}
	}
	require.NoError(t, migrations.Apply(ctx, db, v3))
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "legacy")
	const legacy = `INSERT INTO messages (id, conversation_id, origin_branch_id, role, content,
		disposition, source_response_id, created_at) VALUES ($1, $2, $3, 'assistant', 'old', 'complete', $4, now())`
	message, response := id.New(id.PrefixMessage), id.New(id.PrefixResponse)
	schemaExec(t, db, "", legacy, message, b.ConversationID, b.ID, response)
	schemaExec(t, db, "", "UPDATE branches SET head_message_id = $1 WHERE id = $2", message, b.ID)
	require.NoError(t, migrations.Apply(ctx, db, migrations.Files))
	snapshot, err := c.Snapshot(ctx, owner, b.ConversationID, b.ID)
	require.NoError(t, err)
	require.Len(t, snapshot.Messages, 1)
	require.Equal(t, response, snapshot.Messages[0].SourceResponseID)
	schemaExec(t, db, "23514", legacy, id.New(id.PrefixMessage), b.ConversationID, b.ID, id.New(id.PrefixResponse))
}

func TestExecutionConstraints(t *testing.T) {
	db := dbtest.New(t)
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
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	branch, err := c.Append(t.Context(), owner, initialBranch(t, c, owner, "one"), userMessage("start"))
	require.NoError(t, err)
	fork, err := c.Fork(t.Context(), owner, branch, branch.HeadMessageID)
	require.NoError(t, err)
	other := initialBranch(t, c, owner, "two")
	a, b := seedExecution(t, db, branch), seedExecution(t, db, other)
	conversation := branch.ConversationID

	// Execution links are scoped to a conversation and, where applicable,
	// to their parent within that conversation.
	exec(foreignKey, "UPDATE tasks SET source_task_id = $1 WHERE id = $2", b.TaskID, a.TaskID)
	exec(foreignKey, "UPDATE tasks SET branch_id = $1 WHERE id = $2", other.ID, a.TaskID)
	exec(foreignKey, "UPDATE conversations SET active_turn_id = $1 WHERE id = $2", b.TurnID, conversation)
	exec(foreignKey, "UPDATE turns SET branch_id = $1 WHERE id = $2", fork.ID, a.TurnID)
	exec(foreignKey, "UPDATE turns SET current_head_id = $1 WHERE id = $2", branch.HeadMessageID, b.TurnID)
	exec(foreignKey, "UPDATE steps SET input_head_id = $1 WHERE id = $2", branch.HeadMessageID, b.StepID)

	// A stopping turn retains the slot. A closed turn releases it.
	const turn = `INSERT INTO turns (id, conversation_id, branch_id, task_id, agent_version,
		state, started_at, created_at, updated_at) VALUES ($1, $2, $3, $4, 'v1', $5, now(), now(), now())`
	nextTurn := id.New(id.PrefixTurn)
	exec(unique, turn, nextTurn, conversation, branch.ID, a.TaskID, "stopping")
	exec(ok, "UPDATE turns SET state = 'stopping' WHERE id = $1", a.TurnID)
	exec(unique, turn, nextTurn, conversation, branch.ID, a.TaskID, "running")
	exec(ok, "UPDATE turns SET state = 'cancelled' WHERE id = $1", a.TurnID)
	exec(ok, turn, nextTurn, conversation, branch.ID, a.TaskID, "running")

	const step = `INSERT INTO steps (id, conversation_id, turn_id, ordinal, kind, status, created_at, updated_at)
		VALUES ($1, $2, $3, 1, 'model', 'running', now(), now())`
	nextStep := id.New(id.PrefixStep)
	exec(unique, step, nextStep, conversation, a.TurnID)
	exec(foreignKey, step, nextStep, other.ConversationID, nextTurn)
	exec(ok, step, nextStep, conversation, nextTurn)
	exec(foreignKey, "UPDATE turns SET active_step_id = $1 WHERE id = $2", nextStep, a.TurnID)
	exec(foreignKey, "UPDATE steps SET active_attempt_id = $1 WHERE id = $2", a.AttemptID, nextStep)

	// Only a new ordinal can succeed after the live attempt is fenced.
	const attempt = `INSERT INTO attempts (id, conversation_id, turn_id, step_id, ordinal, status,
		execution_epoch, owner_access_epoch, started_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 0, 0, now(), now(), now())`
	nextAttempt := id.New(id.PrefixAttempt)
	exec(foreignKey, attempt, nextAttempt, conversation, nextTurn, a.StepID, 2, "failed")
	exec(unique, attempt, nextAttempt, conversation, a.TurnID, a.StepID, 2, "streaming")
	exec(ok, "UPDATE attempts SET status = 'streaming' WHERE id = $1", a.AttemptID)
	exec(unique, attempt, nextAttempt, conversation, a.TurnID, a.StepID, 2, "claimed")
	exec(ok, "UPDATE attempts SET status = 'failed' WHERE id = $1", a.AttemptID)
	exec(unique, attempt, nextAttempt, conversation, a.TurnID, a.StepID, 1, "claimed")
	exec(ok, attempt, nextAttempt, conversation, a.TurnID, a.StepID, 2, "claimed")

	const response = `INSERT INTO responses (id, conversation_id, turn_id, attempt_id, message_id,
		status, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 'streaming', now(), now())`
	rsp, msg := id.New(id.PrefixResponse), id.New(id.PrefixMessage)
	exec(foreignKey, response, rsp, conversation, nextTurn, nextAttempt, msg)
	exec(foreignKey, response, rsp, other.ConversationID, a.TurnID, nextAttempt, msg)
	exec(check, response, rsp, conversation, a.TurnID, nextAttempt, rsp)
	exec(ok, response, rsp, conversation, a.TurnID, nextAttempt, msg)
	exec(unique, response, id.New(id.PrefixResponse), conversation, a.TurnID, nextAttempt, id.New(id.PrefixMessage))

	// Neither a sibling branch nor another turn may seal the reservation.
	const seal = `INSERT INTO messages (id, conversation_id, origin_branch_id, turn_id,
		source_response_id, role, content, disposition, created_at)
		VALUES ($1, $2, $3, $4, $5, 'assistant', 'answer', 'complete', now())`
	exec(foreignKey, seal, msg, conversation, fork.ID, a.TurnID, rsp)
	exec(foreignKey, seal, msg, conversation, branch.ID, nextTurn, rsp)
	exec(foreignKey, seal, msg, other.ConversationID, other.ID, b.TurnID, rsp)
	exec(foreignKey, seal, id.New(id.PrefixMessage), conversation, branch.ID, a.TurnID, rsp)
	exec(check, seal, msg, conversation, branch.ID, nil, rsp)
	exec(ok, seal, msg, conversation, branch.ID, a.TurnID, rsp)
	exec(unique, seal, id.New(id.PrefixMessage), conversation, branch.ID, a.TurnID, rsp)
}
