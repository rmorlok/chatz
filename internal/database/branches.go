package database

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/rmorlok/chatz/internal/id"
)

type Branch struct {
	ID                 id.ID
	ConversationID     id.ID
	ForkedFromID       id.ID
	ForkPointMessageID id.ID
	HeadMessageID      id.ID
	Revision           int64
	LastEventSeq       int64
	SeenThrough        int64
}

// ConversationSnapshot combines every branch head with the selected
// branch's history, queued instructions and most recent turn. All fields
// describe the same saved version, independently of Redis delivery.
type ConversationSnapshot struct {
	Conversation Conversation
	Branches     []Branch
	Branch       Branch
	Messages     []Message
	QueuedInputs []QueuedInput
	// RetryQueued marks a pending generation from an existing instruction
	// on this branch. It has no new user text to show in QueuedInputs.
	RetryQueued bool
	Turn        *Turn // Nil until this branch has admitted its first input.
}

// QueuedInput is a saved instruction waiting for admission. CommandID
// identifies it for withdrawal. MessageID survives promotion into history.
type QueuedInput struct {
	CommandID       id.ID
	CommandSeq      int64
	MessageID       id.ID
	ClientMessageID string
	BranchID        id.ID
	TargetTurnID    id.ID // Optional turn observed when the input was sent.
	Content         string
	CreatedAt       time.Time
}

// Turn describes a visible run. A running or stopping turn still holds
// the conversation's slot, even if its assistant answer is already saved.
type Turn struct {
	ID          id.ID
	BranchID    id.ID
	InputHeadID id.ID
	State       string
	Reason      string // Safe failure code supplied at settlement, if any.
	StartedAt   time.Time
	EndedAt     *time.Time
}

// Snapshot reads saved chat state without moving any read markers.
// A URL selection overrides the preference without changing any other tab.
func (c *Conversations) Snapshot(ctx context.Context, owner, conversation, selected id.ID) (ConversationSnapshot, error) {
	if owner.ValidatePrefix(id.PrefixUser) != nil || conversation.ValidatePrefix(id.PrefixConversation) != nil ||
		(!selected.IsNil() && selected.ValidatePrefix(id.PrefixBranch) != nil) {
		return ConversationSnapshot{}, ErrInvalidConversation
	}
	var snapshot ConversationSnapshot
	opts := &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
	err := Transaction(ctx, c.db, opts, func(tx DB) error {
		err := tx.QueryRowContext(ctx, conversationSummaries+" AND c.id = $2", owner, conversation).
			Scan(snapshot.Conversation.summaryFields()...)
		if err != nil {
			return conversationError(err)
		}
		if selected.IsNil() {
			selected = snapshot.Conversation.LastBranchID
		}
		if err := snapshot.readBranches(ctx, tx, owner, selected); err != nil {
			return err
		}
		snapshot.Messages, err = history(ctx, tx, snapshot.Branch)
		if err != nil {
			return err
		}
		// A concurrent admission deletes the pending row and appends its
		// message atomically. Read both sides in this same snapshot so
		// the instruction appears exactly once.
		if err := snapshot.readQueue(ctx, tx); err != nil {
			return err
		}
		return snapshot.readTurn(ctx, tx)
	})
	if err != nil {
		return ConversationSnapshot{}, err
	}
	return snapshot, nil
}

// readQueue returns withdrawable sends in command order and checks for a
// pending retry on this branch, including work awaiting workflow delivery.
func (s *ConversationSnapshot) readQueue(ctx context.Context, tx DB) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT cmd.command_id, p.command_seq, p.message_id, p.client_message_id,
		       p.branch_id, p.target_turn_id, p.content, p.created_at
		FROM pending_inputs p JOIN conversation_commands cmd USING (conversation_id, command_seq)
		WHERE p.conversation_id = $1 AND p.branch_id = $2 AND p.disposition = 'queued'
		ORDER BY p.command_seq`, s.Conversation.ID, s.Branch.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var in QueuedInput
		if err := rows.Scan(&in.CommandID, &in.CommandSeq, &in.MessageID, &in.ClientMessageID,
			&in.BranchID, &in.TargetTurnID, &in.Content, &in.CreatedAt); err != nil {
			return err
		}
		s.QueuedInputs = append(s.QueuedInputs, in)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Active work on any branch takes precedence over queued work in the
	// summary. Other statuses need no extra read for a pending retry.
	switch s.Conversation.Status {
	case "queued", "running", "stopping":
		return tx.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT FROM conversation_commands
			WHERE conversation_id = $1 AND `+queuedRetry+` AND target_ids->>'branchId' = $2)`,
			s.Conversation.ID, s.Branch.ID).Scan(&s.RetryQueued)
	}
	return nil
}

// readTurn prefers the active turn. Otherwise the most recent outcome
// remains available after a missed terminal notification or a reload.
func (s *ConversationSnapshot) readTurn(ctx context.Context, tx DB) error {
	var turn Turn
	err := tx.QueryRowContext(ctx, `
		SELECT id, branch_id, input_head_id, state, COALESCE(reason, ''), started_at, ended_at
		FROM turns WHERE conversation_id = $1 AND branch_id = $2
		ORDER BY (state IN ('running', 'stopping')) DESC, started_at DESC, id DESC LIMIT 1`,
		s.Conversation.ID, s.Branch.ID).Scan(&turn.ID, &turn.BranchID, &turn.InputHeadID,
		&turn.State, &turn.Reason, &turn.StartedAt, &turn.EndedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	s.Turn = &turn
	return nil
}

// Only read branches after checking the live conversation in this transaction.
const branchHeads = `
	SELECT b.id, b.conversation_id, b.forked_from_id, b.fork_point_message_id,
	       b.head_message_id, b.revision, b.last_event_seq, COALESCE(v.seen_through, 0)
	FROM branches b LEFT JOIN branch_views v ON v.user_id = $1
		AND v.conversation_id = b.conversation_id AND v.branch_id = b.id
	WHERE b.conversation_id = $2`

func (b *Branch) fields() []any {
	return []any{&b.ID, &b.ConversationID, &b.ForkedFromID, &b.ForkPointMessageID,
		&b.HeadMessageID, &b.Revision, &b.LastEventSeq, &b.SeenThrough}
}

func (s *ConversationSnapshot) readBranches(ctx context.Context, tx DB, owner, selected id.ID) error {
	rows, err := tx.QueryContext(ctx, branchHeads+" ORDER BY b.created_at, b.id", owner, s.Conversation.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var b Branch
		if err := rows.Scan(b.fields()...); err != nil {
			return err
		}
		s.Branches = append(s.Branches, b)
		if b.ID == selected {
			s.Branch = b
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if s.Branch.ID.IsNil() {
		return ErrConversationNotFound
	}
	return nil
}

// Lock only after the owner and conversation in this transaction.
func lockBranch(ctx context.Context, tx DB, owner, conversation, branch id.ID) (Branch, error) {
	var b Branch
	err := tx.QueryRowContext(ctx, branchHeads+" AND b.id = $3 FOR UPDATE OF b", owner, conversation, branch).
		Scan(b.fields()...)
	return b, conversationError(err)
}

func (c *Conversations) withBranch(ctx context.Context, owner, conversation, branch id.ID, fn func(DB, Conversation, Branch) error) error {
	if branch.ValidatePrefix(id.PrefixBranch) != nil {
		return ErrInvalidConversation
	}
	return c.withConversation(ctx, owner, conversation, func(tx DB, current Conversation) error {
		b, err := lockBranch(ctx, tx, owner, conversation, branch)
		if err != nil {
			return err
		}
		return fn(tx, current, b)
	})
}

func (c *Conversations) SelectBranch(ctx context.Context, owner, conversation, branch id.ID) error {
	return c.withBranch(ctx, owner, conversation, branch, func(tx DB, _ Conversation, _ Branch) error {
		return saveBranch(ctx, tx, owner, conversation, branch, c.timestamp())
	})
}

// MarkSeen acknowledges saved changes on this branch. Live Redis cursors
// are independent of these read markers.
func (c *Conversations) MarkSeen(ctx context.Context, owner, conversation, branch id.ID, through int64) (int64, error) {
	if through < 0 {
		return 0, ErrInvalidConversation
	}
	var seen int64
	err := c.withBranch(ctx, owner, conversation, branch, func(tx DB, current Conversation, b Branch) error {
		return tx.QueryRowContext(ctx, `
			INSERT INTO branch_views (user_id, conversation_id, branch_id, seen_through, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $5)
			ON CONFLICT (user_id, conversation_id, branch_id) DO UPDATE
			SET seen_through = GREATEST(branch_views.seen_through, excluded.seen_through),
			    updated_at = excluded.updated_at
			RETURNING seen_through`, owner, conversation, branch, min(through, b.LastEventSeq, current.EventSeq), c.timestamp()).Scan(&seen)
	})
	if err != nil {
		return 0, err
	}
	return seen, nil
}

// BranchConflict carries the current head only after checking ownership.
type BranchConflict struct {
	HeadMessageID id.ID
	Revision      int64
}

func (e *BranchConflict) Error() string { return "stale branch head, revision or fork point" }
func (e *BranchConflict) Unwrap() error { return ErrConversationConflict }

func (b Branch) conflict() error {
	return &BranchConflict{HeadMessageID: b.HeadMessageID, Revision: b.Revision}
}

func (c *Conversations) changeHistory(ctx context.Context, owner id.ID, expected Branch, fn func(DB, Conversation, Branch) error) error {
	if expected.Revision < 0 || (!expected.HeadMessageID.IsNil() && expected.HeadMessageID.ValidatePrefix(id.PrefixMessage) != nil) {
		return ErrInvalidConversation
	}
	return c.withBranch(ctx, owner, expected.ConversationID, expected.ID, func(tx DB, current Conversation, b Branch) error {
		if current.ArchivedAt != nil {
			return ErrArchived
		}
		if b.HeadMessageID != expected.HeadMessageID || b.Revision != expected.Revision {
			return b.conflict()
		}
		return fn(tx, current, b)
	})
}

// Fork creates a new head at an existing message on the source path, including
// an inherited ancestor. Neither the source branch nor the preference moves.
func (c *Conversations) Fork(ctx context.Context, owner id.ID, source Branch, at id.ID) (Branch, error) {
	if at.ValidatePrefix(id.PrefixMessage) != nil {
		return Branch{}, ErrInvalidConversation
	}
	var fork Branch
	err := c.changeHistory(ctx, owner, source, func(tx DB, current Conversation, b Branch) error {
		var ancestor bool
		err := tx.QueryRowContext(ctx, ancestry+`
			SELECT EXISTS (SELECT FROM ancestry WHERE id = $3)`, current.ID, b.HeadMessageID, at).Scan(&ancestor)
		if err != nil {
			return err
		}
		if !ancestor {
			return b.conflict()
		}
		fork, err = insertFork(ctx, tx, b, at, c.timestamp())
		return err
	})
	if err != nil {
		return Branch{}, err
	}
	return fork, nil
}

// insertFork shares the source's history through at without changing any
// viewer's selection. The caller must lock the source and verify ancestry.
func insertFork(ctx context.Context, tx DB, source Branch, at id.ID, now time.Time) (Branch, error) {
	fork := Branch{ID: id.New(id.PrefixBranch), ConversationID: source.ConversationID, ForkedFromID: source.ID,
		ForkPointMessageID: at, HeadMessageID: at}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO branches (id, conversation_id, forked_from_id, fork_point_message_id,
			head_message_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $4, $5, $5)`, fork.ID, source.ConversationID, source.ID, at, now)
	return fork, err
}
