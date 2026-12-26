package database

import (
	"context"
	"database/sql"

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

type ConversationSnapshot struct {
	Conversation Conversation
	Branches     []Branch
	Branch       Branch
	Messages     []Message
}

// Snapshot returns all branch heads and the selected history at one event cursor.
// A URL selection overrides the preference without changing any other tab.
func (c *Conversations) Snapshot(ctx context.Context, owner, conversation, selected id.ID) (ConversationSnapshot, error) {
	if owner.ValidatePrefix(id.PrefixUser) != nil || conversation.ValidatePrefix(id.PrefixConversation) != nil ||
		(!selected.IsNil() && selected.ValidatePrefix(id.PrefixBranch) != nil) {
		return ConversationSnapshot{}, ErrInvalidConversation
	}
	var snapshot ConversationSnapshot
	opts := &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
	err := Transaction(ctx, c.db, opts, func(tx DB) error {
		err := tx.QueryRowContext(ctx, liveConversations+" AND c.id = $2", owner, conversation).
			Scan(snapshot.Conversation.fields()...)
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
		return err
	})
	if err != nil {
		return ConversationSnapshot{}, err
	}
	return snapshot, nil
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

// MarkSeen acknowledges explicit views only. The event writer must advance
// last_event_seq in the same transaction as the durable event.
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
		fork = Branch{ID: id.New(id.PrefixBranch), ConversationID: current.ID, ForkedFromID: b.ID,
			ForkPointMessageID: at, HeadMessageID: at}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO branches (id, conversation_id, forked_from_id, fork_point_message_id,
				head_message_id, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $4, $5, $5)`, fork.ID, current.ID, b.ID, at, c.timestamp())
		return err
	})
	if err != nil {
		return Branch{}, err
	}
	return fork, nil
}
