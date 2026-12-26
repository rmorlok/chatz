package database

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

// Exercise the constraints directly, bypassing the repository's owner and head checks.
func schemaExec(t *testing.T, db DB, want, query string, args ...any) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), query, args...)
	if want == "" {
		require.NoError(t, err)
		return
	}
	var pg *pgconn.PgError
	require.ErrorAs(t, err, &pg, "query %s", query)
	require.Equal(t, want, pg.Code, "%s", pg.Message)
}

func TestConversationConstraints(t *testing.T) {
	db := dbtest.New(t)
	const (
		ok         = ""
		foreignKey = "23503"
		unique     = "23505"
		check      = "23514"
	)
	exec := func(want string, query string, args ...any) {
		t.Helper()
		schemaExec(t, db, want, query, args...)
	}

	const message = `INSERT INTO messages (id, conversation_id, origin_branch_id, parent_id,
		role, content, disposition, client_message_id, source_response_id, created_at)
		VALUES ($1, $2, $3, $4, $5, 'text', 'complete', $6, $7, now())`
	type scope struct{ owner, conversation, branch, prompt id.ID }
	response := id.New(id.PrefixResponse)
	setup := func() scope {
		t.Helper()
		s := scope{id.New(id.PrefixUser), id.New(id.PrefixConversation), id.New(id.PrefixBranch), id.New(id.PrefixMessage)}
		exec(ok, `INSERT INTO users (id, display_name, email, created_at)
			VALUES ($1, 'Alice', 'alice@example.org', now())`, s.owner)
		exec(ok, `INSERT INTO conversations (id, owner_id, creation_key, creation_hash,
			title, title_source, last_activity_at, created_at, updated_at)
			VALUES ($1, $2, 'key', $3, '', 'initial', now(), now(), now())`, s.conversation, s.owner, digest("create"))
		exec(ok, `INSERT INTO branches (id, conversation_id, created_at, updated_at)
			VALUES ($1, $2, now(), now())`, s.branch, s.conversation)
		exec(ok, message, s.prompt, s.conversation, s.branch, nil, "user", "client", nil)
		exec(ok, message, id.New(id.PrefixMessage), s.conversation, s.branch, s.prompt, "assistant", nil, response)
		return s
	}
	// Non-null correlation IDs may repeat in another conversation, and nulls may repeat anywhere.
	a, b := setup(), setup()
	next := id.New(id.PrefixMessage)
	exec(unique, message, next, a.conversation, a.branch, a.prompt, "user", "client", nil)
	exec(unique, message, next, a.conversation, a.branch, a.prompt, "assistant", nil, response)
	exec(foreignKey, message, next, a.conversation, b.branch, a.prompt, "user", "second", nil)
	exec(foreignKey, message, next, a.conversation, a.branch, b.prompt, "user", "second", nil)
	exec(check, message, next, a.conversation, a.branch, next, "user", "second", nil)
	// A self-referencing FK alone accepts a cycle within a multi-row INSERT.
	exec(foreignKey, `INSERT INTO messages (id, conversation_id, origin_branch_id, parent_id,
		role, content, disposition, created_at) VALUES
		($1, $3, $4, $2, 'user', 'one', 'complete', now()),
		($2, $3, $4, $1, 'user', 'two', 'complete', now())`,
		next, id.New(id.PrefixMessage), a.conversation, a.branch)
	exec(ok, message, next, a.conversation, a.branch, a.prompt, "user", "second", nil)
	exec(check, "UPDATE messages SET parent_id = $1 WHERE id = $2", next, a.prompt)
	exec(check, "UPDATE messages SET content = 'rewrite' WHERE id = $1", a.prompt)
	exec(ok, message, id.New(id.PrefixMessage), a.conversation, a.branch, next, "assistant", nil, id.New(id.PrefixResponse))

	exec(foreignKey, `UPDATE branches SET head_message_id = $1 WHERE id = $2`, b.prompt, a.branch)
	const fork = `INSERT INTO branches (id, conversation_id, forked_from_id,
		fork_point_message_id, head_message_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, now(), now())`
	branch := id.New(id.PrefixBranch)
	exec(unique, fork, branch, a.conversation, nil, nil, nil)
	exec(foreignKey, fork, branch, a.conversation, b.branch, a.prompt, a.prompt)
	exec(foreignKey, fork, branch, a.conversation, a.branch, b.prompt, a.prompt)
	exec(check, fork, branch, a.conversation, branch, a.prompt, a.prompt)
	exec(check, fork, branch, a.conversation, a.branch, nil, a.prompt)

	for _, query := range []string{
		`INSERT INTO conversation_views (user_id, conversation_id, last_branch_id, created_at, updated_at)
			VALUES ($1, $2, $3, now(), now())`,
		`INSERT INTO branch_views (user_id, conversation_id, branch_id, seen_through, created_at, updated_at)
			VALUES ($1, $2, $3, 0, now(), now())`,
	} {
		exec(foreignKey, query, b.owner, a.conversation, a.branch)
		exec(foreignKey, query, a.owner, a.conversation, b.branch)
	}
	exec(check, `UPDATE conversations SET applied_through = command_seq + 1`)
	exec(check, `UPDATE conversations SET event_seq = -1`)
	exec(check, `UPDATE branches SET revision = -1`)
	exec(check, `UPDATE branches SET last_event_seq = -1`)
}
