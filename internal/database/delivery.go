package database

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/rmorlok/chatz/internal/id"
)

// CommandLease covers the committed prefix through one command. Only the
// high-water row needs a lease, even when many commands are waiting.
type CommandLease struct {
	ConversationID id.ID
	Through        int64
	until          time.Time
}

// LeaseCommands claims one due conversation without holding a transaction
// open during the Temporal call. A newer command is immediately eligible,
// even while a previous relay is still sending its hint.
//
// A send in the conversation's history distinguishes a used chat from an
// empty one. Keep closed chats eligible for suspension or terminal cleanup.
// Only reconciliation can authorize starting work.
func (c *Conversations) LeaseCommands(ctx context.Context) (*CommandLease, error) {
	now := c.timestamp()
	lease := &CommandLease{until: now.Add(15 * time.Second)}
	err := c.db.QueryRowContext(ctx, `
		WITH due AS (
			SELECT cmd.conversation_id, cmd.command_seq
			FROM conversation_commands cmd
			JOIN conversations c ON c.id = cmd.conversation_id AND c.command_seq = cmd.command_seq
			WHERE cmd.applied_at IS NULL AND cmd.command_seq > c.applied_through
				AND cmd.next_delivery_at <= $1 AND (cmd.lease_until IS NULL OR cmd.lease_until <= $1)
				AND EXISTS (SELECT FROM conversation_commands s
					WHERE s.conversation_id = c.id AND s.command_seq <= c.command_seq AND s.kind = 'send')
			ORDER BY cmd.next_delivery_at, cmd.conversation_id
			LIMIT 1 FOR UPDATE OF cmd SKIP LOCKED
		)
		UPDATE conversation_commands cmd SET lease_until = $2
		FROM due WHERE cmd.conversation_id = due.conversation_id AND cmd.command_seq = due.command_seq
		RETURNING cmd.conversation_id, cmd.command_seq`, now, lease.until).
		Scan(&lease.ConversationID, &lease.Through)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return lease, nil
}

// FinishDelivery changes only the retry schedule. A successful wake-up gets
// a longer grace period for application. On failure double the last delay,
// bounded to 1–30 seconds. A delayed reply cannot release a newer lease.
func (c *Conversations) FinishDelivery(ctx context.Context, lease CommandLease, delivered bool) error {
	_, err := c.db.ExecContext(ctx, `
		UPDATE conversation_commands SET lease_until = NULL, updated_at = $4,
			next_delivery_at = $4 + CASE WHEN $5 THEN interval '1 minute'
				ELSE LEAST(interval '30 seconds', GREATEST(interval '1 second',
					(next_delivery_at - updated_at) * 2)) END
		WHERE conversation_id = $1 AND command_seq = $2 AND lease_until = $3
			AND lease_until > $4 AND applied_at IS NULL`,
		lease.ConversationID, lease.Through, lease.until, c.timestamp(), delivered)
	return err
}
