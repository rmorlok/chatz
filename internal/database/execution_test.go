package database

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

const insertTurn = `INSERT INTO turns (id, conversation_id, branch_id, input_head_id,
	state, started_at, created_at, updated_at) VALUES ($1, $2, $3, $4, 'running', now(), now(), now())`

func seedTurn(t *testing.T, db DB, b Branch) id.ID {
	t.Helper()
	turn := id.New(id.PrefixTurn)
	schemaExec(t, db, "", insertTurn, turn, b.ConversationID, b.ID, b.HeadMessageID)
	return turn
}

func scopeFor(owner id.ID, b Branch, turn id.ID) turnScope {
	return turnScope{OwnerID: owner, ConversationID: b.ConversationID, BranchID: b.ID, ExpectedHeadID: b.HeadMessageID, TurnID: turn}
}

func TestTurnWrites(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "chat")
	prompt := userMessage("prompt")
	prompt.TurnID = id.New(id.PrefixTurn)
	// A promoted prompt belongs to the turn whose input head it becomes.
	require.NoError(t, c.withTurn(ctx, scopeFor(owner, b, id.Nil), func(tx DB, current Conversation, branch Branch) error {
		var err error
		b, err = appendMessage(ctx, tx, current, branch, prompt, c.timestamp())
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, insertTurn, prompt.TurnID, b.ConversationID, b.ID, b.HeadMessageID)
		return err
	}))
	fork, err := c.Fork(ctx, owner, b, b.HeadMessageID)
	require.NoError(t, err)
	s := scopeFor(owner, b, prompt.TurnID)
	probe := func(target turnScope, want error) {
		t.Helper()
		err := c.withTurn(ctx, target, func(DB, Conversation, Branch) error {
			return errors.New("unexpected write")
		})
		require.ErrorIs(t, err, want)
	}
	probe(scopeFor(owner, b, id.Nil), ErrConversationConflict)
	probe(scopeFor(owner, fork, s.TurnID), ErrStaleTurn) // same head, different branch
	probe(scopeFor(owner, b, id.New(id.PrefixTurn)), ErrStaleTurn)
	probe(scopeFor(conversationOwner(t, db), b, s.TurnID), ErrConversationNotFound)
	_, err = c.Append(ctx, owner, b, userMessage("bypass"))
	require.ErrorIs(t, err, ErrConversationConflict)

	// No provider request or preview rows are needed to save an answer.
	answer := NewMessage{ID: id.New(id.PrefixMessage), TurnID: s.TurnID, Role: "assistant", Content: "answer", Disposition: "complete"}
	require.NoError(t, c.withTurn(ctx, s, func(tx DB, current Conversation, branch Branch) error {
		_, err := appendMessage(ctx, tx, current, branch, answer, c.timestamp())
		return err
	}))
	probe(s, ErrConversationConflict) // a late completion cannot append to the old head
	snapshot, err := c.Snapshot(ctx, owner, b.ConversationID, b.ID)
	require.NoError(t, err)
	require.Len(t, snapshot.Messages, 2)
	require.Equal(t, prompt, snapshot.Messages[0].NewMessage)
	require.Equal(t, answer, snapshot.Messages[1].NewMessage)
	s.ExpectedHeadID = answer.ID
	schemaExec(t, db, "", "UPDATE conversations SET execution_epoch = 1 WHERE id = $1", b.ConversationID)
	probe(s, ErrStaleTurn)
	s.ExecutionEpoch++
	schemaExec(t, db, "", "UPDATE users SET access_epoch = 1 WHERE id = $1", owner)
	probe(s, ErrAccessDenied)
	s.OwnerAccessEpoch++
	schemaExec(t, db, "", "UPDATE turns SET state = 'stopping' WHERE id = $1", s.TurnID)
	probe(s, ErrStaleTurn)
}

func TestTurnLocksAreConversationLocal(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	a := initialBranch(t, c, owner, "a")
	b := initialBranch(t, c, owner, "b")
	first := scopeFor(owner, a, seedTurn(t, db, a))
	second := scopeFor(owner, b, seedTurn(t, db, b))
	require.NoError(t, c.withTurn(ctx, first, func(DB, Conversation, Branch) error {
		// Revocation and another writer to this turn must wait.
		schemaExec(t, db, "55P03", "SELECT id FROM users WHERE id = $1 FOR UPDATE NOWAIT", owner)
		schemaExec(t, db, "55P03", "SELECT id FROM turns WHERE id = $1 FOR UPDATE NOWAIT", first.TurnID)
		return c.withTurn(ctx, second, func(tx DB, _ Conversation, _ Branch) error {
			_, err := tx.ExecContext(ctx, "UPDATE turns SET state = 'complete', ended_at = now() WHERE id = $1", second.TurnID)
			return err
		})
	}))
}

func TestClosedTurn(t *testing.T) {
	for _, tc := range []struct {
		name, closeSQL string
		want           error
	}{
		{"archive", "UPDATE conversations SET archived_at = now()", ErrArchived},
		{"delete", "UPDATE conversations SET deleted_at = now()", ErrConversationNotFound},
		{"revoke", "UPDATE users SET disabled_at = now()", ErrAccessDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := dbtest.New(t)
			c := NewConversations(db, time.Now)
			owner := conversationOwner(t, db)
			b, err := c.Append(ctx, owner, initialBranch(t, c, owner, "chat"), userMessage("prompt"))
			require.NoError(t, err)
			fork, err := c.Fork(ctx, owner, b, b.HeadMessageID)
			require.NoError(t, err)
			turn := seedTurn(t, db, b)
			stop := func(branch, turn id.ID) error {
				return c.stopClosedTurn(ctx, owner, b.ConversationID, branch, turn)
			}
			require.ErrorIs(t, stop(b.ID, turn), ErrConversationConflict)
			schemaExec(t, db, "", tc.closeSQL)
			for _, target := range []id.ID{id.Nil, turn} {
				err := c.withTurn(ctx, scopeFor(owner, b, target), func(DB, Conversation, Branch) error {
					return errors.New("unexpected work after access closed")
				})
				require.ErrorIs(t, err, tc.want)
			}
			require.ErrorIs(t, stop(fork.ID, turn), ErrStaleTurn)
			require.ErrorIs(t, stop(b.ID, id.New(id.PrefixTurn)), ErrStaleTurn)
			require.NoError(t, stop(b.ID, turn))
			var state string
			require.NoError(t, db.QueryRowContext(ctx, "SELECT state FROM turns WHERE id = $1", turn).Scan(&state))
			require.Equal(t, "stopping", state)

			queue := func() error {
				return Transaction(ctx, db, nil, func(tx DB) error {
					return c.enqueueCleanup(ctx, tx, owner, b.ConversationID)
				})
			}
			if tc.name != "delete" {
				require.ErrorIs(t, queue(), ErrConversationConflict)
				return
			}
			require.NoError(t, queue())
			schemaExec(t, db, "", "UPDATE cleanup_jobs SET phase = 'purging'")
			require.NoError(t, queue())
			var phase, prefix string
			require.NoError(t, db.QueryRowContext(ctx, "SELECT phase, object_prefix FROM cleanup_jobs").Scan(&phase, &prefix))
			require.Equal(t, "purging", phase)
			require.Equal(t, "conversations/"+b.ConversationID.String()+"/", prefix)
		})
	}
}
