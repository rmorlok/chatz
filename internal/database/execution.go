package database

import (
	"context"
	"database/sql"
	"errors"

	"github.com/rmorlok/chatz/internal/id"
)

var ErrStaleTurn = errors.New("turn is no longer current")

// TurnScope captures the branch, parent and access checks for one step.
type TurnScope struct {
	OwnerID, ConversationID, BranchID, ExpectedHeadID, TurnID id.ID
	OwnerAccessEpoch, ExecutionEpoch                          int64
}

// withTurn runs one durable change, such as starting a turn or saving a
// completed assistant message. A nil TurnID requires an idle conversation.
// Provider calls, draft streaming and retries stay outside this transaction.
func (c *Conversations) withTurn(ctx context.Context, s TurnScope, fn func(DB, Conversation, Branch) error) error {
	return c.withExecutionBranch(ctx, s, func(tx DB, current Conversation, branch Branch) error {
		if err := s.lockCurrent(ctx, tx, branch); err != nil {
			return err
		}
		return fn(tx, current, branch)
	})
}

func (s TurnScope) lockCurrent(ctx context.Context, tx DB, branch Branch) error {
	if branch.HeadMessageID != s.ExpectedHeadID {
		return branch.conflict()
	}
	return lockTurn(ctx, tx, branch, s.TurnID)
}

// Recheck access and both epochs even when recovering an earlier save.
// Only new work requires the original head and running turn to still match.
func (c *Conversations) withExecutionBranch(ctx context.Context, s TurnScope, fn func(DB, Conversation, Branch) error) error {
	if s.ConversationID.ValidatePrefix(id.PrefixConversation) != nil || s.BranchID.ValidatePrefix(id.PrefixBranch) != nil ||
		(!s.TurnID.IsNil() && s.TurnID.ValidatePrefix(id.PrefixTurn) != nil) ||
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
			return ErrStaleTurn
		}
		branch, err := lockBranch(ctx, tx, s.OwnerID, s.ConversationID, s.BranchID)
		if err != nil {
			return err
		}
		return fn(tx, current, branch)
	})
}

// The partial unique index covers the entire conversation. A stopping
// turn still occupies the slot and can no longer complete normally.
func lockTurn(ctx context.Context, tx DB, b Branch, expected id.ID) error {
	var turn, branch id.ID
	var state string
	err := tx.QueryRowContext(ctx, `
		SELECT id, branch_id, state FROM turns
		WHERE conversation_id = $1 AND state IN ('running', 'stopping')
		FOR UPDATE`, b.ConversationID).Scan(&turn, &branch, &state)
	if errors.Is(err, sql.ErrNoRows) {
		if expected.IsNil() {
			return nil
		}
		return ErrStaleTurn
	}
	if err != nil {
		return err
	}
	if expected.IsNil() {
		return ErrConversationConflict
	}
	if turn != expected || branch != b.ID || state != "running" {
		return ErrStaleTurn
	}
	return nil
}

// Only cancellation and cleanup may target a closed conversation. Keep
// those operations narrow and never pass a closed transaction to a callback.
func lockClosedConversation(ctx context.Context, tx DB, owner, conversation id.ID) (deleted bool, err error) {
	if conversation.ValidatePrefix(id.PrefixConversation) != nil {
		return false, ErrInvalidConversation
	}
	enabled, _, err := lockOwnerAccess(ctx, tx, owner)
	if err != nil {
		return false, err
	}
	var archived bool
	err = tx.QueryRowContext(ctx, `
		SELECT archived_at IS NOT NULL, deleted_at IS NOT NULL
		FROM conversations WHERE owner_id = $1 AND id = $2 FOR UPDATE`, owner, conversation).
		Scan(&archived, &deleted)
	if err != nil {
		return false, conversationError(err)
	}
	if enabled && !archived && !deleted {
		return false, ErrConversationConflict
	}
	return deleted, nil
}

// stopClosedTurn can request cancellation after archive, revocation or
// deletion, including between steps. It cannot append text, change the
// branch head or free the slot before the worker settles.
func (c *Conversations) stopClosedTurn(ctx context.Context, owner, conversation, branch, turn id.ID) error {
	if branch.ValidatePrefix(id.PrefixBranch) != nil || turn.ValidatePrefix(id.PrefixTurn) != nil {
		return ErrInvalidConversation
	}
	return Transaction(ctx, c.db, nil, func(tx DB) error {
		_, err := lockClosedConversation(ctx, tx, owner, conversation)
		if err != nil {
			return err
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
			return ErrStaleTurn
		}
		return err
	})
}

// enqueueCleanup is also usable within the soft-delete transaction. Derive
// the target from the locked tombstone and preserve progress on retries.
func (c *Conversations) enqueueCleanup(ctx context.Context, tx DB, owner, conversation id.ID) error {
	deleted, err := lockClosedConversation(ctx, tx, owner, conversation)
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
