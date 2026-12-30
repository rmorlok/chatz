package database

import (
	"context"

	"github.com/rmorlok/chatz/internal/id"
)

// ModelMessage is the part of a committed message that can enter the agent's
// input policy. Disposition lets that policy distinguish a stopped answer
// from a failed attempt without exposing client IDs or provider metadata.
type ModelMessage struct {
	// TurnID groups adjacent instructions locally. Never forward it to a provider.
	TurnID                     id.ID
	Role, Disposition, Content string
}

// ModelHistory contains the newest ancestors in chronological order, ending
// at the turn's expected head. Omitted means the oldest returned message
// still has a parent. The agent can then drop any incomplete leading exchange
// and tell the user that some context was left out.
type ModelHistory struct {
	Messages []ModelMessage
	Omitted  bool
}

// ModelHistory reads at most maxMessages for a running turn. Recheck access,
// epochs, branch head and turn ownership together. The transaction ends before
// the caller builds the prompt or makes any provider requests.
func (c *Conversations) ModelHistory(
	ctx context.Context,
	scope TurnScope,
	maxMessages int,
) (ModelHistory, error) {
	if scope.TurnID.IsNil() || scope.ExpectedHeadID.IsNil() || maxMessages < 1 {
		return ModelHistory{}, ErrInvalidConversation
	}

	var result ModelHistory
	err := c.withTurn(ctx, scope, func(tx DB, _ Conversation, branch Branch) error {
		// Bound the walk itself so even a long transcript visits at most
		// maxMessages rows. Following parents across origin branches includes
		// the shared prefix of a fork and excludes answers on sibling paths.
		rows, err := tx.QueryContext(ctx, `
			WITH RECURSIVE recent AS (
				SELECT parent_id, turn_id, role, disposition, content, 1 AS depth
				FROM messages WHERE conversation_id = $1 AND id = $2
				UNION ALL
				SELECT m.parent_id, m.turn_id, m.role, m.disposition, m.content, r.depth + 1
				FROM recent r JOIN messages m ON m.id = r.parent_id
				WHERE m.conversation_id = $1 AND r.depth < $3
			)
			SELECT turn_id, role, disposition, content, parent_id IS NOT NULL
			FROM recent ORDER BY depth DESC`, branch.ConversationID, branch.HeadMessageID, maxMessages)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var message ModelMessage
			var hasParent bool
			if err := rows.Scan(&message.TurnID, &message.Role, &message.Disposition, &message.Content, &hasParent); err != nil {
				return err
			}
			if len(result.Messages) == 0 {
				result.Omitted = hasParent
			}
			result.Messages = append(result.Messages, message)
		}
		return rows.Err()
	})
	if err != nil {
		return ModelHistory{}, err
	}
	return result, nil
}
