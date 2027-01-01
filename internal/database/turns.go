package database

import (
	"context"
	"database/sql"
	"errors"

	"github.com/rmorlok/chatz/internal/id"
)

// StartTurn promotes one pending input into a user message and claims the
// conversation's only active turn across all branches. True confirms the
// promotion, even on retry. False without an error means the plan no longer
// applies and the workflow must reconcile before selecting work again.
func (c *Conversations) StartTurn(ctx context.Context, plan TurnPlan) (bool, error) {
	s := plan.Segment
	if s.TurnID.IsNil() || s.ExpectedHeadID.IsNil() || s.MessageID.ValidatePrefix(id.PrefixMessage) != nil {
		return false, ErrInvalidConversation
	}
	var admitted bool
	err := c.withExecutionBranch(ctx, s.TurnScope, func(tx DB, current Conversation, b Branch) error {
		if b.HeadMessageID != plan.ParentID {
			// A lost reply can outlive even the turn it started. Only the
			// matching command, promoted message and turn prove admission.
			return tx.QueryRowContext(ctx, `
				SELECT EXISTS (SELECT FROM conversation_commands cmd JOIN messages m
					ON m.conversation_id = cmd.conversation_id AND m.id = cmd.receipt->>'messageId'
					WHERE cmd.conversation_id = $1 AND cmd.command_seq = $2 AND cmd.disposition = 'admitted'
					AND m.origin_branch_id = $3 AND m.turn_id = $4 AND m.id = $5 AND m.role = 'user'
					AND m.parent_id IS NOT DISTINCT FROM $6)`, current.ID, plan.Seq, b.ID, s.TurnID,
				s.ExpectedHeadID, plan.ParentID).Scan(&admitted)
		}
		// A newer command may have withdrawn this input. Let Reconcile
		// account for it before deciding who gets the slot.
		if current.CommandSeq != plan.Through {
			return nil
		}
		if err := lockTurn(ctx, tx, b, id.Nil); err != nil {
			if errors.Is(err, ErrConversationConflict) {
				return nil
			}
			return err
		}
		// Consume the input only if it is still first in line and the
		// saved cursor matches the plan. DELETE returns the text directly
		// to this transaction. A rollback restores the queued input.
		msg := NewMessage{ID: s.ExpectedHeadID, TurnID: s.TurnID, Role: "user", Disposition: "complete"}
		var duplicate bool
		err := tx.QueryRowContext(ctx, `
			WITH next AS (`+nextInput+`)
			DELETE FROM pending_inputs p USING next, conversations c
			WHERE c.id = $1 AND c.applied_through = $2 AND p.conversation_id = c.id
				AND p.command_seq = next.command_seq AND p.command_seq = $3
				AND p.branch_id = $4 AND p.message_id = $5
			RETURNING p.content, p.client_message_id, EXISTS (
				SELECT FROM messages m WHERE m.id = p.message_id
					OR (m.conversation_id = $1 AND m.client_message_id = p.client_message_id)
			)`, current.ID, plan.Through, plan.Seq, b.ID, msg.ID).
			Scan(&msg.Content, &msg.ClientMessageID, &duplicate)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		now := c.timestamp()
		// An idle history append may have claimed a reserved ID. Retrying
		// such an input would block every later command in the conversation.
		if duplicate || !msg.valid() {
			_, err = tx.ExecContext(ctx, `UPDATE conversation_commands SET disposition = 'rejected', updated_at = $3
				WHERE conversation_id = $1 AND command_seq = $2`, current.ID, plan.Seq, now)
			return err
		}
		if _, err := appendMessage(ctx, tx, current, b, msg, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO turns (id, conversation_id, branch_id, input_head_id, state, started_at, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 'running', $5, $5, $5)`, s.TurnID, current.ID, b.ID, msg.ID, now)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE conversation_commands SET disposition = 'admitted', updated_at = $3
			WHERE conversation_id = $1 AND command_seq = $2`, current.ID, plan.Seq, now)
		admitted = err == nil
		return err
	})
	if errors.Is(err, ErrAccessDenied) || errors.Is(err, ErrArchived) ||
		errors.Is(err, ErrStaleTurn) || errors.Is(err, ErrConversationNotFound) {
		return false, nil
	}
	return admitted && err == nil, err
}

// Settlement tells the workflow whether it can move past this turn and
// whether this call recorded a new terminal state.
type Settlement struct {
	// Closed also covers a previously settled turn or a removed conversation.
	Closed bool
	// State is empty unless this call changed the turn to complete, cancelled,
	// interrupted or failed. Retries must not announce a second transition.
	State string
}

// SettleTurn releases the slot for the next turn once Generate has finished.
// Pass an empty failure on success or a safe failure code on error. Only a
// failed turn stores the code. If Closed is false without an error, the
// workflow must reconcile again before deciding how to close this turn.
func (c *Conversations) SettleTurn(ctx context.Context, s AssistantSegment, through int64, failure string) (Settlement, error) {
	var result Settlement
	err := Transaction(ctx, c.db, nil, func(tx DB) error {
		l, err := lockCoordinator(ctx, tx, s.ConversationID)
		if errors.Is(err, sql.ErrNoRows) {
			result.Closed = true
			return nil
		}
		if err != nil {
			return err
		}
		if l.owner != s.OwnerID {
			return ErrAccessDenied
		}
		active, err := l.active(ctx, tx, &s)
		if err != nil {
			return err
		}
		if active == nil || active.Segment.TurnID != s.TurnID {
			// A retry must never close the next turn.
			return tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM turns
				WHERE conversation_id = $1 AND branch_id = $2 AND id = $3 AND input_head_id = $4
				AND state NOT IN ('running', 'stopping'))`,
				s.ConversationID, s.BranchID, s.TurnID, s.ExpectedHeadID).Scan(&result.Closed)
		}
		// Both the latest accepted command and the last applied command
		// must match the workflow's decision. This closes the race between
		// the last inbox read and acquiring the conversation lock here.
		if l.commands != through || l.applied != through || active.Segment.BranchID != s.BranchID ||
			active.Segment.ExpectedHeadID != s.ExpectedHeadID {
			return nil
		}
		// A committed answer wins even when Temporal reported a timeout.
		// Without one, distinguish interruption by an access or execution
		// change from cancellation and from failure of the model step.
		var state string
		var reason *string
		switch {
		case active.Saved:
			state = "complete"
		case l.suspended || l.deleted || active.Segment.TurnScope != s.TurnScope:
			state = "interrupted"
		case active.Stopping:
			state = "cancelled"
		case failure != "":
			state = "failed"
			reason = &failure
		default:
			// Success alone cannot close a running turn without a saved answer.
			return nil
		}

		now := c.timestamp()
		err = tx.QueryRowContext(ctx, `UPDATE turns SET state = $2, ended_at = $3, updated_at = $3, reason = $4
			WHERE id = $1 AND state IN ('running', 'stopping') RETURNING state`,
			s.TurnID, state, now, reason).Scan(&result.State)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			WITH changed AS (
				UPDATE conversations SET event_seq = event_seq + 1, revision = revision + 1,
					updated_at = $3, last_activity_at = GREATEST(last_activity_at, $3)
				WHERE id = $1 RETURNING event_seq
			)
			UPDATE branches SET last_event_seq = changed.event_seq, updated_at = $3
			FROM changed WHERE conversation_id = $1 AND id = $2`, s.ConversationID, s.BranchID, now)
		result.Closed = err == nil
		return err
	})
	if err != nil {
		return Settlement{}, err
	}
	return result, nil
}
