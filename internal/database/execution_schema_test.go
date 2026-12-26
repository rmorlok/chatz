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
	require.Equal(t, id.Nil, snapshot.Messages[0].TurnID)
}

func TestTurnConstraints(t *testing.T) {
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b, err := c.Append(t.Context(), owner, initialBranch(t, c, owner, "one"), userMessage("start"))
	require.NoError(t, err)
	fork, err := c.Fork(t.Context(), owner, b, b.HeadMessageID)
	require.NoError(t, err)
	other := initialBranch(t, c, owner, "two")
	turn := seedTurn(t, db, b)
	next := id.New(id.PrefixTurn)
	schemaExec(t, db, "23503", insertTurn, next, other.ConversationID, b.ID, nil)
	schemaExec(t, db, "23503", insertTurn, next, other.ConversationID, other.ID, b.HeadMessageID)
	const answer = `INSERT INTO messages (id, conversation_id, origin_branch_id, turn_id,
		role, content, disposition, created_at) VALUES ($1, $2, $3, $4, 'assistant', 'answer', 'complete', now())`
	schemaExec(t, db, "23503", answer, id.New(id.PrefixMessage), b.ConversationID, fork.ID, turn)
	schemaExec(t, db, "23503", answer, id.New(id.PrefixMessage), other.ConversationID, other.ID, turn)

	// A stopping turn retains the conversation slot across all branches.
	schemaExec(t, db, "23505", insertTurn, next, b.ConversationID, fork.ID, fork.HeadMessageID)
	schemaExec(t, db, "", "UPDATE turns SET state = 'stopping' WHERE id = $1", turn)
	schemaExec(t, db, "23505", insertTurn, next, b.ConversationID, fork.ID, fork.HeadMessageID)
	schemaExec(t, db, "", "UPDATE turns SET state = 'cancelled' WHERE id = $1", turn)
	schemaExec(t, db, "", insertTurn, next, b.ConversationID, fork.ID, fork.HeadMessageID)
}
