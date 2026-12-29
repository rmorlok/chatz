package database

import (
	"context"
	"database/sql"
	"errors"

	"github.com/rmorlok/chatz/internal/id"
)

// CoordinatorState is safe to record in Temporal. Limit the ready queue to
// its first entry. The rest can always be recovered in command order.
type CoordinatorState struct {
	Through                  int64
	More, Suspended, Deleted bool
	Next                     *TurnPlan
	Active                   *ActiveTurn
}

// TurnPlan reserves both IDs in an activity result before promotion. ParentID
// is the branch head before admission. The input becomes the answer's parent.
type TurnPlan struct {
	Segment      AssistantSegment
	ParentID     id.ID `json:",omitempty"`
	Seq, Through int64
}

type ActiveTurn struct {
	Segment         AssistantSegment
	Stopping, Saved bool
}

type coordinatorLock struct {
	owner, conversation         id.ID
	accessEpoch, executionEpoch int64
	applied, commands           int64
	suspended, deleted          bool
}

// The workflow only knows the conversation ID. Discover and lock its owner
// first, then lock the conversation, including tombstones for finalization.
func lockCoordinator(ctx context.Context, tx DB, conversation id.ID) (coordinatorLock, error) {
	l := coordinatorLock{conversation: conversation}
	err := tx.QueryRowContext(ctx, `
		SELECT u.id, u.access_epoch, u.disabled_at IS NOT NULL
		FROM users u JOIN conversations c ON c.owner_id = u.id
		WHERE c.id = $1 FOR SHARE OF u`, conversation).Scan(&l.owner, &l.accessEpoch, &l.suspended)
	if err != nil {
		return l, err
	}
	var archived bool
	err = tx.QueryRowContext(ctx, `
		SELECT applied_through, command_seq, execution_epoch, archived_at IS NOT NULL, deleted_at IS NOT NULL
		FROM conversations WHERE owner_id = $1 AND id = $2 FOR UPDATE`, l.owner, conversation).
		Scan(&l.applied, &l.commands, &l.executionEpoch, &archived, &l.deleted)
	l.suspended = l.suspended || archived
	return l, err
}

// Reconcile reads the durable cursor on every attempt. An acknowledgement
// lost after COMMIT must neither reapply a page nor lose a queued input.
func (c *Conversations) Reconcile(ctx context.Context, conversation id.ID, running *AssistantSegment) (CoordinatorState, error) {
	var result CoordinatorState
	err := Transaction(ctx, c.db, nil, func(tx DB) error {
		l, err := lockCoordinator(ctx, tx, conversation)
		if errors.Is(err, sql.ErrNoRows) {
			result.Deleted = true
			return nil
		}
		if err != nil {
			return err
		}
		result.Suspended, result.Deleted = l.suspended, l.deleted
		result.Through, err = applyCommands(ctx, tx, conversation, l.applied, l.commands, c.timestamp())
		if err != nil {
			return err
		}
		result.More = result.Through < l.commands
		result.Active, err = l.active(ctx, tx, running)
		if err != nil || result.Active != nil || result.More || l.suspended || l.deleted {
			return err
		}

		plan := &TurnPlan{Through: result.Through}
		var branch, input id.ID
		err = tx.QueryRowContext(ctx, nextInput, conversation).
			Scan(&plan.Seq, &branch, &input, &plan.ParentID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		plan.Segment = AssistantSegment{TurnScope: TurnScope{
			OwnerID: l.owner, ConversationID: conversation, BranchID: branch, ExpectedHeadID: input,
			TurnID: id.New(id.PrefixTurn), OwnerAccessEpoch: l.accessEpoch, ExecutionEpoch: l.executionEpoch,
		}, MessageID: id.New(id.PrefixMessage)}
		result.Next = plan
		return nil
	})
	return result, err
}

const nextInput = `
	SELECT p.command_seq, p.branch_id, p.message_id, b.head_message_id
	FROM pending_inputs p JOIN conversation_commands cmd USING (conversation_id, command_seq)
	JOIN branches b ON b.conversation_id = p.conversation_id AND b.id = p.branch_id
	WHERE p.conversation_id = $1 AND p.disposition = 'queued' AND cmd.disposition = 'queued'
	ORDER BY p.command_seq LIMIT 1`

// Restore an open turn from its promoted input and any saved answer. An
// in-flight activity keeps its original epochs and message reservation.
func (l coordinatorLock) active(ctx context.Context, tx DB, running *AssistantSegment) (*ActiveTurn, error) {
	var turn, branch, input, head id.ID
	var stopping, saved bool
	err := tx.QueryRowContext(ctx, `
		SELECT t.id, t.branch_id, t.input_head_id, b.head_message_id, t.state = 'stopping',
			COALESCE(m.turn_id = t.id AND m.parent_id = t.input_head_id
				AND m.role = 'assistant' AND m.disposition = 'complete', false)
		FROM turns t JOIN branches b ON b.conversation_id = t.conversation_id AND b.id = t.branch_id
		LEFT JOIN messages m ON m.conversation_id = t.conversation_id AND m.id = b.head_message_id
		WHERE t.conversation_id = $1 AND t.state IN ('running','stopping')`, l.conversation).
		Scan(&turn, &branch, &input, &head, &stopping, &saved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s := AssistantSegment{TurnScope: TurnScope{OwnerID: l.owner, ConversationID: l.conversation,
		BranchID: branch, ExpectedHeadID: input, TurnID: turn,
		OwnerAccessEpoch: l.accessEpoch, ExecutionEpoch: l.executionEpoch}}
	if running != nil && running.TurnID == turn {
		stopping = stopping || running.TurnScope != s.TurnScope
		s.MessageID = running.MessageID
	}
	if saved {
		s.MessageID = head
	} else if s.MessageID.IsNil() {
		// A replacement workflow has no previous run's activity result.
		s.MessageID = id.New(id.PrefixMessage)
	}
	stopping = stopping || l.suspended || l.deleted || (!saved && head != input)
	return &ActiveTurn{Segment: s, Saved: saved, Stopping: stopping}, nil
}
