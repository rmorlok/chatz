package database

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rmorlok/chatz/internal/id"
)

var (
	ErrInvalidConversation  = errors.New("invalid conversation input")
	ErrConversationNotFound = errors.New("conversation or branch not found")
	ErrConversationConflict = errors.New("conflicting conversation change")
	ErrArchived             = errors.New("conversation is archived")
)

type Conversations struct {
	db  *sql.DB
	now func() time.Time
}

func NewConversations(db *sql.DB, now func() time.Time) *Conversations {
	return &Conversations{db: db, now: now}
}

func (c *Conversations) timestamp() time.Time {
	return c.now().UTC().Truncate(time.Microsecond)
}

// Reject invalid PostgreSQL text before it can surface as a driver error.
func validConversationText(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func validCorrelationKey(s string) bool {
	return len(s) <= 256 && validConversationText(s)
}

func validManualTitle(title string) bool {
	return validConversationText(title) && utf8.RuneCountInString(title) <= 200
}

type CreatedConversation struct {
	ConversationID id.ID
	BranchID       id.ID
}

type Conversation struct {
	ID             id.ID
	Title          string
	TitleSource    string
	LastActivityAt time.Time
	ArchivedAt     *time.Time
	Revision       int64
	CommandSeq     int64
	EventSeq       int64
	ExecutionEpoch int64
	ActiveTurnID   id.ID
	LastBranchID   id.ID
}

type ConversationCursor struct {
	LastActivityAt time.Time
	ID             id.ID
}

// Serialize with revocation, but allow the same owner to write other chats.
// Callers must check enabled before admitting work or writing content.
func lockOwnerAccess(ctx context.Context, tx DB, owner id.ID) (enabled bool, epoch int64, err error) {
	if owner.ValidatePrefix(id.PrefixUser) != nil {
		return false, 0, ErrInvalidConversation
	}
	err = tx.QueryRowContext(ctx, `
		SELECT disabled_at IS NULL, access_epoch FROM users WHERE id = $1 FOR SHARE`, owner).Scan(&enabled, &epoch)
	return enabled, epoch, accessError(err)
}

func lockOwner(ctx context.Context, tx DB, owner id.ID) error {
	enabled, _, err := lockOwnerAccess(ctx, tx, owner)
	if err != nil {
		return err
	}
	if !enabled {
		return ErrAccessDenied
	}
	return nil
}

func conversationError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConversationNotFound
	}
	return err
}

// Create fingerprints the original, trimmed title (empty for untitled chats).
// Later renames and branch selections never change the creation receipt.
func (c *Conversations) Create(ctx context.Context, owner id.ID, key, title string) (CreatedConversation, error) {
	if !validCorrelationKey(key) {
		return CreatedConversation{}, ErrInvalidConversation
	}
	source := "initial"
	if title != "" {
		title = strings.TrimSpace(title)
		if !validManualTitle(title) {
			return CreatedConversation{}, ErrInvalidConversation
		}
		source = "manual"
	}
	fingerprint := sha256.Sum256([]byte(title))
	var result CreatedConversation
	err := Transaction(ctx, c.db, nil, func(tx DB) error {
		if err := lockOwner(ctx, tx, owner); err != nil {
			return err
		}
		now := c.timestamp()
		err := tx.QueryRowContext(ctx, `
			INSERT INTO conversations (id, owner_id, creation_key, creation_hash, title, title_source,
				last_activity_at, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $7, $7)
			ON CONFLICT (owner_id, creation_key) DO NOTHING RETURNING id`,
			id.New(id.PrefixConversation), owner, key, fingerprint[:], title, source, now).Scan(&result.ConversationID)
		if errors.Is(err, sql.ErrNoRows) {
			// A concurrent insert may have committed while we waited. Read
			// the winner in a fresh READ COMMITTED statement snapshot.
			var hash []byte
			err = tx.QueryRowContext(ctx, `
				SELECT c.id, b.id, c.creation_hash
				FROM conversations c JOIN branches b ON b.conversation_id = c.id
				WHERE c.owner_id = $1 AND c.creation_key = $2 AND c.deleted_at IS NULL
				  AND b.forked_from_id IS NULL FOR SHARE OF c`, owner, key).
				Scan(&result.ConversationID, &result.BranchID, &hash)
			if err != nil {
				return conversationError(err)
			}
			if !bytes.Equal(hash, fingerprint[:]) {
				return ErrConversationConflict
			}
			return nil
		}
		if err != nil {
			return err
		}
		result.BranchID = id.New(id.PrefixBranch)
		if _, err = tx.ExecContext(ctx, `
			INSERT INTO branches (id, conversation_id, created_at, updated_at)
			VALUES ($1, $2, $3, $3)`, result.BranchID, result.ConversationID, now); err != nil {
			return err
		}
		return saveBranch(ctx, tx, owner, result.ConversationID, result.BranchID, now)
	})
	if err != nil {
		return CreatedConversation{}, err
	}
	return result, nil
}

const liveConversations = `
	SELECT c.id, c.title, c.title_source, c.last_activity_at, c.archived_at,
	       c.revision, c.command_seq, c.event_seq, c.execution_epoch, c.active_turn_id, v.last_branch_id
	FROM conversations c
	JOIN users u ON u.id = c.owner_id
	JOIN conversation_views v ON v.user_id = c.owner_id AND v.conversation_id = c.id
	WHERE c.owner_id = $1 AND u.disabled_at IS NULL AND c.deleted_at IS NULL`

func (c *Conversation) fields() []any {
	return []any{&c.ID, &c.Title, &c.TitleSource, &c.LastActivityAt, &c.ArchivedAt, &c.Revision,
		&c.CommandSeq, &c.EventSeq, &c.ExecutionEpoch, &c.ActiveTurnID, &c.LastBranchID}
}

// List uses a strict tuple bound, including when multiple writes share a
// PostgreSQL timestamp. The next cursor is nil at the end of the list.
func (c *Conversations) List(ctx context.Context, owner id.ID, archived bool, after *ConversationCursor, limit int) ([]Conversation, *ConversationCursor, error) {
	if owner.ValidatePrefix(id.PrefixUser) != nil || limit < 1 || limit > 100 {
		return nil, nil, ErrInvalidConversation
	}
	query := liveConversations
	if archived {
		query += " AND c.archived_at IS NOT NULL"
	} else {
		query += " AND c.archived_at IS NULL"
	}
	args := []any{owner, limit + 1}
	if after != nil {
		if after.ID.ValidatePrefix(id.PrefixConversation) != nil || after.LastActivityAt.IsZero() {
			return nil, nil, ErrInvalidConversation
		}
		query += " AND (c.last_activity_at, c.id) < ($3, $4)"
		args = append(args, after.LastActivityAt, after.ID)
	}
	rows, err := c.db.QueryContext(ctx, query+" ORDER BY c.last_activity_at DESC, c.id DESC LIMIT $2", args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var page []Conversation
	for rows.Next() {
		if len(page) == limit {
			last := page[limit-1]
			return page, &ConversationCursor{last.LastActivityAt, last.ID}, nil
		}
		var item Conversation
		if err := rows.Scan(item.fields()...); err != nil {
			return nil, nil, err
		}
		page = append(page, item)
	}
	return page, nil, rows.Err()
}

// Lock only after the enabled owner in this transaction.
func lockConversation(ctx context.Context, tx DB, owner, conversation id.ID) (Conversation, error) {
	var current Conversation
	err := tx.QueryRowContext(ctx, liveConversations+" AND c.id = $2 FOR UPDATE OF c", owner, conversation).
		Scan(current.fields()...)
	return current, conversationError(err)
}

// withConversation locks a live conversation after the enabled owner.
// Archived histories remain readable and can still record view preferences.
func (c *Conversations) withConversation(ctx context.Context, owner, conversation id.ID, fn func(DB, Conversation) error) error {
	if conversation.ValidatePrefix(id.PrefixConversation) != nil {
		return ErrInvalidConversation
	}
	return Transaction(ctx, c.db, nil, func(tx DB) error {
		if err := lockOwner(ctx, tx, owner); err != nil {
			return err
		}
		current, err := lockConversation(ctx, tx, owner, conversation)
		if err != nil {
			return err
		}
		return fn(tx, current)
	})
}

func (c *Conversations) Rename(ctx context.Context, owner, conversation id.ID, revision int64, title string) error {
	title = strings.TrimSpace(title)
	if !validManualTitle(title) || revision < 0 {
		return ErrInvalidConversation
	}
	return c.withConversation(ctx, owner, conversation, func(tx DB, current Conversation) error {
		if revision != current.Revision {
			return ErrConversationConflict
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE conversations SET title = $2, title_source = 'manual',
				revision = revision + 1, updated_at = $3 WHERE id = $1`, conversation, title, c.timestamp())
		return err
	})
}

func saveBranch(ctx context.Context, tx DB, owner, conversation, branch id.ID, now time.Time) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO conversation_views (user_id, conversation_id, last_branch_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $4)
		ON CONFLICT (user_id, conversation_id) DO UPDATE
		SET last_branch_id = excluded.last_branch_id, updated_at = excluded.updated_at`, owner, conversation, branch, now)
	return err
}
