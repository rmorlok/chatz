package database

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/rmorlok/chatz/internal/id"
)

// NewMessage carries the reserved message ID. Only the repository assigns
// the conversation, origin branch and parent of the committed message.
type NewMessage struct {
	ID               id.ID
	Role             string
	Content          string
	Disposition      string
	SourceResponseID id.ID
	ClientMessageID  *string
	TurnID           id.ID
}

type Message struct {
	NewMessage
	ConversationID id.ID
	OriginBranchID id.ID
	ParentID       id.ID
	CreatedAt      time.Time
}

func (*Message) cols() []string {
	return []string{"id", "conversation_id", "origin_branch_id", "parent_id", "role", "content",
		"disposition", "source_response_id", "client_message_id", "created_at", "turn_id"}
}

func (m *Message) fields() []any {
	return []any{&m.ID, &m.ConversationID, &m.OriginBranchID, &m.ParentID, &m.Role, &m.Content,
		&m.Disposition, &m.SourceResponseID, &m.ClientMessageID, &m.CreatedAt, &m.TurnID}
}

func (m *Message) values() []any {
	return []any{m.ID, m.ConversationID, m.OriginBranchID, m.ParentID, m.Role, m.Content,
		m.Disposition, m.SourceResponseID, m.ClientMessageID, m.CreatedAt, m.TurnID}
}

// Follow parent links, not origin_branch_id or timestamps. A fork shares the
// entire prefix with its source and stores only its own new messages.
const ancestry = `
	WITH RECURSIVE ancestry (id, parent_id, depth) AS (
		SELECT id, parent_id, 0 FROM messages WHERE conversation_id = $1 AND id = $2
		UNION ALL
		SELECT m.id, m.parent_id, a.depth + 1
		FROM messages m JOIN ancestry a ON m.id = a.parent_id
		WHERE m.conversation_id = $1
	)`

func history(ctx context.Context, tx DB, branch Branch) ([]Message, error) {
	if branch.HeadMessageID.IsNil() {
		return nil, nil
	}
	var m Message
	query := ancestry + " SELECT m." + strings.Join(m.cols(), ", m.") + `
		FROM ancestry a JOIN messages m ON m.id = a.id
		WHERE m.conversation_id = $1 ORDER BY a.depth DESC`
	rows, err := tx.QueryContext(ctx, query, branch.ConversationID, branch.HeadMessageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Message
	for rows.Next() {
		var next Message
		if err := rows.Scan(next.fields()...); err != nil {
			return nil, err
		}
		result = append(result, next)
	}
	return result, rows.Err()
}

func (m NewMessage) valid() bool {
	return m.ID.ValidatePrefix(id.PrefixMessage) == nil &&
		(m.Role == "user" || m.Role == "assistant") &&
		validConversationText(m.Content) && validConversationText(m.Disposition) &&
		(m.TurnID.IsNil() || m.TurnID.ValidatePrefix(id.PrefixTurn) == nil) &&
		(m.SourceResponseID.IsNil() || (m.Role == "assistant" && !m.TurnID.IsNil() &&
			m.SourceResponseID.ValidatePrefix(id.PrefixResponse) == nil)) &&
		(m.ClientMessageID == nil || validCorrelationKey(*m.ClientMessageID))
}

// Append advances idle history only. Execution-linked messages must pass
// through withExecution and appendMessage in the same transaction.
func (c *Conversations) Append(ctx context.Context, owner id.ID, expected Branch, input NewMessage) (Branch, error) {
	if !input.TurnID.IsNil() || !input.SourceResponseID.IsNil() || !input.valid() {
		return Branch{}, ErrInvalidConversation
	}
	var result Branch
	err := c.changeHistory(ctx, owner, expected, func(tx DB, current Conversation, b Branch) error {
		if !current.ActiveTurnID.IsNil() {
			return ErrConversationConflict
		}
		var err error
		result, err = appendMessage(ctx, tx, current, b, input, c.timestamp())
		return err
	})
	if err != nil {
		return Branch{}, err
	}
	return result, nil
}

// The owner, conversation and branch must already be locked by the caller.
func appendMessage(ctx context.Context, tx DB, current Conversation, b Branch, input NewMessage, now time.Time) (Branch, error) {
	if current.ActiveTurnID != input.TurnID {
		return Branch{}, ErrStaleExecution
	}
	if !input.TurnID.IsNil() && !input.valid() {
		return Branch{}, ErrInvalidConversation
	}
	m := Message{NewMessage: input, ConversationID: current.ID, OriginBranchID: b.ID, ParentID: b.HeadMessageID, CreatedAt: now}
	if err := insert(ctx, tx, "messages", &m); err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return Branch{}, ErrConversationConflict
		}
		return Branch{}, err
	}
	err := tx.QueryRowContext(ctx, `
		UPDATE branches SET head_message_id = $3, revision = revision + 1, updated_at = $4
		WHERE conversation_id = $1 AND id = $2 AND head_message_id IS NOT DISTINCT FROM $5 AND revision = $6
		RETURNING head_message_id, revision`, current.ID, b.ID, m.ID, now, b.HeadMessageID, b.Revision).
		Scan(&b.HeadMessageID, &b.Revision)
	if err != nil {
		return Branch{}, err
	}
	if current.TitleSource == "initial" && input.Role == "user" {
		if title := promptTitle(input.Content); title != "" {
			current.Title, current.TitleSource = title, "prompt"
		}
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE conversations SET title = $2, title_source = $3, revision = revision + 1,
			last_activity_at = GREATEST(last_activity_at, $4), updated_at = $4
		WHERE id = $1`, current.ID, current.Title, current.TitleSource, now)
	return b, err
}
