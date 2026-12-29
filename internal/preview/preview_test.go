package preview

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/id"
)

// The same fixture is available to the Redis and browser adapters.
// Each scenario is independent, even where the example IDs are reused.
func TestEventsV1(t *testing.T) {
	branch := Scope{ConversationID: "cnv_7Ks9mPqR2xvN3bXY", BranchID: "brn_Q5mW3pR8tH2zN6kL"}
	run := branch
	run.TurnID = "trn_x7Cq5Gm2L9paB4Vr"
	const prompt id.ID = "msg_7Ks9mPqR2xvN3bXY"
	segment := Segment{Scope: run, ParentID: prompt, MessageID: "msg_Zp72M4skWq8v3TNf", GenerationID: "rsp_6bFxYQ8v3PLd0cTm"}
	usage := Usage{Provider: "demo", Model: "scripted", InputTokens: new(int64(12)), OutputTokens: new(int64(3)), TotalTokens: new(int64(15))}
	examples := map[string][]Update{
		"success": {
			branch.Queued("cmd_7Ks9mPqR2xvN3bXY", prompt, 9007199254740993),
			run.Promoted(prompt), run.RunStarted(), run.Status("working"),
			segment.Start(), segment.Content("Meet on ", "Meet on "), segment.Content("Friday", "Meet on Friday"),
			segment.End(), segment.Refresh(), run.RunFinished(false, usage),
		},
		"cancelled": {
			run.RunStarted(), segment.Start(), segment.Content("Meet on ", "Meet on "),
			segment.Reset("Meet on Friday"), run.Status("stopping"), segment.End(), run.RunFinished(true), run.Refresh(),
		},
		"failed": {
			run.RunStarted(), run.RunError(Usage{Provider: "demo", Model: "scripted", OutputTokens: new(int64(0))}),
		},
	}
	fixture, err := os.ReadFile("testdata/events-v1.json")
	require.NoError(t, err)
	wire, err := json.Marshal(examples)
	require.NoError(t, err)
	require.JSONEq(t, string(fixture), string(wire))
}
