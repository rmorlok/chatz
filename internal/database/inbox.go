package database

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/rmorlok/chatz/internal/id"
)

const commandPageSize = 32

// applyCommands records the outcome of the next consecutive page under the
// conversation lock and returns its last sequence. The API already changed
// the queue when it accepted each send, retry or withdrawal. Check those effects
// against the receipts without reading prompts into the workflow.
//
// A malformed command gets a recorded rejection so later commands can
// proceed. A missing sequence leaves us unable to account for the whole
// page, so the caller rolls back and leaves the cursor unchanged.
func applyCommands(ctx context.Context, tx DB, conversation id.ID, appliedThrough, commandSeq int64, now time.Time) (int64, error) {
	if appliedThrough == commandSeq {
		return appliedThrough, nil
	}
	end := appliedThrough + min(commandSeq-appliedThrough, commandPageSize)
	var through int64
	err := tx.QueryRowContext(ctx, `
		WITH page AS (
			SELECT c.command_seq, CASE
				WHEN c.kind = 'send' AND c.disposition = 'cancelled' AND p.message_id IS NULL THEN 'cancelled'
				WHEN c.kind = 'send' AND c.disposition = 'pending' AND p.disposition = 'queued'
					AND c.target_ids->>'messageId' = p.message_id
					AND c.target_ids->>'branchId' = p.branch_id
					AND c.target_ids->>'turnId' IS NOT DISTINCT FROM p.target_turn_id
					AND c.receipt @> jsonb_build_object('messageId', p.message_id,
						'commandId', c.command_id, 'commandSeq', c.command_seq::text) THEN 'queued'
				WHEN c.kind = 'retry' AND c.disposition = 'pending' AND p.message_id IS NULL
					AND c.target_ids->>'turnId' ~ '^trn_[0-9A-Za-z]{16}$'
					AND c.receipt @> jsonb_build_object('turnId', c.target_ids->>'turnId',
						'branchId', c.target_ids->>'branchId', 'commandId', c.command_id,
						'commandSeq', c.command_seq::text)
					AND EXISTS (SELECT FROM branches b JOIN turns original USING (conversation_id)
						WHERE b.conversation_id = c.conversation_id AND b.id = c.target_ids->>'branchId'
						AND b.head_message_id = c.target_ids->>'inputHeadId'
						AND original.id = c.target_ids->>'sourceTurnId'
						AND original.state NOT IN ('running', 'stopping')) THEN 'queued'
				WHEN c.kind = 'cancel' AND c.disposition = 'pending' AND c.receipt = '{}' AND p.message_id IS NULL
					AND target.kind = 'send' AND target.disposition = 'cancelled'
					AND target.command_seq < c.command_seq
					AND target.target_ids->>'messageId' = c.target_ids->>'messageId' THEN 'applied'
				ELSE 'rejected'
			END AS disposition
			FROM conversation_commands c
			LEFT JOIN pending_inputs p USING (conversation_id, command_seq)
			LEFT JOIN conversation_commands target ON target.conversation_id = c.conversation_id
				AND target.command_id = c.target_ids->>'commandId'
			WHERE c.conversation_id = $1 AND c.command_seq > $2 AND c.command_seq <= $3
				AND c.applied_at IS NULL
		), applied AS (
			UPDATE conversation_commands c
			SET disposition = page.disposition, applied_at = $4, updated_at = $4, lease_until = NULL
			FROM page WHERE c.conversation_id = $1 AND c.command_seq = page.command_seq
			RETURNING c.command_seq, c.disposition
		), rejected AS (
			DELETE FROM pending_inputs p USING applied a
			WHERE p.conversation_id = $1 AND p.command_seq = a.command_seq AND a.disposition = 'rejected'
		)
		UPDATE conversations SET applied_through = $3
		WHERE id = $1 AND applied_through = $2 AND (SELECT count(*) FROM applied) = $3 - $2
		RETURNING applied_through`, conversation, appliedThrough, end, now).Scan(&through)
	if errors.Is(err, sql.ErrNoRows) {
		// A missing sequence is a broken inbox, not a rejectable command.
		// Abort the transaction so even a partial page remains unacknowledged.
		return appliedThrough, errors.New("conversation inbox is not contiguous")
	}
	if err != nil {
		return appliedThrough, err
	}
	return through, nil
}
