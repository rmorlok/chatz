package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/rmorlok/chatz/internal/id"
)

// queuedRetry covers both sides of workflow delivery. A retry refers to an
// existing instruction, so its command alone represents the queued work.
const queuedRetry = `kind = 'retry' AND disposition IN ('pending', 'queued')`

// RetryReceipt identifies the reserved turn and the branch the requesting
// tab should open. The coordinator admits that turn in command order.
type RetryReceipt struct {
	CommandID  id.ID `json:"commandId"`
	CommandSeq int64 `json:"commandSeq,string"`
	TurnID     id.ID `json:"turnId"`
	BranchID   id.ID `json:"branchId"`
}

// RetryTurn queues a fresh answer from a terminal turn's saved instruction.
// The branch choice and receipt commit together, so retrying a lost response
// cannot create a second fork or schedule another generation.
func (c *Conversations) RetryTurn(ctx context.Context, owner, conversation, turn id.ID, key string) (RetryReceipt, error) {
	if !validCorrelationKey(key) || turn.ValidatePrefix(id.PrefixTurn) != nil {
		return RetryReceipt{}, ErrInvalidConversation
	}
	hash := digest("retry\x00" + turn.String())
	var result RetryReceipt
	err := c.withConversation(ctx, owner, conversation, func(tx DB, current Conversation) error {
		if current.ArchivedAt != nil {
			return ErrArchived
		}
		// Replay after authorization but before consulting mutable heads or
		// outstanding work. Even an already completed retry keeps its receipt.
		receipt, err := replayCommand(ctx, tx, conversation, key, hash)
		if err != nil {
			return err
		}
		if receipt != nil {
			return json.Unmarshal(receipt, &result)
		}

		now := c.timestamp()
		branch, err := retryBranch(ctx, tx, conversation, turn, now)
		if err != nil {
			return err
		}
		result = RetryReceipt{CommandID: id.New(id.PrefixCommand), CommandSeq: current.CommandSeq + 1,
			TurnID: id.New(id.PrefixTurn), BranchID: branch.ID}
		receipt, err = json.Marshal(result)
		if err != nil {
			return err
		}
		return recordCommand(ctx, tx, current, branch.ID, command{
			id: result.CommandID, kind: "retry", key: key, hash: hash, receipt: receipt,
			targets: map[string]id.ID{"sourceTurnId": turn, "turnId": result.TurnID,
				"branchId": branch.ID, "inputHeadId": branch.HeadMessageID},
		}, now)
	})
	if err != nil {
		return RetryReceipt{}, err
	}
	return result, nil
}

// retryBranch picks a stable generation point under the conversation lock.
// A second click with a different key must not race an outstanding retry of
// the same source, including one already running on a new branch.
func retryBranch(ctx context.Context, tx DB, conversation, turn id.ID, now time.Time) (Branch, error) {
	source := Branch{ConversationID: conversation}
	var state string
	var initial id.ID
	var outstanding bool
	err := tx.QueryRowContext(ctx, `
		SELECT b.id, b.head_message_id, t.state, t.input_head_id, EXISTS (
			SELECT FROM conversation_commands c LEFT JOIN turns r
				ON r.conversation_id = c.conversation_id AND r.id = c.target_ids->>'turnId'
			WHERE c.conversation_id = $1 AND c.kind = 'retry' AND c.target_ids->>'sourceTurnId' = $2
				AND (c.disposition IN ('pending', 'queued') OR r.state IN ('running', 'stopping'))
		)
		FROM turns t JOIN branches b ON b.conversation_id = t.conversation_id AND b.id = t.branch_id
		WHERE t.conversation_id = $1 AND t.id = $2 FOR UPDATE OF b`, conversation, turn).
		Scan(&source.ID, &source.HeadMessageID, &state, &initial, &outstanding)
	if err != nil {
		return Branch{}, conversationError(err)
	}
	if state == "running" || state == "stopping" || outstanding {
		return Branch{}, ErrConversationConflict
	}

	// Walk parents to find the last segment of this turn, independent of
	// timestamps or later turns. A saved answer points to its instruction.
	// A newer instruction without an answer is itself the retry point. A
	// turn that reused another turn's instruction may have no messages at all.
	var input id.ID
	err = tx.QueryRowContext(ctx, ancestry+`
		, latest AS (
			SELECT CASE WHEN m.turn_id = $3 AND m.role = 'assistant' THEN m.parent_id ELSE m.id END AS input
			FROM ancestry a JOIN messages m ON m.id = a.id
			WHERE m.turn_id = $3 OR m.id = $4 ORDER BY a.depth LIMIT 1
		)
		SELECT m.id FROM latest JOIN messages m ON m.id = latest.input
		WHERE m.conversation_id = $1 AND m.role = 'user' AND m.disposition = 'complete'`,
		conversation, source.HeadMessageID, turn, initial).Scan(&input)
	if errors.Is(err, sql.ErrNoRows) {
		return Branch{}, ErrConversationConflict
	}
	if err != nil {
		return Branch{}, err
	}

	// Even an unchanged head is unsafe to reuse when earlier work on the
	// same branch can append before this command reaches the front of the queue.
	if source.HeadMessageID == input {
		var busy bool
		err = tx.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT FROM pending_inputs
				WHERE conversation_id = $1 AND branch_id = $2 AND disposition = 'queued')
			OR EXISTS (SELECT FROM conversation_commands
				WHERE conversation_id = $1 AND `+queuedRetry+` AND target_ids->>'branchId' = $2)
			OR EXISTS (SELECT FROM turns
				WHERE conversation_id = $1 AND branch_id = $2 AND state IN ('running', 'stopping'))`,
			conversation, source.ID).Scan(&busy)
		if err != nil {
			return Branch{}, err
		}
		if !busy {
			return source, nil
		}
	}
	return insertFork(ctx, tx, source, input, now)
}
