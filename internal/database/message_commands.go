package database

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/rmorlok/chatz/internal/id"
)

// MaxMessageBytes bounds the decoded UTF-8 text, independent of JSON escaping.
const MaxMessageBytes = 64 << 10

type SendMessageInput struct {
	BranchID        id.ID
	ExpectedHeadID  id.ID
	TurnID          id.ID
	ClientMessageID string
	Text            string
}

type MessageReceipt struct {
	MessageID  id.ID `json:"messageId"`
	CommandID  id.ID `json:"commandId"`
	CommandSeq int64 `json:"commandSeq,string"`
}

// InputAdmittedError identifies the turn that consumed the input. Withdrawal
// never changes that turn, even if it is still running.
type InputAdmittedError struct {
	TurnID id.ID
}

func (e *InputAdmittedError) Error() string { return "input already admitted" }
func (e *InputAdmittedError) Unwrap() error { return ErrConversationConflict }

func (in SendMessageInput) valid() bool {
	return in.BranchID.ValidatePrefix(id.PrefixBranch) == nil &&
		(in.ExpectedHeadID.IsNil() || in.ExpectedHeadID.ValidatePrefix(id.PrefixMessage) == nil) &&
		(in.TurnID.IsNil() || in.TurnID.ValidatePrefix(id.PrefixTurn) == nil) &&
		validCorrelationKey(in.ClientMessageID) && len(in.Text) <= MaxMessageBytes && validConversationText(in.Text)
}

// The owner and conversation are already locked. Check the original request
// before consulting mutable state such as the branch head or queued payload.
func replayCommand(ctx context.Context, tx DB, conversation id.ID, key string, hash []byte) ([]byte, error) {
	var fingerprint, receipt []byte
	err := tx.QueryRowContext(ctx, `
		SELECT request_hash, receipt FROM conversation_commands
		WHERE conversation_id = $1 AND idempotency_key = $2`, conversation, key).Scan(&fingerprint, &receipt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(hash, fingerprint) {
		return nil, ErrConversationConflict
	}
	return receipt, nil
}

type command struct {
	id        id.ID
	kind, key string
	hash      []byte
	targets   map[string]id.ID
	receipt   []byte
}

// The command doubles as the wake-up record. Advance the saved version for
// the queue change without moving the branch head or its history revision.
func recordCommand(ctx context.Context, tx DB, current Conversation, branch id.ID, cmd command, now time.Time) error {
	targets, err := json.Marshal(cmd.targets)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO conversation_commands (conversation_id, command_seq, command_id, idempotency_key,
			request_hash, kind, target_ids, receipt, next_delivery_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9, $9)`, current.ID, current.CommandSeq+1,
		cmd.id, cmd.key, cmd.hash, cmd.kind, targets, cmd.receipt, now)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE conversations SET command_seq = command_seq + 1, event_seq = event_seq + 1,
			title = $2, title_source = $3, revision = revision + 1,
			last_activity_at = GREATEST(last_activity_at, $4), updated_at = $4
		WHERE id = $1`, current.ID, current.Title, current.TitleSource, now)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE branches SET last_event_seq = $3, updated_at = $4
		WHERE conversation_id = $1 AND id = $2`, current.ID, branch, current.EventSeq+1, now)
	return err
}

// SendMessage only accepts a queued instruction. The workflow resolves its
// parent when the instruction is promoted into the immutable transcript.
func (c *Conversations) SendMessage(ctx context.Context, owner, conversation id.ID, key string, in SendMessageInput) (MessageReceipt, error) {
	if !validCorrelationKey(key) || !in.valid() {
		return MessageReceipt{}, ErrInvalidConversation
	}
	// All fields reject NUL, so this fingerprint is unambiguous and
	// independent of the JSON field order or choice of escape sequences.
	hash := digest(strings.Join([]string{"send", in.BranchID.String(), in.ExpectedHeadID.String(),
		in.TurnID.String(), in.ClientMessageID, in.Text}, "\x00"))
	var result MessageReceipt
	err := c.withConversation(ctx, owner, conversation, func(tx DB, current Conversation) error {
		if current.ArchivedAt != nil {
			return ErrArchived
		}
		receipt, err := replayCommand(ctx, tx, conversation, key, hash)
		if err != nil {
			return err
		}
		if receipt != nil {
			return json.Unmarshal(receipt, &result)
		}
		branch, err := lockBranch(ctx, tx, owner, conversation, in.BranchID)
		if err != nil {
			return err
		}
		target, err := inputTarget(ctx, tx, branch, in)
		if err != nil {
			return err
		}
		var duplicate bool
		err = tx.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT FROM pending_inputs WHERE conversation_id = $1 AND client_message_id = $2)
			    OR EXISTS (SELECT FROM messages WHERE conversation_id = $1 AND client_message_id = $2)`,
			conversation, in.ClientMessageID).Scan(&duplicate)
		if err != nil {
			return err
		}
		if duplicate {
			return ErrConversationConflict
		}

		result = MessageReceipt{MessageID: id.New(id.PrefixMessage), CommandID: id.New(id.PrefixCommand), CommandSeq: current.CommandSeq + 1}
		receipt, err = json.Marshal(result)
		if err != nil {
			return err
		}
		cmd := command{id: result.CommandID, kind: "send", key: key, hash: hash, receipt: receipt,
			targets: map[string]id.ID{"branchId": branch.ID, "messageId": result.MessageID}}
		if !target.IsNil() {
			cmd.targets["turnId"] = target
		}
		current.applyPromptTitle(in.Text)
		now := c.timestamp()
		if err := recordCommand(ctx, tx, current, branch.ID, cmd, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO pending_inputs (conversation_id, command_seq, message_id, client_message_id,
				branch_id, target_turn_id, expected_head_id, content, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)`, conversation, result.CommandSeq, result.MessageID,
			in.ClientMessageID, branch.ID, target, branch.HeadMessageID, in.Text, now)
		return err
	})
	if err != nil {
		return MessageReceipt{}, err
	}
	return result, nil
}

// An observed turn may have finished while the user submitted a follow-up.
// Rebase only across that turn's direct answer. A different append requires
// the client to refresh instead of steering an unrelated turn.
func inputTarget(ctx context.Context, tx DB, b Branch, in SendMessageInput) (id.ID, error) {
	if in.TurnID.IsNil() {
		if b.HeadMessageID != in.ExpectedHeadID {
			return id.Nil, b.conflict()
		}
		return id.Nil, nil
	}
	// The answer can become visible just before the turn closes. In either
	// state the client may have seen the answer itself or its parent.
	var state string
	var answer, superseded bool
	err := tx.QueryRowContext(ctx, `
		SELECT state,
			EXISTS (SELECT FROM messages WHERE conversation_id = $1 AND turn_id = $3
				AND role = 'assistant' AND id = $4 AND (id = $5 OR parent_id IS NOT DISTINCT FROM $5)),
			EXISTS (SELECT FROM turns WHERE conversation_id = $1 AND branch_id = $2
				AND id <> $3 AND state IN ('running', 'stopping'))
		FROM turns WHERE conversation_id = $1 AND branch_id = $2 AND id = $3 FOR UPDATE`,
		b.ConversationID, b.ID, in.TurnID, b.HeadMessageID, in.ExpectedHeadID).Scan(&state, &answer, &superseded)
	if err != nil {
		return id.Nil, conversationError(err)
	}
	if state == "running" && (b.HeadMessageID == in.ExpectedHeadID || answer) {
		return in.TurnID, nil
	}
	if state == "complete" && answer && !superseded {
		return id.Nil, nil
	}
	return id.Nil, b.conflict()
}

// CancelInput competes with admission under the same conversation lock.
// A command may already have been delivered to the workflow and still have
// a queued input. Removing that input is the conditional withdrawal.
func (c *Conversations) CancelInput(ctx context.Context, owner, conversation, target id.ID, key string) error {
	if !validCorrelationKey(key) || target.ValidatePrefix(id.PrefixCommand) != nil {
		return ErrInvalidConversation
	}
	hash := digest("cancel\x00" + target.String())
	return c.withConversation(ctx, owner, conversation, func(tx DB, current Conversation) error {
		if current.ArchivedAt != nil {
			return ErrArchived
		}
		if receipt, err := replayCommand(ctx, tx, conversation, key, hash); err != nil || receipt != nil {
			return err
		}
		var seq int64
		var branch, admitted id.ID
		err := tx.QueryRowContext(ctx, `
			SELECT cmd.command_seq, p.branch_id, m.turn_id
			FROM conversation_commands cmd
			LEFT JOIN pending_inputs p USING (conversation_id, command_seq)
			LEFT JOIN messages m ON m.conversation_id = cmd.conversation_id AND m.id = cmd.target_ids->>'messageId'
			WHERE cmd.conversation_id = $1 AND cmd.command_id = $2 AND cmd.kind = 'send'`,
			conversation, target).Scan(&seq, &branch, &admitted)
		if err != nil {
			return conversationError(err)
		}
		if !admitted.IsNil() {
			return &InputAdmittedError{TurnID: admitted}
		}
		if branch.IsNil() {
			return ErrConversationConflict
		}
		if _, err := lockBranch(ctx, tx, owner, conversation, branch); err != nil {
			return err
		}
		var message id.ID
		err = tx.QueryRowContext(ctx, `
			DELETE FROM pending_inputs WHERE conversation_id = $1 AND command_seq = $2
				AND disposition = 'queued' RETURNING message_id`, conversation, seq).Scan(&message)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConversationConflict
		}
		if err != nil {
			return err
		}
		now := c.timestamp()
		_, err = tx.ExecContext(ctx, `
			UPDATE conversation_commands SET disposition = 'cancelled', updated_at = $3
			WHERE conversation_id = $1 AND command_seq = $2`, conversation, seq, now)
		if err != nil {
			return err
		}
		cmd := command{id: id.New(id.PrefixCommand), kind: "cancel", key: key, hash: hash,
			targets: map[string]id.ID{"commandId": target, "messageId": message}, receipt: []byte("{}")}
		return recordCommand(ctx, tx, current, branch, cmd, now)
	})
}
