package database

import (
	"context"
	"database/sql"
	"errors"

	"github.com/rmorlok/chatz/internal/id"
)

// AssistantSegment is reserved before dispatch. Retries reuse the message
// ID and parent, even when the provider produces different text.
type AssistantSegment struct {
	TurnScope
	MessageID id.ID
}

// AssistantSaved checks for a committed answer before repeating model work.
// A false result without an error means the segment can still be generated.
func (c *Conversations) AssistantSaved(ctx context.Context, s AssistantSegment) (bool, error) {
	return c.checkAssistant(ctx, s, nil)
}

// SaveAssistant appends one complete segment without settling the turn.
// It reports whether this call inserted it. A matching earlier save wins.
func (c *Conversations) SaveAssistant(ctx context.Context, s AssistantSegment, text string) (bool, error) {
	if !validConversationText(text) {
		return false, ErrInvalidConversation
	}
	saved, err := c.checkAssistant(ctx, s, func(tx DB, current Conversation, branch Branch) error {
		msg := NewMessage{ID: s.MessageID, TurnID: s.TurnID, Role: "assistant", Content: text, Disposition: "complete"}
		_, err := appendMessage(ctx, tx, current, branch, msg, c.timestamp())
		return err
	})
	return !saved && err == nil, err
}

// Resolve the reservation under the same locks as the append. A successful
// save already changed the head and the turn may have since ended. Verify
// the immutable binding before requiring a live slot for a new answer.
func (c *Conversations) checkAssistant(ctx context.Context, s AssistantSegment, missing func(DB, Conversation, Branch) error) (bool, error) {
	if s.MessageID.ValidatePrefix(id.PrefixMessage) != nil || s.TurnID.IsNil() {
		return false, ErrInvalidConversation
	}
	var saved bool
	err := c.withExecutionBranch(ctx, s.TurnScope, func(tx DB, current Conversation, branch Branch) error {
		err := tx.QueryRowContext(ctx, `
			SELECT origin_branch_id = $3 AND turn_id IS NOT DISTINCT FROM $4
				AND parent_id IS NOT DISTINCT FROM $5 AND role = 'assistant' AND disposition = 'complete'
			FROM messages WHERE conversation_id = $1 AND id = $2`,
			current.ID, s.MessageID, branch.ID, s.TurnID, s.ExpectedHeadID).Scan(&saved)
		if err == nil && !saved {
			return ErrConversationConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := s.lockCurrent(ctx, tx, branch); err != nil {
			return err
		}
		if missing == nil {
			return nil
		}
		return missing(tx, current, branch)
	})
	return saved && err == nil, err
}
