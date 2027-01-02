package database

import (
	"context"
	"database/sql"
	"errors"

	"github.com/rmorlok/chatz/internal/id"
)

// CoordinatorState is the snapshot returned to Temporal after processing
// one page of commands. Through is the last sequence with a recorded
// disposition. More means another page remains. Suspended blocks new work
// until access is restored, while Deleted lets the workflow exit after
// closing any active turn.
//
// Active and Next are mutually exclusive. Only the first eligible input
// crosses into workflow history. The rest stay queued in command order.
type CoordinatorState struct {
	Through                  int64
	More, Suspended, Deleted bool
	Next                     *TurnPlan
	Active                   *ActiveTurn
}

// TurnPlan describes the next turn on a branch. ParentID is the current
// head. A send promotes a new user message (Segment.ExpectedHeadID) onto
// it. An explicit retry already has that input at the head. Both reserve
// a new assistant message ID for Generate.
//
// Seq identifies the command to admit. Through includes all commands considered
// when choosing it, including any later sends or withdrawals.
type TurnPlan struct {
	Segment      AssistantSegment
	ParentID     id.ID `json:",omitempty"`
	Retry        bool  `json:",omitempty"` // Absent in older Temporal histories.
	Seq, Through int64
}

// ActiveTurn identifies the turn occupying the conversation's single slot.
// Saved means its answer is already the branch head. Stopping means the
// workflow must stop generation, including when access or the head changed.
// In either case the slot remains occupied until SettleTurn closes it.
type ActiveTurn struct {
	Segment         AssistantSegment
	Stopping, Saved bool
}

// coordinatorLock holds the state read under the owner and conversation
// locks for one transaction. The epochs are version counters that let an
// activity detect changes to user access or conversation execution rights
// since its work was authorized.
type coordinatorLock struct {
	owner, conversation         id.ID
	accessEpoch, executionEpoch int64
	applied, commands           int64
	suspended, deleted          bool
}

// lockCoordinator discovers the owner from the conversation ID and locks
// the owner first, following the same lock order as user requests. Include
// soft-deleted conversations so the workflow can finish closing a turn.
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

// Reconcile applies a page of commands and checks for existing work before
// proposing a turn. The command effects and cursor commit together. A retry
// can read the next page or rediscover the same queued input after a lost
// reply. The input remains withdrawable until StartTurn commits.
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
		// Report an existing turn even when more commands remain or access
		// has closed. The workflow may need to cancel an in-flight step now.
		result.Active, err = l.active(ctx, tx, running)
		if err != nil || result.Active != nil || result.More || l.suspended || l.deleted {
			return err
		}

		plan := &TurnPlan{Through: result.Through}
		var branch, input, turn id.ID
		err = tx.QueryRowContext(ctx, nextInput, conversation).
			Scan(&plan.Seq, &branch, &input, &plan.ParentID, &turn)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Only Retry has already promised the caller a turn ID. A send's
		// optional target turn instead identifies the run seen by its author.
		plan.Retry = !turn.IsNil()
		if !plan.Retry {
			turn = id.New(id.PrefixTurn)
		}
		plan.Segment = AssistantSegment{TurnScope: TurnScope{
			OwnerID: l.owner, ConversationID: conversation, BranchID: branch, ExpectedHeadID: input,
			TurnID: turn, OwnerAccessEpoch: l.accessEpoch, ExecutionEpoch: l.executionEpoch,
		}, MessageID: id.New(id.PrefixMessage)}
		result.Next = plan
		return nil
	})
	return result, err
}

// nextInput orders sends and explicit retries together across all branches.
// Retries reference immutable instructions, so they have no pending text.
// StartTurn repeats this selection under lock before admission.
const nextInput = `
	SELECT cmd.command_seq, b.id, COALESCE(p.message_id, cmd.target_ids->>'inputHeadId'),
	       b.head_message_id, CASE WHEN cmd.kind = 'retry' THEN cmd.target_ids->>'turnId' END
	FROM conversation_commands cmd
	LEFT JOIN pending_inputs p USING (conversation_id, command_seq)
	JOIN branches b ON b.conversation_id = cmd.conversation_id AND b.id = cmd.target_ids->>'branchId'
	WHERE cmd.conversation_id = $1 AND cmd.disposition = 'queued'
	  AND (cmd.kind = 'retry' OR (cmd.kind = 'send' AND p.disposition = 'queued'))
	ORDER BY cmd.command_seq LIMIT 1`

// active recovers an open turn from its input and the current branch head.
// Only a complete assistant message directly answering that input in this
// turn counts as saved. An unrelated head change invalidates generation.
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
		// Compare current authorization with the original reservation.
		// Reading newer epochs must never reauthorize an old model step.
		stopping = stopping || running.TurnScope != s.TurnScope
		s.MessageID = running.MessageID
	}
	if saved {
		s.MessageID = head
	} else if s.MessageID.IsNil() {
		// A replacement run has neither a saved answer nor the original
		// reservation. It can reserve a new answer for the same input.
		s.MessageID = id.New(id.PrefixMessage)
	}
	stopping = stopping || l.suspended || l.deleted || (!saved && head != input)
	return &ActiveTurn{Segment: s, Saved: saved, Stopping: stopping}, nil
}
