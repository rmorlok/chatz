package coordinator

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/rmorlok/chatz/internal/agent"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/relay"
)

func workflowEnv(conversation id.ID) *testsuite.TestWorkflowEnvironment {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: "conversation/" + conversation.String()})
	env.RegisterWorkflowWithOptions(Conversation, workflow.RegisterOptions{Name: relay.WorkflowName})
	return env
}

func TestWakeDuringGeneration(t *testing.T) {
	in := relay.Input{ConversationID: id.New(id.PrefixConversation)}
	env := workflowEnv(in.ConversationID)
	plan := database.TurnPlan{Seq: 1, Through: 2, Segment: database.AssistantSegment{
		TurnScope: database.TurnScope{
			OwnerID: id.New(id.PrefixUser), ConversationID: in.ConversationID,
			BranchID: id.New(id.PrefixBranch), ExpectedHeadID: id.New(id.PrefixMessage), TurnID: id.New(id.PrefixTurn),
		},
		MessageID: id.New(id.PrefixMessage),
	}}
	var state atomic.Pointer[database.CoordinatorState]
	state.Store(&database.CoordinatorState{})
	var reads, starts, generations, settlements atomic.Int32
	var reconciledWhileBusy atomic.Bool
	env.RegisterActivityWithOptions(func(_ context.Context, req reconcileRequest) (database.CoordinatorState, error) {
		reads.Add(1)
		s := state.Load()
		if s.Through == 3 && s.Active != nil && !s.Active.Saved {
			assert.Equal(t, &plan.Segment, req.Running)
			reconciledWhileBusy.Store(true)
		}
		return *s, nil
	}, activity.RegisterOptions{Name: reconcileName})
	env.RegisterActivityWithOptions(func(_ context.Context, got database.TurnPlan) (bool, error) {
		assert.Equal(t, plan, got)
		starts.Add(1)
		state.Store(&database.CoordinatorState{Through: 2, Active: &database.ActiveTurn{Segment: plan.Segment}})
		return true, nil
	}, activity.RegisterOptions{Name: startName})
	env.RegisterActivityWithOptions(func(ctx context.Context, req generateRequest) error {
		assert.Equal(t, plan.Segment, req.Segment)
		assert.NotEmpty(t, req.AgentVersion)
		generations.Add(1)
		// Leave the future unresolved. A blocking Get here would prevent
		// the workflow from reconciling command 3 before completion.
		token := activity.GetInfo(ctx).TaskToken
		env.RegisterDelayedCallback(func() {
			state.Store(&database.CoordinatorState{Through: 3, Active: &database.ActiveTurn{Segment: plan.Segment}})
			env.SignalWorkflow(relay.SignalName, relay.CommandsAvailable{Through: 3})
		}, time.Second)
		env.RegisterDelayedCallback(func() {
			assert.True(t, reconciledWhileBusy.Load())
			assert.Zero(t, settlements.Load())
			state.Store(&database.CoordinatorState{Through: 3, Active: &database.ActiveTurn{Segment: plan.Segment, Saved: true}})
			assert.NoError(t, env.CompleteActivity(token, nil, nil))
		}, 2*time.Second)
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: generateName})
	env.RegisterActivityWithOptions(func(_ context.Context, req settleRequest) (bool, error) {
		assert.Equal(t, plan.Segment, req.Segment)
		assert.Equal(t, int64(3), req.Through)
		assert.False(t, req.Failed)
		settlements.Add(1)
		state.Store(&database.CoordinatorState{Through: 3})
		return true, nil
	}, activity.RegisterOptions{Name: settleName})

	env.RegisterDelayedCallback(func() {
		assert.Equal(t, int32(1), reads.Load(), "idle workflows must not poll")
		state.Store(&database.CoordinatorState{Through: 2, Next: &plan})
		env.SignalWorkflowSkippingWorkflowTask(relay.SignalName, relay.CommandsAvailable{Through: 2})
		env.SignalWorkflowSkippingWorkflowTask(relay.SignalName, relay.CommandsAvailable{Through: 2})
		env.SignalWorkflow(relay.SignalName, relay.CommandsAvailable{Through: 1})
	}, time.Hour)
	env.RegisterDelayedCallback(func() {
		state.Store(&database.CoordinatorState{Through: 4, Deleted: true})
		env.SignalWorkflow(relay.SignalName, relay.CommandsAvailable{Through: 4})
	}, 2*time.Hour)
	env.ExecuteWorkflow(relay.WorkflowName, in)
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, int32(1), starts.Load())
	require.Equal(t, int32(1), generations.Load())
	require.Equal(t, int32(1), settlements.Load())
}

func TestLateSignalBeforeRollover(t *testing.T) {
	in := relay.Input{ConversationID: id.New(id.PrefixConversation), AppliedThrough: 5}
	env := workflowEnv(in.ConversationID)
	env.SetContinueAsNewSuggested(true)
	var reads atomic.Int32
	env.RegisterActivityWithOptions(func(_ context.Context, req reconcileRequest) (database.CoordinatorState, error) {
		if reads.Add(1) == 1 {
			assert.Equal(t, in.AppliedThrough, req.Input.AppliedThrough)
			// A signal lands while the last page is returning to the workflow.
			env.SignalWorkflow(relay.SignalName, relay.CommandsAvailable{Through: 7})
			return database.CoordinatorState{Through: 6}, nil
		}
		return database.CoordinatorState{Through: 7}, nil
	}, activity.RegisterOptions{Name: reconcileName})
	env.ExecuteWorkflow(relay.WorkflowName, in)
	var rollover *workflow.ContinueAsNewError
	require.ErrorAs(t, env.GetWorkflowError(), &rollover)
	require.Equal(t, relay.WorkflowName, rollover.WorkflowType.Name)
	var next relay.Input
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(rollover.Input, &next))
	require.Equal(t, in.ConversationID, next.ConversationID)
	require.Equal(t, int64(7), next.AppliedThrough)
	require.NotEmpty(t, next.AgentVersion)

	// A command committed during rollover needs no extra signal. The
	// replacement run must reconcile on entry even with a checkpoint.
	resumed := workflowEnv(next.ConversationID)
	var checked atomic.Bool
	resumed.RegisterActivityWithOptions(func(_ context.Context, req reconcileRequest) (database.CoordinatorState, error) {
		assert.Equal(t, next, req.Input)
		checked.Store(true)
		return database.CoordinatorState{Through: 8, Deleted: true}, nil
	}, activity.RegisterOptions{Name: reconcileName})
	resumed.ExecuteWorkflow(relay.WorkflowName, next)
	require.NoError(t, resumed.GetWorkflowError())
	require.True(t, checked.Load())
}

// TestRecoveredTurnRetries verifies that a fresh workflow can finish an
// existing turn with one shared retry budget and reservation.
func TestRecoveredTurnRetries(t *testing.T) {
	in := relay.Input{ConversationID: id.New(id.PrefixConversation), AgentVersion: "v1"}
	env := workflowEnv(in.ConversationID)
	env.SetContinueAsNewSuggested(true)
	s := database.AssistantSegment{TurnScope: database.TurnScope{
		OwnerID: id.New(id.PrefixUser), ConversationID: in.ConversationID,
		BranchID: id.New(id.PrefixBranch), ExpectedHeadID: id.New(id.PrefixMessage), TurnID: id.New(id.PrefixTurn),
	}, MessageID: id.New(id.PrefixMessage)}
	var attempts, settlements atomic.Int32
	env.RegisterActivityWithOptions(func(_ context.Context, req reconcileRequest) (database.CoordinatorState, error) {
		if settlements.Load() == 2 {
			return database.CoordinatorState{Through: 2}, nil
		}
		if attempts.Load() != 0 {
			assert.Equal(t, &s, req.Running)
		}
		return database.CoordinatorState{Through: 1 + int64(settlements.Load()), Active: &database.ActiveTurn{Segment: s}}, nil
	}, activity.RegisterOptions{Name: reconcileName})
	env.RegisterActivityWithOptions(func(_ context.Context, req generateRequest) error {
		assert.Equal(t, generateRequest{Segment: s, AgentVersion: in.AgentVersion}, req)
		attempts.Add(1)
		return activityError(errors.New("private database failure"))
	}, activity.RegisterOptions{Name: generateName})
	env.RegisterActivityWithOptions(func(_ context.Context, req settleRequest) (bool, error) {
		assert.True(t, req.Failed)
		assert.Equal(t, "generation_failed", req.Failure)
		assert.Equal(t, s, req.Segment)
		n := settlements.Add(1)
		assert.Equal(t, int64(n), req.Through)
		// A new command invalidates the first settlement watermark.
		return n == 2, nil
	}, activity.RegisterOptions{Name: settleName})
	env.ExecuteWorkflow(relay.WorkflowName, in)
	var rollover *workflow.ContinueAsNewError
	require.ErrorAs(t, env.GetWorkflowError(), &rollover)
	require.Equal(t, int32(3), attempts.Load())
	require.Equal(t, int32(2), settlements.Load())
}

// TestSuspendedVersion waits for a wake-up before retrying the exact
// reservation. A missing definition must never trigger a fallback prompt.
func TestSuspendedVersion(t *testing.T) {
	in := relay.Input{ConversationID: id.New(id.PrefixConversation), AgentVersion: "pinned"}
	env := workflowEnv(in.ConversationID)
	s := database.AssistantSegment{TurnScope: database.TurnScope{
		OwnerID: id.New(id.PrefixUser), ConversationID: in.ConversationID,
		BranchID: id.New(id.PrefixBranch), ExpectedHeadID: id.New(id.PrefixMessage), TurnID: id.New(id.PrefixTurn),
	}, MessageID: id.New(id.PrefixMessage)}

	// Recover an open turn on a worker missing its definition.
	var attempts atomic.Int32
	var settled atomic.Bool
	env.RegisterActivityWithOptions(func(_ context.Context, req reconcileRequest) (reconcileResult, error) {
		state := database.CoordinatorState{Deleted: settled.Load()}
		if !state.Deleted {
			state.Active = &database.ActiveTurn{Segment: s, Saved: attempts.Load() == 2}
		}
		return reconcileResult{CoordinatorState: state, AgentVersion: in.AgentVersion}, nil
	}, activity.RegisterOptions{Name: reconcileName})
	env.RegisterActivityWithOptions(func(_ context.Context, req generateRequest) error {
		assert.Equal(t, generateRequest{Segment: s, AgentVersion: in.AgentVersion}, req)
		if attempts.Add(1) == 1 {
			return modelError(agent.ErrVersionUnavailable)
		}
		return nil
	}, activity.RegisterOptions{Name: generateName})
	env.RegisterActivityWithOptions(func(_ context.Context, req settleRequest) (bool, error) {
		assert.Empty(t, req.Failure)
		settled.Store(true)
		return true, nil
	}, activity.RegisterOptions{Name: settleName})

	// Only a new signal after restoration should restart the step.
	env.RegisterDelayedCallback(func() {
		assert.Equal(t, int32(1), attempts.Load())
		assert.False(t, settled.Load())
		env.SignalWorkflow(relay.SignalName, relay.CommandsAvailable{})
	}, time.Hour)
	env.ExecuteWorkflow(relay.WorkflowName, in)
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, int32(2), attempts.Load())
	require.True(t, settled.Load())
}

func TestActivityFailureOmitsRawDetails(t *testing.T) {
	for _, cause := range []error{database.ErrAccessDenied, context.Canceled, errors.New("storage")} {
		err := activityError(errors.Join(cause, errors.New("sensitive statement or credential")))
		failure := temporal.GetDefaultFailureConverter().ErrorToFailure(err)
		require.NotContains(t, failure.String(), "sensitive")
		require.Nil(t, failure.Cause)
	}
}
