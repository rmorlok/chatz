package coordinator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/rmorlok/chatz/internal/agent"
	"github.com/rmorlok/chatz/internal/answer"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/relay"
)

// throttled simulates an adapter translating a rate-limit response.
type throttled time.Duration

// Error includes a diagnostic that must stay out of history.
func (throttled) Error() string { return "private provider response" }

// RetryAfter reports the provider-specified delay.
func (d throttled) RetryAfter() time.Duration { return time.Duration(d) }

// TestModelError checks both the server's retry instructions and the
// sanitized reason that may eventually be recorded on a failed turn.
func TestModelError(t *testing.T) {
	for _, tc := range []struct {
		cause  error
		retry  bool
		delay  time.Duration
		reason string
	}{
		{agent.ErrInvalidCredentials, false, 0, "invalid_credentials"},
		{agent.ErrUnsupportedModel, false, 0, "unsupported_model"},
		{agent.ErrInputTooLarge, false, 0, "input_too_large"},
		{answer.ErrEmptyResponse, false, 0, "empty_response"},
		{context.DeadlineExceeded, true, 0, "generation_failed"},
		{throttled(-1), true, 0, "generation_failed"},
		{throttled(30 * time.Second), true, 30 * time.Second, "generation_failed"},
		{throttled(stepBudget), false, 0, "generation_failed"},
	} {
		// Wrapping must preserve the classification without exposing a
		// credential, message body or the underlying error as a cause.
		err := modelError(errors.Join(tc.cause, errors.New("private credential")))
		failure := temporal.GetDefaultFailureConverter().ErrorToFailure(err)
		require.NotContains(t, failure.String(), "private")
		require.Nil(t, failure.Cause)
		require.Equal(t, tc.reason, failureReason(err))
		info := failure.GetApplicationFailureInfo()
		require.NotNil(t, info)
		require.Equal(t, !tc.retry, info.GetNonRetryable())
		require.Equal(t, tc.delay, info.GetNextRetryDelay().AsDuration())
	}
}

// TestModelFailure drives real activities with Temporal's virtual clock.
// The first provider fails after a preview. Only transient failures may
// start a replacement generation, and both paths end a single run.
func TestModelFailure(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		cause                   error
		calls                   int
		state, reason, terminal string
	}{
		{"credentials", agent.ErrInvalidCredentials, 1, "failed", "invalid_credentials", "RUN_ERROR"},
		{"transient", throttled(4 * time.Second), 2, "complete", "", "RUN_FINISHED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := dbtest.New(t)
			store := database.NewConversations(db, time.Now)
			_, chat, _ := queuePrompt(t, db, store)
			model := agent.NewScripted(
				agent.Script{Chunks: []agent.Chunk{{Text: "dropped"}}, Err: errors.Join(tc.cause, errors.New("private provider details"))},
				agent.Script{Chunks: []agent.Chunk{{Text: "recovered"}}},
			)
			sink := &attemptPreviews{}
			a := &activities{store: store, model: model, publisher: sink}

			// Admit the turn, then let the workflow recover it. Request
			// rollover so the test ends the moment the slot is released.
			in := relay.Input{ConversationID: chat.ConversationID}
			plan, err := a.Reconcile(ctx, reconcileRequest{Input: in})
			require.NoError(t, err)
			require.NotNil(t, plan.Next)
			in.AgentVersion = plan.AgentVersion
			started, err := a.Start(ctx, *plan.Next)
			require.NoError(t, err)
			require.True(t, started)
			env := workflowEnv(chat.ConversationID)
			env.SetContinueAsNewSuggested(true)
			env.RegisterActivityWithOptions(a.Reconcile, activity.RegisterOptions{Name: reconcileName})
			env.RegisterActivityWithOptions(a.Generate, activity.RegisterOptions{Name: generateName})
			env.RegisterActivityWithOptions(a.Settle, activity.RegisterOptions{Name: settleName})
			env.ExecuteWorkflow(relay.WorkflowName, in)
			var rollover *workflow.ContinueAsNewError
			require.ErrorAs(t, env.GetWorkflowError(), &rollover)

			// The saved turn reflects the final outcome. The discarded
			// prefix is never a message, even after a successful retry.
			require.Equal(t, tc.calls, model.Calls())
			var state, reason, text string
			require.NoError(t, db.QueryRowContext(ctx, `SELECT state, COALESCE(reason, ''),
				COALESCE((SELECT content FROM messages WHERE role = 'assistant'), '') FROM turns`).Scan(&state, &reason, &text))
			require.Equal(t, tc.state, state)
			require.Equal(t, tc.reason, reason)
			if tc.state == "complete" {
				require.Equal(t, "recovered", text)
			} else {
				require.Empty(t, text)
			}

			// Retry only the span. Announce the terminal state after
			// settlement, with a refresh for clients that missed updates.
			events := []string{"INPUT_PROMOTED", "RUN_STARTED", "TURN_STATUS",
				"TEXT_MESSAGE_START", "TEXT_MESSAGE_CONTENT", "REFRESH"}
			if tc.calls == 2 {
				events = append(events, "TEXT_MESSAGE_START", "TEXT_MESSAGE_CONTENT", "TEXT_MESSAGE_END", "REFRESH")
			}
			require.Equal(t, append(events, tc.terminal, "REFRESH"), sink.events)

			// Redis uses schedule time and retry count to reject delayed
			// writers. The order stays fixed until a new attempt starts.
			require.Len(t, sink.drafts, tc.calls*2)
			for i := 0; i < len(sink.drafts); i += 2 {
				order := sink.drafts[i].AttemptOrder
				require.NotEmpty(t, order)
				require.Equal(t, order, sink.drafts[i+1].AttemptOrder)
				if i > 0 {
					require.Greater(t, order, sink.drafts[i-1].AttemptOrder)
				}
			}
		})
	}
}
