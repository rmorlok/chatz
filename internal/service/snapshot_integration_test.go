package service

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
	"github.com/rmorlok/chatz/internal/preview/redispreview"
)

// TestSnapshotRecovery follows a queued prompt through admission, preview
// replacement and final save. The viewer must recover even when the worker
// leaves an obsolete draft behind and never sends completion events.
func TestSnapshotRecovery(t *testing.T) {
	ctx := t.Context()
	clients := liveTestClients(t, 0)
	live := redispreview.New(clients.redis)
	f := newConversationFixtureWithLive(t, clients.live)
	chat, err := f.store.Create(ctx, f.alice.owner, "chat", "")
	require.NoError(t, err)
	path := chats + "/" + chat.ConversationID.String()
	snapshot := func() conversationDetail {
		t.Helper()
		var detail conversationDetail
		f.alice.get(path, &detail)
		return detail
	}
	sidebar := func() conversationSummary {
		t.Helper()
		var page struct{ Conversations []conversationSummary }
		f.alice.get(chats, &page)
		require.Len(t, page.Conversations, 1)
		return page.Conversations[0]
	}

	// Until admission the queued input must still be withdrawable by
	// command ID and absent from the saved transcript.
	receipt, err := f.store.SendMessage(ctx, f.alice.owner, chat.ConversationID, "send", database.SendMessageInput{
		BranchID: chat.BranchID, ClientMessageID: "local", Text: "private question",
	})
	require.NoError(t, err)
	waiting := snapshot()
	require.Empty(t, waiting.Messages)
	require.Nil(t, waiting.Turn)
	require.Len(t, waiting.QueuedInputs, 1)
	input := waiting.QueuedInputs[0]
	require.Equal(t, receipt.CommandID, input.CommandID)
	require.Equal(t, receipt.CommandSeq, input.CommandSeq)
	require.Equal(t, receipt.MessageID, input.MessageID)
	require.Equal(t, "local", input.ClientMessageID)
	require.Equal(t, "private question", input.Content)
	require.Equal(t, "queued", sidebar().Status)

	// Admission promotes the reserved ID and keeps the client correlation
	// key so a newly opened tab can render exactly one message.
	state, err := f.store.Reconcile(ctx, chat.ConversationID, nil)
	require.NoError(t, err)
	require.NotNil(t, state.Next)
	started, err := f.store.StartTurn(ctx, *state.Next)
	require.NoError(t, err)
	require.True(t, started)
	s := state.Next.Segment
	running := snapshot()
	require.NotNil(t, running.Turn)
	require.Equal(t, s.TurnID, running.Turn.ID)
	require.Equal(t, "running", running.Turn.State)
	require.NotNil(t, running.QueuedInputs)
	require.Empty(t, running.QueuedInputs)
	require.Len(t, running.Messages, 1)
	require.Equal(t, receipt.MessageID, running.Messages[0].ID)
	require.Equal(t, &s.TurnID, running.Messages[0].TurnID)
	require.Equal(t, &input.ClientMessageID, running.Messages[0].ClientMessageID)

	// A draft for a different parent or an already committed message
	// cannot supply a prefix for further deltas.
	segment := preview.Segment{
		Scope:    preview.Scope{ConversationID: s.ConversationID, BranchID: s.BranchID, TurnID: s.TurnID},
		ParentID: s.ExpectedHeadID, MessageID: s.MessageID,
	}
	for _, invalid := range []preview.Segment{
		{Scope: segment.Scope, ParentID: id.New(id.PrefixMessage), MessageID: s.MessageID},
		{Scope: segment.Scope, ParentID: s.ExpectedHeadID, MessageID: receipt.MessageID},
	} {
		invalid.GenerationID = id.New(id.PrefixResponse)
		require.NoError(t, live.Publish(ctx, invalid.Start()))
		detail := snapshot()
		require.Nil(t, detail.Draft)
		require.Empty(t, detail.StreamCursor)
	}

	// A new generation replaces the old text. A later status hint can
	// advance the live cursor without moving the durable read marker.
	for _, text := range []string{"abandoned", "replacement"} {
		segment.GenerationID = id.New(id.PrefixResponse)
		require.NoError(t, live.Publish(ctx, segment.Start()))
		require.NoError(t, live.Publish(ctx, segment.Content(text, text)))
		require.NoError(t, live.Publish(ctx, segment.Status("working")))
		detail := snapshot()
		require.NotNil(t, detail.Draft)
		require.Equal(t, segment.GenerationID, detail.Draft.GenerationID)
		require.Equal(t, s.MessageID, detail.Draft.MessageID)
		require.Equal(t, text, detail.Draft.Text)
		require.NotEmpty(t, detail.Draft.StreamCursor)
		require.NotEmpty(t, detail.StreamCursor)
		require.NotEqual(t, detail.Draft.StreamCursor, detail.StreamCursor)
		require.Equal(t, running.Through, detail.Through)
		require.Zero(t, detail.Branches[0].SeenThrough)
	}
	f.bob.request("GET", path, "", "", 404)

	// Omit all terminal notifications. The committed answer wins even
	// during the interval before the worker settles the running turn.
	inserted, err := f.store.SaveAssistant(ctx, s, "final")
	require.NoError(t, err)
	require.True(t, inserted)
	saved := snapshot()
	require.Nil(t, saved.Draft)
	require.Len(t, saved.Messages, 2)
	require.Equal(t, "final", saved.Messages[1].Content)
	require.Equal(t, s.MessageID, saved.Messages[1].ID)

	// The terminal state and unread branch are available even during
	// a Redis outage. Only an explicit acknowledgement clears unread.
	settled, err := f.store.SettleTurn(ctx, s, state.Through, "")
	require.NoError(t, err)
	require.True(t, settled.Closed)
	require.NoError(t, clients.redis.Close())
	finished := snapshot()
	require.Empty(t, finished.StreamCursor)
	require.Nil(t, finished.Draft)
	require.Equal(t, saved.Messages, finished.Messages)
	require.NotNil(t, finished.Turn)
	require.Equal(t, "complete", finished.Turn.State)
	require.NotNil(t, finished.Turn.EndedAt)
	require.Equal(t, "complete", finished.Conversation.Status)
	require.True(t, finished.Conversation.Unread)
	require.Equal(t, &s.BranchID, finished.Conversation.UnreadBranchID)
	require.Equal(t, finished.Conversation, sidebar())
	f.alice.request("POST", path+"/seen", "", seenBody(s.BranchID, strconv.FormatInt(finished.Through, 10)), 200)
	seen := sidebar()
	require.False(t, seen.Unread)
	require.Nil(t, seen.UnreadBranchID)
}
