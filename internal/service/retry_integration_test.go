package service

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
)

// startRetrySource submits and admits a prompt through the real command
// queue. Tests choose how that first turn ends before requesting a retry.
func startRetrySource(t *testing.T, f conversationFixture) database.TurnPlan {
	t.Helper()
	ctx := t.Context()
	chat, err := f.store.Create(ctx, f.alice.owner, "chat", "")
	require.NoError(t, err)
	path := chats + "/" + chat.ConversationID.String() + "/messages"
	f.alice.request("POST", path, "send", sendBody(chat.BranchID, "private question"), 202)
	return admitRetryCommand(t, f, chat.ConversationID)
}

// admitRetryCommand drives a queued send or retry through worker admission.
func admitRetryCommand(t *testing.T, f conversationFixture, conversation id.ID) database.TurnPlan {
	t.Helper()
	ctx := t.Context()
	state, err := f.store.Reconcile(ctx, conversation, nil)
	require.NoError(t, err)
	require.NotNil(t, state.Next)
	started, err := f.store.StartTurn(ctx, *state.Next)
	require.NoError(t, err)
	require.True(t, started)
	return *state.Next
}

// TestRetryTurnReceipt verifies the response and the two independent
// branch views before and after the worker admits a retry.
func TestRetryTurnReceipt(t *testing.T) {
	f := newConversationFixture(t)
	ctx, alice := t.Context(), f.alice
	plan := startRetrySource(t, f)
	s := plan.Segment
	path := chats + "/" + s.ConversationID.String()
	retry := path + "/turns/" + s.TurnID.String() + "/retry"

	// A saved answer still belongs to a running turn until settlement.
	inserted, err := f.store.SaveAssistant(ctx, s, "private answer")
	require.NoError(t, err)
	require.True(t, inserted)
	alice.request("POST", retry, "retry", "", 409)
	settled, err := f.store.SettleTurn(ctx, s, plan.Through, "")
	require.NoError(t, err)
	require.Equal(t, "complete", settled.State)

	// A lost response must replay the same reserved IDs and decimal sequence.
	result := alice.request("POST", retry, "retry", "", 202)
	var receipt database.RetryReceipt
	require.NoError(t, json.Unmarshal([]byte(result), &receipt))
	require.NoError(t, receipt.CommandID.ValidatePrefix(id.PrefixCommand))
	require.NoError(t, receipt.BranchID.ValidatePrefix(id.PrefixBranch))
	require.NoError(t, receipt.TurnID.ValidatePrefix(id.PrefixTurn))
	require.NotEqual(t, s.TurnID, receipt.TurnID)
	require.NotEqual(t, s.BranchID, receipt.BranchID)
	require.JSONEq(t, fmt.Sprintf(`{"commandId":"%s","commandSeq":"2","turnId":"%s","branchId":"%s"}`,
		receipt.CommandID, receipt.TurnID, receipt.BranchID), result)
	require.JSONEq(t, result, alice.request("POST", retry, "retry", "{}", 202))
	alice.request("POST", retry, "second", "{}", 409)

	// A tab using the receipt sees just the original prompt while queued.
	fork := path + "?branch=" + receipt.BranchID.String()
	var waiting conversationDetail
	alice.get(fork, &waiting)
	require.True(t, waiting.RetryQueued)
	require.Equal(t, "queued", waiting.Conversation.Status)
	require.Nil(t, waiting.Turn)
	require.Empty(t, waiting.QueuedInputs)
	require.Len(t, waiting.Messages, 1)
	require.Equal(t, s.ExpectedHeadID, waiting.Messages[0].ID)

	// The original URL still shows the saved answer. Only the retry branch
	// reports the queued retry, even though the whole chat has work pending.
	var original conversationDetail
	alice.get(path, &original)
	require.Equal(t, s.BranchID, original.BranchID)
	require.False(t, original.RetryQueued)
	require.Len(t, original.Messages, 2)
	require.Equal(t, s.MessageID, original.Messages[1].ID)
	require.Equal(t, "private answer", original.Messages[1].Content)

	// Admission changes the status without appending a second prompt.
	admitRetryCommand(t, f, s.ConversationID)
	var running conversationDetail
	alice.get(fork, &running)
	require.False(t, running.RetryQueued)
	require.NotNil(t, running.Turn)
	require.Equal(t, receipt.TurnID, running.Turn.ID)
	require.Equal(t, "running", running.Turn.State)
	require.Equal(t, waiting.Messages, running.Messages)
	require.JSONEq(t, result, alice.request("POST", retry, "retry", "", 202))
}

// TestRetryTurnResume keeps a read fork discoverable from the conversation
// list without redirecting a tab that still uses the original URL.
func TestRetryTurnResume(t *testing.T) {
	f := newConversationFixture(t)
	ctx, alice := t.Context(), f.alice
	// Finish each turn as the worker would, advancing its branch's saved version.
	finish := func(plan database.TurnPlan, answer string) {
		t.Helper()
		_, err := f.store.SaveAssistant(ctx, plan.Segment, answer)
		require.NoError(t, err)
		settled, err := f.store.SettleTurn(ctx, plan.Segment, plan.Through, "")
		require.NoError(t, err)
		require.Equal(t, "complete", settled.State)
	}

	// Retry a saved answer and continue the exchange on the fork.
	source := startRetrySource(t, f)
	finish(source, "original")
	s := source.Segment
	path := chats + "/" + s.ConversationID.String()
	alice.request("POST", path+"/turns/"+s.TurnID.String()+"/retry", "retry", "", 202)
	retry := admitRetryCommand(t, f, s.ConversationID)
	finish(retry, "replacement")
	fork := retry.Segment.BranchID
	require.NotEqual(t, s.BranchID, fork)
	body := fmt.Sprintf(`{"branchId":"%s","expectedHeadId":"%s","clientMessageId":"next","text":"follow-up"}`,
		fork, retry.Segment.MessageID)
	alice.request("POST", path+"/messages", "follow-up", body, 202)
	finish(admitRetryCommand(t, f, s.ConversationID), "later answer")

	// Acknowledge the original last. Read order must not change activity order.
	var latest conversationDetail
	alice.get(path+"?branch="+fork.String(), &latest)
	for _, branch := range []id.ID{fork, s.BranchID} {
		alice.request("POST", path+"/seen", "", seenBody(branch, fmt.Sprint(latest.Through)), 200)
	}
	var page struct{ Conversations []conversationSummary }
	alice.get(chats, &page)
	require.Len(t, page.Conversations, 1)
	row := page.Conversations[0]
	require.False(t, row.Unread)
	require.Nil(t, row.UnreadBranchID)
	require.Equal(t, s.BranchID, row.LastBranchID)
	require.Equal(t, &fork, row.LastActiveBranchID)

	// Following the list destination restores both answers. The unqualified
	// URL still serves the original answer to its existing viewers.
	var resumed, original conversationDetail
	alice.get(path+"?branch="+row.LastActiveBranchID.String(), &resumed)
	require.Len(t, resumed.Messages, 4)
	require.Equal(t, "replacement", resumed.Messages[1].Content)
	require.Equal(t, "follow-up", resumed.Messages[2].Content)
	require.Equal(t, "later answer", resumed.Messages[3].Content)
	alice.get(path, &original)
	require.Equal(t, s.BranchID, original.BranchID)
	require.Len(t, original.Messages, 2)
	require.Equal(t, "original", original.Messages[1].Content)
}

// TestRetryTurnAccess checks authentication, command validation and the
// ownership checks that must still run when replaying an existing receipt.
func TestRetryTurnAccess(t *testing.T) {
	f := newConversationFixture(t)
	ctx, alice := t.Context(), f.alice
	plan := startRetrySource(t, f)
	s := plan.Segment
	settled, err := f.store.SettleTurn(ctx, s, plan.Through, "generation_timeout")
	require.NoError(t, err)
	require.Equal(t, "failed", settled.State)
	path := chats + "/" + s.ConversationID.String()
	target := "/turns/" + s.TurnID.String() + "/retry"
	retry := path + target

	// Only a key and the path identify a retry. Clients cannot redirect the
	// command to another branch or supply an alternative prompt.
	alice.request("POST", retry, "", "", 422)
	alice.request("POST", retry+"?branch="+s.BranchID.String(), "retry", "", 422)
	alice.request("POST", retry, "retry", `{"text":"private override"}`, 422)
	alice.request("POST", path+"/turns/"+s.BranchID.String()+"/retry", "retry", "", 422)
	alice.request("POST", retry, "send", "", 409)

	// With no saved answer or later input, the receipt reuses the source branch.
	var receipt database.RetryReceipt
	result := alice.request("POST", retry, "retry", "{}", 202)
	require.NoError(t, json.Unmarshal([]byte(result), &receipt))
	require.Equal(t, s.BranchID, receipt.BranchID)
	require.NotEqual(t, s.TurnID, receipt.TurnID)

	// A valid key cannot bypass browser checks, ownership or conversation scope.
	f.guest.request("POST", retry, "retry", "", 401)
	badProof := alice
	badProof.csrf = f.bob.csrf
	badProof.request("POST", retry, "retry", "", 403)
	f.bob.request("POST", retry, "retry", "", 404)
	other, err := f.store.Create(ctx, alice.owner, "other", "")
	require.NoError(t, err)
	alice.request("POST", chats+"/"+other.ConversationID.String()+target, "retry", "", 404)

	// Check current access before returning a receipt for a previous command.
	_, err = f.db.ExecContext(ctx, "UPDATE conversations SET archived_at = now() WHERE id = $1", s.ConversationID)
	require.NoError(t, err)
	alice.request("POST", retry, "retry", "", 409)
	_, err = f.db.ExecContext(ctx, "UPDATE conversations SET deleted_at = now() WHERE id = $1", s.ConversationID)
	require.NoError(t, err)
	alice.request("POST", retry, "retry", "", 404)
}
