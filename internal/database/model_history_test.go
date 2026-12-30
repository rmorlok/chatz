package database

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/id"
)

// TestModelHistoryRetryFork exercises a retry whose entire context is
// inherited from the source branch. All timestamps coincide so only the
// parent links establish which messages belong in the request and their order.
func TestModelHistoryRetryFork(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	owner := conversationOwner(t, db)
	now := time.Unix(1700000000, 0)
	c := NewConversations(db, func() time.Time { return now })

	// The first answer was stopped. Keep its disposition for the agent's
	// interruption marker and leave correlation data out of the prompt.
	first := userMessage("first")
	clientID := "private client metadata"
	first.ClientMessageID = &clientID
	source, err := c.Append(ctx, owner, initialBranch(t, c, owner, "source"), first)
	require.NoError(t, err)
	source, err = c.Append(ctx, owner, source, NewMessage{
		ID: id.New(id.PrefixMessage), Role: "assistant", Disposition: "stopped",
		Content: "partial", SourceResponseID: id.New(id.PrefixResponse),
	})
	require.NoError(t, err)

	// The failed reply remains on the original branch. Retry starts at
	// its parent and shares the earlier stopped exchange.
	latest := userMessage("try again")
	source, err = c.Append(ctx, owner, source, latest)
	require.NoError(t, err)
	source, err = c.Append(ctx, owner, source, NewMessage{
		ID: id.New(id.PrefixMessage), Role: "assistant", Disposition: "failed", Content: "failed prefix",
	})
	require.NoError(t, err)
	retry, err := c.Fork(ctx, owner, source, latest.ID)
	require.NoError(t, err)

	// A selected sibling branch and a separate chat must have no influence.
	sibling, err := c.Fork(ctx, owner, source, first.ID)
	require.NoError(t, err)
	_, err = c.Append(ctx, owner, sibling, userMessage("sibling only"))
	require.NoError(t, err)
	require.NoError(t, c.SelectBranch(ctx, owner, sibling.ConversationID, sibling.ID))
	_, err = c.Append(ctx, owner, initialBranch(t, c, owner, "other"), userMessage("another chat"))
	require.NoError(t, err)

	// The exact history size reaches the root and must not signal omission.
	scope := scopeFor(owner, retry, seedTurn(t, db, retry))
	want := []ModelMessage{
		{Role: "user", Disposition: "complete", Content: "first"},
		{Role: "assistant", Disposition: "stopped", Content: "partial"},
		{Role: "user", Disposition: "complete", Content: "try again"},
	}
	history, err := c.ModelHistory(ctx, scope, len(want))
	require.NoError(t, err)
	require.Equal(t, ModelHistory{Messages: want}, history)

	// A smaller limit retains the newest messages and flags older ancestry.
	for limit := 1; limit < len(want); limit++ {
		history, err = c.ModelHistory(ctx, scope, limit)
		require.NoError(t, err)
		require.Equal(t, ModelHistory{Messages: want[len(want)-limit:], Omitted: true}, history)
	}
}

// TestModelHistoryRequiresCurrentTurn checks the worker's authority to
// read a prompt independently of the browser's rights to view the transcript.
func TestModelHistoryRequiresCurrentTurn(t *testing.T) {
	ctx := t.Context()
	db := runtimeDB(t)
	owner := conversationOwner(t, db)
	c := NewConversations(db, time.Now)
	b, err := c.Append(ctx, owner, initialBranch(t, c, owner, "chat"), userMessage("private"))
	require.NoError(t, err)
	fork, err := c.Fork(ctx, owner, b, b.HeadMessageID)
	require.NoError(t, err)

	// A readable idle branch is insufficient. Model reads require a live turn.
	denied := func(s TurnScope, want error) {
		t.Helper()
		history, err := c.ModelHistory(ctx, s, 10)
		require.ErrorIs(t, err, want)
		require.Empty(t, history)
	}
	denied(scopeFor(owner, b, id.Nil), ErrInvalidConversation)
	s := scopeFor(owner, b, seedTurn(t, db, b))
	_, err = c.ModelHistory(ctx, s, 0)
	require.ErrorIs(t, err, ErrInvalidConversation)

	// Even a fork with the same head cannot use the original branch's turn.
	denied(scopeFor(owner, fork, s.TurnID), ErrStaleTurn)
	denied(scopeFor(owner, b, id.New(id.PrefixTurn)), ErrStaleTurn)
	denied(scopeFor(conversationOwner(t, db), b, s.TurnID), ErrConversationNotFound)

	// A stale activity must lose access after a head or authorization change.
	stale := s
	stale.ExpectedHeadID = id.New(id.PrefixMessage)
	denied(stale, ErrConversationConflict)
	stale = s
	stale.ExecutionEpoch++
	denied(stale, ErrStaleTurn)
	stale = s
	stale.OwnerAccessEpoch++
	denied(stale, ErrAccessDenied)

	// Stop blocks further model work even while the slot remains occupied.
	schemaExec(t, db, "", "UPDATE turns SET state = 'stopping' WHERE id = $1", s.TurnID)
	denied(s, ErrStaleTurn)
}
