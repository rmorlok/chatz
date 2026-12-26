package database

import (
	"context"
	"database/sql"
	"errors"

	"github.com/rmorlok/chatz/internal/id"
)

// A stale worker must drop its output and close its provider stream.
var ErrStaleExecution = errors.New("execution no longer owns this step")

type executionScope struct {
	OwnerID, ConversationID, BranchID, ExpectedHeadID id.ID
	OwnerAccessEpoch, ExecutionEpoch                  int64
}

type executionClaim struct {
	TaskID, TurnID, StepID, AttemptID id.ID
}

// withExecution wraps one SQL transition. A nil claim requires an idle
// conversation to start a turn. For output, recheck the entire active chain
// and both epochs on every commit. Keep provider and relay I/O outside fn.
func (c *Conversations) withExecution(ctx context.Context, s executionScope, claim *executionClaim, fn func(DB, Conversation, Branch) error) error {
	if s.ConversationID.ValidatePrefix(id.PrefixConversation) != nil || s.BranchID.ValidatePrefix(id.PrefixBranch) != nil ||
		(!s.ExpectedHeadID.IsNil() && s.ExpectedHeadID.ValidatePrefix(id.PrefixMessage) != nil) ||
		s.OwnerAccessEpoch < 0 || s.ExecutionEpoch < 0 {
		return ErrInvalidConversation
	}
	return Transaction(ctx, c.db, nil, func(tx DB) error {
		enabled, epoch, err := lockOwnerAccess(ctx, tx, s.OwnerID)
		if err != nil {
			return err
		}
		if !enabled || epoch != s.OwnerAccessEpoch {
			return ErrAccessDenied
		}
		current, err := lockConversation(ctx, tx, s.OwnerID, s.ConversationID)
		if err != nil {
			return err
		}
		if current.ArchivedAt != nil {
			return ErrArchived
		}
		if current.ExecutionEpoch != s.ExecutionEpoch {
			return ErrStaleExecution
		}
		branch, err := lockBranch(ctx, tx, s.OwnerID, s.ConversationID, s.BranchID)
		if err != nil {
			return err
		}
		if branch.HeadMessageID != s.ExpectedHeadID {
			return branch.conflict()
		}
		if claim == nil {
			if !current.ActiveTurnID.IsNil() {
				return ErrStaleExecution
			}
		} else if err := claim.lock(ctx, tx, s, current.ActiveTurnID); err != nil {
			return err
		}
		return fn(tx, current, branch)
	})
}

func (claim executionClaim) lock(ctx context.Context, tx DB, s executionScope, activeTurn id.ID) error {
	if claim.TaskID.ValidatePrefix(id.PrefixTask) != nil || claim.TurnID.ValidatePrefix(id.PrefixTurn) != nil ||
		claim.StepID.ValidatePrefix(id.PrefixStep) != nil || claim.AttemptID.ValidatePrefix(id.PrefixAttempt) != nil {
		return ErrInvalidConversation
	}
	if activeTurn != claim.TurnID {
		return ErrStaleExecution
	}
	// Composite foreign keys bind each active child to this exact parent.
	// Check persisted attempt epochs too, even if the caller reloaded the gate.
	var owned bool
	err := tx.QueryRowContext(ctx, `
		SELECT true FROM tasks t
		JOIN turns r ON r.task_id = t.id
		JOIN steps p ON p.id = r.active_step_id
		JOIN attempts a ON a.id = p.active_attempt_id
		WHERE r.conversation_id = $1 AND r.branch_id = $2
		  AND r.current_head_id IS NOT DISTINCT FROM $3 AND p.input_head_id IS NOT DISTINCT FROM $3
		  AND t.id = $4 AND r.id = $5 AND p.id = $6 AND a.id = $7
		  AND t.state = 'running' AND r.state = 'running' AND p.status = 'running'
		  AND a.status IN ('claimed', 'streaming')
		  AND a.owner_access_epoch = $8 AND a.execution_epoch = $9
		FOR UPDATE OF t, r, p, a`,
		s.ConversationID, s.BranchID, s.ExpectedHeadID, claim.TaskID, claim.TurnID,
		claim.StepID, claim.AttemptID, s.OwnerAccessEpoch, s.ExecutionEpoch).Scan(&owned)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrStaleExecution
	}
	return err
}

// Only cancellation and cleanup may target a closed conversation. Keep
// those operations narrow and never pass a closed transaction to a callback.
func lockClosedConversation(ctx context.Context, tx DB, owner, conversation id.ID) (activeTurn id.ID, deleted bool, err error) {
	if conversation.ValidatePrefix(id.PrefixConversation) != nil {
		return id.Nil, false, ErrInvalidConversation
	}
	enabled, _, err := lockOwnerAccess(ctx, tx, owner)
	if err != nil {
		return id.Nil, false, err
	}
	var archived bool
	err = tx.QueryRowContext(ctx, `
		SELECT active_turn_id, archived_at IS NOT NULL, deleted_at IS NOT NULL
		FROM conversations WHERE owner_id = $1 AND id = $2 FOR UPDATE`, owner, conversation).
		Scan(&activeTurn, &archived, &deleted)
	if err != nil {
		return id.Nil, false, conversationError(err)
	}
	if enabled && !archived && !deleted {
		return id.Nil, false, ErrConversationConflict
	}
	return activeTurn, deleted, nil
}

// stopClosedTurn can request cancellation after archive, revocation or
// deletion, including between steps. It cannot append text, change the
// active pointers or free the slot before the worker settles.
func (c *Conversations) stopClosedTurn(ctx context.Context, owner, conversation, branch, turn id.ID) error {
	if branch.ValidatePrefix(id.PrefixBranch) != nil || turn.ValidatePrefix(id.PrefixTurn) != nil {
		return ErrInvalidConversation
	}
	return Transaction(ctx, c.db, nil, func(tx DB) error {
		activeTurn, _, err := lockClosedConversation(ctx, tx, owner, conversation)
		if err != nil {
			return err
		}
		if activeTurn != turn {
			return ErrStaleExecution
		}
		if _, err := lockBranch(ctx, tx, owner, conversation, branch); err != nil {
			return err
		}
		var stopped id.ID
		err = tx.QueryRowContext(ctx, `
			UPDATE turns SET state = 'stopping', updated_at = $4
			WHERE conversation_id = $1 AND branch_id = $2 AND id = $3
			  AND state IN ('running', 'stopping') RETURNING id`, conversation, branch, turn, c.timestamp()).Scan(&stopped)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStaleExecution
		}
		return err
	})
}

// enqueueCleanup is also usable within the soft-delete transaction. Derive
// the target from the locked tombstone and preserve progress on retries.
func (c *Conversations) enqueueCleanup(ctx context.Context, tx DB, owner, conversation id.ID) error {
	_, deleted, err := lockClosedConversation(ctx, tx, owner, conversation)
	if err != nil {
		return err
	}
	if !deleted {
		return ErrConversationConflict
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO cleanup_jobs (conversation_id, phase, object_prefix, next_attempt_at, created_at, updated_at)
		VALUES ($1, 'pending', $2, $3, $3, $3)
		ON CONFLICT (conversation_id) DO NOTHING`, conversation, "conversations/"+conversation.String()+"/", c.timestamp())
	return err
}
