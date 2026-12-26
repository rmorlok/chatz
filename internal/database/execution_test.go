package database

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

func seedExecution(t *testing.T, db DB, b Branch) executionClaim {
	t.Helper()
	claim := executionClaim{
		TaskID: id.New(id.PrefixTask), TurnID: id.New(id.PrefixTurn),
		StepID: id.New(id.PrefixStep), AttemptID: id.New(id.PrefixAttempt),
	}
	schemaExec(t, db, "", `INSERT INTO tasks (id, conversation_id, branch_id, origin, agent_name,
		agent_version, state, priority, ready_seq, created_at, updated_at)
		VALUES ($1, $2, $3, 'interactive', 'agent', 'v1', 'running', 0, 1, now(), now())`,
		claim.TaskID, b.ConversationID, b.ID)
	schemaExec(t, db, "", `INSERT INTO turns (id, conversation_id, branch_id, task_id, input_head_id,
		current_head_id, agent_version, state, started_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $5, 'v1', 'running', now(), now(), now())`,
		claim.TurnID, b.ConversationID, b.ID, claim.TaskID, b.HeadMessageID)
	schemaExec(t, db, "", `INSERT INTO steps (id, conversation_id, turn_id, ordinal, kind,
		input_head_id, status, created_at, updated_at)
		VALUES ($1, $2, $3, 1, 'model', $4, 'running', now(), now())`,
		claim.StepID, b.ConversationID, claim.TurnID, b.HeadMessageID)
	schemaExec(t, db, "", insertAttempt, claim.AttemptID, b.ConversationID, claim.TurnID, claim.StepID, 1)
	schemaExec(t, db, "", "UPDATE steps SET active_attempt_id = $2 WHERE id = $1", claim.StepID, claim.AttemptID)
	schemaExec(t, db, "", "UPDATE turns SET active_step_id = $2 WHERE id = $1", claim.TurnID, claim.StepID)
	schemaExec(t, db, "", "UPDATE conversations SET active_turn_id = $2 WHERE id = $1", b.ConversationID, claim.TurnID)
	return claim
}

const insertAttempt = `INSERT INTO attempts (id, conversation_id, turn_id, step_id, ordinal,
	execution_epoch, owner_access_epoch, status, started_at, created_at, updated_at)
	SELECT $1, c.id, $3, $4, $5, c.execution_epoch, u.access_epoch, 'claimed', now(), now(), now()
	FROM conversations c JOIN users u ON c.owner_id = u.id WHERE c.id = $2`

func scopeFor(owner id.ID, b Branch) executionScope {
	return executionScope{OwnerID: owner, ConversationID: b.ConversationID, BranchID: b.ID, ExpectedHeadID: b.HeadMessageID}
}

func TestExecutionOwnership(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b, err := c.Append(ctx, owner, initialBranch(t, c, owner, "chat"), userMessage("prompt"))
	require.NoError(t, err)
	fork, err := c.Fork(ctx, owner, b, b.HeadMessageID)
	require.NoError(t, err)
	s := scopeFor(owner, b)
	var claim executionClaim
	require.NoError(t, c.withExecution(ctx, s, nil, func(tx DB, _ Conversation, current Branch) error {
		claim = seedExecution(t, tx, current)
		return nil
	}))
	probe := func(s executionScope, claim *executionClaim, want error) {
		t.Helper()
		called := false
		err := c.withExecution(ctx, s, claim, func(DB, Conversation, Branch) error {
			called = true
			return nil
		})
		require.ErrorIs(t, err, want)
		require.Equal(t, want == nil, called)
	}
	probe(s, &claim, nil)
	probe(s, nil, ErrStaleExecution)
	probe(scopeFor(owner, fork), &claim, ErrStaleExecution) // identical head, different branch
	bad := s
	bad.ExpectedHeadID = id.Nil
	probe(bad, &claim, ErrConversationConflict)
	bad = s
	bad.OwnerID = conversationOwner(t, db)
	probe(bad, &claim, ErrConversationNotFound)
	bad = s
	bad.BranchID = initialBranch(t, c, owner, "other").ID
	probe(bad, &claim, ErrConversationNotFound)
	for _, change := range []func(*executionClaim){
		func(p *executionClaim) { p.TaskID = id.New(id.PrefixTask) },
		func(p *executionClaim) { p.TurnID = id.New(id.PrefixTurn) },
		func(p *executionClaim) { p.StepID = id.New(id.PrefixStep) },
		func(p *executionClaim) { p.AttemptID = id.New(id.PrefixAttempt) },
	} {
		wrong := claim
		change(&wrong)
		probe(s, &wrong, ErrStaleExecution)
	}

	// The original attempt stays fenced even if a worker refreshes both
	// epochs. Only a newly claimed attempt may write after restoration.
	schemaExec(t, db, "", "UPDATE conversations SET execution_epoch = 1 WHERE id = $1", b.ConversationID)
	probe(s, &claim, ErrStaleExecution)
	s.ExecutionEpoch++
	probe(s, &claim, ErrStaleExecution)
	schemaExec(t, db, "", "UPDATE attempts SET status = 'failed' WHERE id = $1", claim.AttemptID)
	next := claim
	next.AttemptID = id.New(id.PrefixAttempt)
	schemaExec(t, db, "", insertAttempt, next.AttemptID, b.ConversationID, next.TurnID, next.StepID, 2)
	probe(s, &next, ErrStaleExecution)
	schemaExec(t, db, "", "UPDATE steps SET active_attempt_id = $2 WHERE id = $1", next.StepID, next.AttemptID)
	probe(s, &next, nil)
	probe(s, &claim, ErrStaleExecution)
	schemaExec(t, db, "", "UPDATE attempts SET status = 'streaming' WHERE id = $1", next.AttemptID)
	probe(s, &next, nil)
	schemaExec(t, db, "", "UPDATE turns SET state = 'stopping' WHERE id = $1", next.TurnID)
	probe(s, &next, ErrStaleExecution)

	// Change only the access epoch on a separate, otherwise live claim.
	fresh := initialBranch(t, c, owner, "fresh")
	live := seedExecution(t, db, fresh)
	s = scopeFor(owner, fresh)
	schemaExec(t, db, "", "UPDATE users SET access_epoch = 1 WHERE id = $1", owner)
	probe(s, &live, ErrAccessDenied)
	s.OwnerAccessEpoch++
	probe(s, &live, ErrStaleExecution)
}

func TestCompetingAttempts(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "chat")
	claim := seedExecution(t, db, b)
	schemaExec(t, db, "", "UPDATE attempts SET status = 'failed' WHERE id = $1", claim.AttemptID)
	schemaExec(t, db, "", "UPDATE steps SET active_attempt_id = NULL WHERE id = $1", claim.StepID)

	// Use distinct ordinals so only the live-attempt index can prevent
	// both transactions from taking ownership.
	start, results := make(chan struct{}), make(chan error, 2)
	for _, ordinal := range []int{2, 3} {
		go func() {
			attempt := id.New(id.PrefixAttempt)
			<-start
			results <- Transaction(ctx, db, nil, func(tx DB) error {
				_, err := tx.ExecContext(ctx, insertAttempt, attempt, b.ConversationID, claim.TurnID, claim.StepID, ordinal)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, "UPDATE steps SET active_attempt_id = $2 WHERE id = $1", claim.StepID, attempt)
				return err
			})
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	var pg *pgconn.PgError
	require.ErrorAs(t, second, &pg)
	require.Equal(t, "one_live_attempt", pg.ConstraintName)
}

func TestExecutionLocksAreConversationLocal(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	a := initialBranch(t, c, owner, "a")
	b := initialBranch(t, c, owner, "b")
	claim := seedExecution(t, db, a)
	other := seedExecution(t, db, b)
	// A second connection can write B while A is locked. Verify lock
	// coverage on A and the shared owner without relying on timing.
	require.NoError(t, c.withExecution(ctx, scopeFor(owner, a), &claim, func(tx DB, _ Conversation, _ Branch) error {
		for _, target := range []struct {
			table string
			key   id.ID
		}{
			{"users", owner}, {"conversations", a.ConversationID}, {"branches", a.ID},
			{"tasks", claim.TaskID}, {"turns", claim.TurnID}, {"steps", claim.StepID}, {"attempts", claim.AttemptID},
		} {
			schemaExec(t, db, "55P03", "SELECT id FROM "+target.table+" WHERE id = $1 FOR UPDATE NOWAIT", target.key)
		}
		return c.withExecution(ctx, scopeFor(owner, b), &other, func(tx DB, _ Conversation, _ Branch) error {
			_, err := tx.ExecContext(ctx, "UPDATE attempts SET status = 'streaming' WHERE id = $1", other.AttemptID)
			return err
		})
	}))
}

func TestClosedExecution(t *testing.T) {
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
			claim := seedExecution(t, db, b)
			stop := func(branch, turn id.ID) error {
				return c.stopClosedTurn(ctx, owner, b.ConversationID, branch, turn)
			}
			require.ErrorIs(t, stop(b.ID, claim.TurnID), ErrConversationConflict)
			schemaExec(t, db, "", tc.closeSQL)
			for _, target := range []*executionClaim{nil, &claim} {
				err := c.withExecution(ctx, scopeFor(owner, b), target, func(DB, Conversation, Branch) error {
					return errors.New("unexpected work after access closed")
				})
				require.ErrorIs(t, err, tc.want)
			}
			require.ErrorIs(t, stop(fork.ID, claim.TurnID), ErrStaleExecution)
			require.ErrorIs(t, stop(b.ID, id.New(id.PrefixTurn)), ErrStaleExecution)
			require.NoError(t, stop(b.ID, claim.TurnID))
			var state string
			require.NoError(t, db.QueryRowContext(ctx, "SELECT state FROM turns WHERE id = $1", claim.TurnID).Scan(&state))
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

func TestCounterRollback(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	b := initialBranch(t, c, owner, "chat")
	abort := errors.New("abort after staging the outbox")
	write := func(result error) error {
		return c.withBranch(ctx, owner, b.ConversationID, b.ID, func(tx DB, current Conversation, _ Branch) error {
			schemaExec(t, tx, "", `INSERT INTO conversation_commands (conversation_id, command_seq,
				command_id, idempotency_key, request_hash, kind, receipt, next_delivery_at, created_at, updated_at)
				VALUES ($1, $2, $3, 'send', $4, 'send', '{}', now(), now(), now())`,
				current.ID, current.CommandSeq+1, id.New(id.PrefixCommand), digest("send"))
			for i := range int64(2) {
				schemaExec(t, tx, "", `INSERT INTO conversation_events (conversation_id, event_seq,
					event_id, branch_id, kind, payload, created_at)
					VALUES ($1, $2, $3, $4, 'status', '{}', now())`,
					current.ID, current.EventSeq+i+1, id.New(id.PrefixEvent), b.ID)
			}
			return result
		})
	}
	check := func(commands, events int64) {
		t.Helper()
		var cmd, seq, last int64
		require.NoError(t, db.QueryRowContext(ctx, `SELECT command_seq, event_seq, last_event_seq
			FROM conversations JOIN branches ON conversation_id = conversations.id WHERE branches.id = $1`, b.ID).
			Scan(&cmd, &seq, &last))
		require.Equal(t, commands, cmd)
		require.Equal(t, events, seq)
		require.Equal(t, events, last)
	}
	require.ErrorIs(t, write(abort), abort)
	check(0, 0)
	require.NoError(t, write(nil))
	check(1, 2)
}
