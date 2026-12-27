package relay

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"

	"github.com/rmorlok/chatz/internal/id"
)

// TestTemporalSignalWithStart uses a real namespace with no workflow poller.
// Both clients must reach one open run, even with duplicate and older hints.
func TestTemporalSignalWithStart(t *testing.T) {
	address := os.Getenv("CHATZ_TEST_TEMPORAL_ADDRESS")
	if address == "" {
		t.Skip("set CHATZ_TEST_TEMPORAL_ADDRESS to a test server with a chatz namespace")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	opts := client.Options{HostPort: address, Namespace: "chatz"}
	first, err := client.DialContext(ctx, opts)
	require.NoError(t, err)
	defer first.Close()
	second, err := client.DialContext(ctx, opts)
	require.NoError(t, err)
	defer second.Close()

	conversation := id.New(id.PrefixConversation)
	workflowID := "conversation/" + conversation.String()
	require.NoError(t, signal(ctx, first, conversation, 2))
	started, err := first.DescribeWorkflowExecution(ctx, workflowID, "")
	require.NoError(t, err)
	runID := started.GetWorkflowExecutionInfo().GetExecution().GetRunId()
	require.NotEmpty(t, runID)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		assert.NoError(t, first.TerminateWorkflow(cleanup, workflowID, runID, "relay test complete"))
	}()

	require.NoError(t, signal(ctx, second, conversation, 2))
	require.NoError(t, signal(ctx, first, conversation, 1))
	current, err := second.DescribeWorkflowExecution(ctx, workflowID, "")
	require.NoError(t, err)
	info := current.GetWorkflowExecutionInfo()
	require.Equal(t, runID, info.GetExecution().GetRunId())
	require.Equal(t, enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, info.GetStatus())

	// Check the complete wire payloads so extra fields cannot silently leak
	// chat content or credentials into Temporal history.
	events := first.GetWorkflowHistory(ctx, workflowID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var hints []string
	for events.HasNext() {
		event, err := events.Next()
		require.NoError(t, err)
		if start := event.GetWorkflowExecutionStartedEventAttributes(); start != nil {
			require.Equal(t, WorkflowName, start.GetWorkflowType().GetName())
			require.Equal(t, TaskQueue, start.GetTaskQueue().GetName())
			payloads := start.GetInput().GetPayloads()
			require.Len(t, payloads, 1)
			require.JSONEq(t, fmt.Sprintf(`{"conversationId":%q}`, conversation), string(payloads[0].GetData()))
		}
		if hint := event.GetWorkflowExecutionSignaledEventAttributes(); hint != nil {
			require.Equal(t, SignalName, hint.GetSignalName())
			payloads := hint.GetInput().GetPayloads()
			require.Len(t, payloads, 1)
			hints = append(hints, string(payloads[0].GetData()))
		}
	}
	require.Equal(t, []string{`{"through":2}`, `{"through":2}`, `{"through":1}`}, hints)
}
