package database

import (
	"database/sql"
	"testing"
	"time"

	"github.com/peterldowns/pgtestdb"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/database/migrations"
	"github.com/rmorlok/chatz/internal/id"
)

func runtimeDB(t *testing.T) *sql.DB {
	t.Helper()
	ctx := t.Context()
	// Exercise row locks, upserts and RETURNING with the real runtime grants.
	// A cached template could predate role provisioning, so migrate a fresh clone.
	dbtest.ProvisionRoles(t)
	cfg := dbtest.Admin(t)
	cfg.Database = pgtestdb.Custom(t, cfg, pgtestdb.NoopMigrator{}).Database
	admin, err := cfg.Connect()
	require.NoError(t, err)
	defer admin.Close()
	require.NoError(t, migrations.Apply(ctx, admin, migrations.Files))
	cfg.Options += "&role=chatz"
	db, err := cfg.Connect()
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	var role string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT current_user").Scan(&role))
	require.Equal(t, "chatz", role)
	return db
}

func TestForkPreservesHistory(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	owner := conversationOwner(t, db)
	c := NewConversations(db, time.Now)
	root := initialBranch(t, c, owner, "chat")
	conversation := root.ConversationID
	prompt := userMessage("Please review")
	clientID := "client-1"
	prompt.ClientMessageID = &clientID
	first, err := c.Append(ctx, owner, root, prompt)
	require.NoError(t, err)
	failed := NewMessage{ID: id.New(id.PrefixMessage), Role: "assistant", Content: "Partial", Disposition: "failed",
		SourceResponseID: id.New(id.PrefixResponse)}
	source, err := c.Append(ctx, owner, first, failed)
	require.NoError(t, err)
	before, err := c.Snapshot(ctx, owner, conversation, id.Nil)
	require.NoError(t, err)
	require.Len(t, before.Messages, 2)
	require.Equal(t, prompt, before.Messages[0].NewMessage)
	require.Equal(t, failed, before.Messages[1].NewMessage)
	require.Equal(t, prompt.ID, before.Messages[1].ParentID)
	require.Equal(t, "Please review", before.Conversation.Title)

	_, err = c.Fork(ctx, owner, first, prompt.ID)
	require.ErrorIs(t, err, ErrConversationConflict)
	stale := source
	stale.Revision--
	_, err = c.Append(ctx, owner, stale, userMessage("stale revision"))
	require.ErrorIs(t, err, ErrConversationConflict)
	stale = source
	stale.HeadMessageID = prompt.ID
	_, err = c.Append(ctx, owner, stale, userMessage("stale head"))
	require.ErrorIs(t, err, ErrConversationConflict)

	fork, err := c.Fork(ctx, owner, source, prompt.ID)
	require.NoError(t, err)
	require.Equal(t, source.ID, fork.ForkedFromID)
	require.Equal(t, prompt.ID, fork.ForkPointMessageID)
	require.Equal(t, prompt.ID, fork.HeadMessageID)
	require.Zero(t, fork.Revision)
	answer := NewMessage{ID: id.New(id.PrefixMessage), Role: "assistant", Content: "Replacement", Disposition: "complete",
		SourceResponseID: failed.SourceResponseID}
	_, err = c.Append(ctx, owner, fork, answer)
	require.ErrorIs(t, err, ErrConversationConflict)
	answer.SourceResponseID = id.New(id.PrefixResponse)
	fork, err = c.Append(ctx, owner, fork, answer)
	require.NoError(t, err)
	_, err = c.Fork(ctx, owner, fork, failed.ID)
	require.ErrorIs(t, err, ErrConversationConflict, "a sibling message is not an ancestor")
	inherited, err := c.Fork(ctx, owner, fork, prompt.ID)
	require.NoError(t, err, "an inherited message is an ancestor")
	require.NoError(t, c.SelectBranch(ctx, owner, conversation, fork.ID))
	original, err := c.Snapshot(ctx, owner, conversation, source.ID)
	require.NoError(t, err)
	require.Equal(t, before.Branch, original.Branch)
	require.ElementsMatch(t, []Branch{source, fork, inherited}, original.Branches)
	require.Equal(t, before.Messages, original.Messages)

	replayed, err := c.Create(ctx, owner, "chat", "")
	require.NoError(t, err)
	require.Equal(t, source.ID, replayed.BranchID)
	selected, err := c.Snapshot(ctx, owner, conversation, id.Nil)
	require.NoError(t, err)
	require.Equal(t, fork, selected.Branch)
	require.Equal(t, original.Branches, selected.Branches)
	require.Len(t, selected.Messages, 2)
	require.Equal(t, before.Messages[0], selected.Messages[0])
	require.Equal(t, answer, selected.Messages[1].NewMessage)
	require.Equal(t, fork.ID, selected.Messages[1].OriginBranchID)
	require.Equal(t, prompt.ID, selected.Messages[1].ParentID)
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM messages").Scan(&count))
	require.Equal(t, 3, count, "fork shares its prefix")
	_, err = db.ExecContext(ctx, "UPDATE messages SET content = 'rewrite'")
	require.ErrorContains(t, err, "permission denied")
	_, err = db.ExecContext(ctx, "DELETE FROM messages")
	require.ErrorContains(t, err, "permission denied")
}

func TestBranchReadMarkers(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	owner := conversationOwner(t, db)
	now := time.Now()
	c := NewConversations(db, func() time.Time { return now })
	source, err := c.Append(ctx, owner, initialBranch(t, c, owner, "chat"), userMessage("prompt"))
	require.NoError(t, err)
	fork, err := c.Fork(ctx, owner, source, source.HeadMessageID)
	require.NoError(t, err)
	// Before the first saved change is marked, even a large acknowledgement
	// must stay at zero. Then simulate changes on the two branches.
	seen, err := c.MarkSeen(ctx, owner, source.ConversationID, source.ID, 999)
	require.NoError(t, err)
	require.Zero(t, seen)
	_, err = db.ExecContext(ctx, `UPDATE conversations SET event_seq = 12`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE branches SET last_event_seq = CASE WHEN id = $1 THEN 7 ELSE 12 END`, source.ID)
	require.NoError(t, err)
	for _, step := range []struct{ through, want int64 }{{4, 4}, {2, 4}, {999, 7}, {6, 7}} {
		seen, err := c.MarkSeen(ctx, owner, source.ConversationID, source.ID, step.through)
		require.NoError(t, err)
		require.Equal(t, step.want, seen)
	}
	selected, err := c.Snapshot(ctx, owner, source.ConversationID, id.Nil)
	require.NoError(t, err)
	require.Equal(t, int64(7), selected.Branch.SeenThrough)
	require.Equal(t, int64(12), selected.Conversation.EventSeq)
	other, err := c.Snapshot(ctx, owner, fork.ConversationID, fork.ID)
	require.NoError(t, err)
	require.Zero(t, other.Branch.SeenThrough)
	require.Equal(t, int64(12), other.Branch.LastEventSeq)
	require.Equal(t, int64(7), selected.Branch.LastEventSeq)
	require.ElementsMatch(t, []Branch{selected.Branch, other.Branch}, selected.Branches)
	require.Less(t, selected.Branches[0].ID.String(), selected.Branches[1].ID.String())
}
