package agent

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database"
)

// TestPromptHistory verifies which saved messages may cross the provider
// boundary. A stopped answer is useful context. A failed draft is not.
func TestPromptHistory(t *testing.T) {
	d, err := Current(Assistant)
	require.NoError(t, err)
	history := database.ModelHistory{Messages: []database.ModelMessage{
		{Role: "user", Disposition: "complete", Content: "first"},
		{Role: "assistant", Disposition: "complete", Content: "first answer"},
		{Role: "user", Disposition: "complete", Content: "second"},
		{Role: "assistant", Disposition: "stopped", Content: "partial"},
		{Role: "user", Disposition: "complete", Content: "third"},
	}}

	// The marker belongs to the assistant text. Never rewrite saved history
	// or turn a user instruction into a system instruction.
	request, notice, err := d.prepare(history)
	require.NoError(t, err)
	require.Empty(t, notice)
	require.Equal(t, Request{
		Model:           "gpt-6-luna",
		System:          "You are the Chatz assistant. Answer in text using only this conversation. You have no tools or access to connected services.",
		MaxOutputTokens: 4096,
		Messages: []Message{
			{"user", "first"}, {"assistant", "first answer"},
			{"user", "second"}, {"assistant", "partial\n[Answer interrupted by the user]"},
			{"user", "third"},
		},
	}, request)
	require.Equal(t, "partial", history.Messages[3].Content)

	// Keep failed drafts and any unrecognized disposition out of the input.
	// The latest prompt still appears once in its original position.
	for _, status := range []string{"failed", "unknown"} {
		history.Messages[3].Disposition = status
		retry, notice, err := d.prepare(history)
		require.NoError(t, err)
		require.NotEmpty(t, notice)
		require.Equal(t, []Message{{"user", "first"}, {"assistant", "first answer"}, {"user", "third"}}, retry.Messages)
	}
}

// TestContextLimit puts the budget exactly on each boundary, including the
// interruption marker, UTF-8 framing and the reserved output capacity.
func TestContextLimit(t *testing.T) {
	d, err := Current(Assistant)
	require.NoError(t, err)
	history := database.ModelHistory{Messages: []database.ModelMessage{
		{Role: "user", Disposition: "complete", Content: "a"},
		{Role: "assistant", Disposition: "complete", Content: "b"},
		{Role: "user", Disposition: "complete", Content: "recent"},
		{Role: "assistant", Disposition: "stopped", Content: "interrupted"},
		{Role: "user", Disposition: "complete", Content: "最新"},
	}}

	// Fit exactly the newest exchange plus the current message.
	floor := d.spec.outputTokens + messageCost(d.system) + messageCost("最新")
	d.spec.contextTokens = floor + messageCost("recent") + messageCost("interrupted"+stoppedMarker)
	request, notice, err := d.prepare(history)
	require.NoError(t, err)
	require.Equal(t, omittedNotice, notice)
	require.Equal(t, []Message{{"user", "recent"}, {"assistant", "interrupted" + stoppedMarker}, {"user", "最新"}}, request.Messages)

	// One less unit drops the entire pair. Don't backfill the older,
	// smaller pair or cut the stopped marker to make the recent one fit.
	d.spec.contextTokens--
	request, notice, err = d.prepare(history)
	require.NoError(t, err)
	require.NotEmpty(t, notice)
	require.Equal(t, []Message{{"user", "最新"}}, request.Messages)

	// The reserved output cannot be borrowed to squeeze in one more byte.
	d.spec.contextTokens = floor
	_, _, err = d.prepare(history)
	require.NoError(t, err)
	history.Messages[4].Content += "!"
	request, _, err = d.prepare(history)
	require.ErrorIs(t, err, ErrInputTooLarge)
	require.Zero(t, request)
}

// TestMultipleInstructions keeps related user messages together even if
// no assistant output was saved between them.
func TestMultipleInstructions(t *testing.T) {
	d, err := Current(Assistant)
	require.NoError(t, err)
	history := database.ModelHistory{Messages: []database.ModelMessage{
		{Role: "user", Disposition: "complete", Content: "question"},
		{Role: "user", Disposition: "complete", Content: "clarification"},
		{Role: "assistant", Disposition: "complete", Content: "answer"},
		{Role: "user", Disposition: "complete", Content: "next"},
		{Role: "user", Disposition: "complete", Content: "more detail"},
	}}

	// Include every instruction when there is room.
	req, notice, err := d.prepare(history)
	require.NoError(t, err)
	require.Empty(t, notice)
	require.Equal(t, []Message{
		{"user", "question"}, {"user", "clarification"}, {"assistant", "answer"},
		{"user", "next"}, {"user", "more detail"},
	}, req.Messages)

	// A cutoff between question and clarification drops their whole exchange.
	d.spec.maxMessages = 4
	limited, notice, err := d.prepare(history)
	require.NoError(t, err)
	require.NotEmpty(t, notice)
	require.Equal(t, req.Messages[3:], limited.Messages)

	// A cutoff inside the current instruction block must reject the request.
	d.spec.maxMessages = 1
	_, _, err = d.prepare(history)
	require.ErrorIs(t, err, ErrInputTooLarge)
}

// TestHistoryWindow keeps the UI notice even when the database cap was
// reached before the token budget and the oldest retained row is an answer.
func TestHistoryWindow(t *testing.T) {
	d, err := Current(Assistant)
	require.NoError(t, err)
	history := database.ModelHistory{Omitted: true, Messages: []database.ModelMessage{
		{Role: "assistant", Disposition: "complete", Content: "missing parent"},
		{Role: "user", Disposition: "complete", Content: "latest"},
	}}
	for len(history.Messages) > 0 {
		req, notice, err := d.prepare(history)
		require.NoError(t, err)
		require.NotEmpty(t, notice)
		require.Equal(t, []Message{{"user", "latest"}}, req.Messages)
		history.Messages = history.Messages[1:]
	}
}

// TestInvalidHead refuses to treat a partial answer or an empty branch
// as a new instruction. A retry must select the preceding user message.
func TestInvalidHead(t *testing.T) {
	d, err := Current(Assistant)
	require.NoError(t, err)
	for _, messages := range [][]database.ModelMessage{
		nil,
		{{Role: "assistant", Disposition: "failed", Content: "prefix"}},
		{{Role: "user", Disposition: "queued", Content: "still waiting"}},
	} {
		_, _, err := d.prepare(database.ModelHistory{Messages: messages})
		require.ErrorIs(t, err, database.ErrInvalidConversation)
	}
}
