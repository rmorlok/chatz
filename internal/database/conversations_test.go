package database

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

func conversationOwner(t *testing.T, db *sql.DB) id.ID {
	t.Helper()
	owner := id.New(id.PrefixUser)
	_, err := db.ExecContext(t.Context(), `INSERT INTO users (id, display_name, email, created_at)
		VALUES ($1, 'Owner', 'owner@example.test', now())`, owner)
	require.NoError(t, err)
	return owner
}

func initialBranch(t *testing.T, c *Conversations, owner id.ID, key string) Branch {
	t.Helper()
	created, err := c.Create(t.Context(), owner, key, "")
	require.NoError(t, err)
	return Branch{ID: created.BranchID, ConversationID: created.ConversationID}
}

func userMessage(text string) NewMessage {
	return NewMessage{ID: id.New(id.PrefixMessage), Role: "user", Content: text, Disposition: "complete"}
}

func TestInvalidConversationInput(t *testing.T) {
	ctx := t.Context()
	c := NewConversations(nil, time.Now)
	owner := id.New(id.PrefixUser)
	b := Branch{ID: id.New(id.PrefixBranch), ConversationID: id.New(id.PrefixConversation)}
	for _, key := range []string{"", "  ", "a\x00b", "\xff", strings.Repeat("界", 86)} {
		_, err := c.Create(ctx, owner, key, "")
		require.ErrorIs(t, err, ErrInvalidConversation)
		input := userMessage("hello")
		input.ClientMessageID = &key
		_, err = c.Append(ctx, owner, b, input)
		require.ErrorIs(t, err, ErrInvalidConversation)
	}
	for _, title := range []string{"  ", "a\x00b", "\xff", strings.Repeat("界", 201)} {
		_, err := c.Create(ctx, owner, "key", title)
		require.ErrorIs(t, err, ErrInvalidConversation)
		require.ErrorIs(t, c.Rename(ctx, owner, b.ConversationID, 0, title), ErrInvalidConversation)
	}
	_, err := c.Snapshot(ctx, owner, b.ConversationID, owner)
	require.ErrorIs(t, err, ErrInvalidConversation)
	_, _, err = c.List(ctx, owner, false, &ConversationCursor{time.Now(), b.ID}, 10)
	require.ErrorIs(t, err, ErrInvalidConversation)
	_, err = c.MarkSeen(ctx, owner, b.ConversationID, b.ID, -1)
	require.ErrorIs(t, err, ErrInvalidConversation)
	input := userMessage("hello")
	input.Role = "system"
	_, err = c.Append(ctx, owner, b, input)
	require.ErrorIs(t, err, ErrInvalidConversation)
	_, err = c.Fork(ctx, owner, b, b.ID)
	require.ErrorIs(t, err, ErrInvalidConversation)
}

func TestConversationCreationTitle(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	title := strings.Repeat("界", 200)
	created, err := c.Create(ctx, owner, "key", "  "+title+"\n")
	require.NoError(t, err)
	snapshot, err := c.Snapshot(ctx, owner, created.ConversationID, id.Nil)
	require.NoError(t, err)
	require.Equal(t, title, snapshot.Conversation.Title)
	require.Equal(t, "manual", snapshot.Conversation.TitleSource)
	require.Zero(t, snapshot.Conversation.Revision)
	require.NoError(t, c.Rename(ctx, owner, created.ConversationID, 0, "Renamed"))
	replay, err := c.Create(ctx, owner, "key", title)
	require.NoError(t, err)
	require.Equal(t, created, replay)
	_, err = c.Create(ctx, owner, "key", "Renamed")
	require.ErrorIs(t, err, ErrConversationConflict)
}

func TestConcurrentCreateAndAppend(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	const n = 8
	var receipts [n]CreatedConversation
	var errs [n]error
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-start
			receipts[i], errs[i] = c.Create(ctx, owner, "same", "")
		})
	}
	close(start)
	wg.Wait()
	receipt := receipts[0]
	for i := range n {
		require.NoError(t, errs[i])
		require.Equal(t, receipt, receipts[i])
	}
	changed, err := c.Create(ctx, owner, "same", "changed")
	require.ErrorIs(t, err, ErrConversationConflict)
	require.Zero(t, changed)
	snapshot, err := c.Snapshot(ctx, owner, receipt.ConversationID, id.Nil)
	require.NoError(t, err)
	require.Empty(t, snapshot.Messages)
	require.Equal(t, Branch{ID: receipt.BranchID, ConversationID: receipt.ConversationID}, snapshot.Branch)
	require.Equal(t, []Branch{snapshot.Branch}, snapshot.Branches)
	require.Equal(t, "initial", snapshot.Conversation.TitleSource)
	require.Zero(t, snapshot.Conversation.Revision)
	require.Zero(t, snapshot.Conversation.EventSeq)

	start = make(chan struct{})
	var branches [n]Branch
	for i := range n {
		wg.Go(func() {
			<-start
			branches[i], errs[i] = c.Append(ctx, owner, snapshot.Branch, userMessage(fmt.Sprintf("## Prompt %d\nmore", i)))
		})
	}
	close(start)
	wg.Wait()
	current, err := c.Snapshot(ctx, owner, receipt.ConversationID, id.Nil)
	require.NoError(t, err)
	require.Len(t, current.Messages, 1)
	require.Equal(t, current.Messages[0].ID, current.Branch.HeadMessageID)
	require.Equal(t, id.Nil, current.Messages[0].ParentID)
	require.Equal(t, int64(1), current.Branch.Revision)
	require.Equal(t, int64(1), current.Conversation.Revision)
	winners := 0
	for i, err := range errs {
		if err == nil {
			winners++
			require.Equal(t, branches[i], current.Branch)
			require.Equal(t, fmt.Sprintf("Prompt %d", i), current.Conversation.Title)
			require.Equal(t, "prompt", current.Conversation.TitleSource)
			continue
		}
		var conflict *BranchConflict
		require.ErrorAs(t, err, &conflict)
		require.Equal(t, current.Branch.HeadMessageID, conflict.HeadMessageID)
		require.Equal(t, current.Branch.Revision, conflict.Revision)
	}
	require.Equal(t, 1, winners)
	for _, table := range []string{"conversations", "branches", "messages", "conversation_views"} {
		var count int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count))
		require.Equal(t, 1, count, table)
	}
}

func TestConversationWriteRollback(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	c := NewConversations(db, time.Now)
	owner := conversationOwner(t, db)
	// Force errors after the first insert and after advancing the head.
	_, err := db.ExecContext(ctx, "ALTER TABLE branches ADD CONSTRAINT reject_branch CHECK (false)")
	require.NoError(t, err)
	created, err := c.Create(ctx, owner, "retry", "")
	require.Error(t, err)
	require.Zero(t, created)
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM conversations").Scan(&count))
	require.Zero(t, count)
	_, err = db.ExecContext(ctx, `ALTER TABLE branches DROP CONSTRAINT reject_branch;
		ALTER TABLE conversations ADD CONSTRAINT reject_revision CHECK (revision = 0)`)
	require.NoError(t, err)
	b := initialBranch(t, c, owner, "retry")
	m := userMessage("Reusing the reserved ID")
	_, err = c.Append(ctx, owner, b, m)
	require.Error(t, err)
	_, err = db.ExecContext(ctx, "ALTER TABLE conversations DROP CONSTRAINT reject_revision")
	require.NoError(t, err)
	advanced, err := c.Append(ctx, owner, b, m)
	require.NoError(t, err)
	require.Equal(t, int64(1), advanced.Revision)
	require.Equal(t, m.ID, advanced.HeadMessageID)
}

func TestConversationAccessAndTitles(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	owner, other := conversationOwner(t, db), conversationOwner(t, db)
	c := NewConversations(db, time.Now)
	b := initialBranch(t, c, owner, "same")
	foreign := initialBranch(t, c, other, "same")
	require.NotEqual(t, b.ConversationID, foreign.ConversationID)
	_, err := c.Snapshot(ctx, other, b.ConversationID, id.Nil)
	require.ErrorIs(t, err, ErrConversationNotFound)
	_, err = c.Snapshot(ctx, owner, b.ConversationID, foreign.ID)
	require.ErrorIs(t, err, ErrConversationNotFound)
	require.ErrorIs(t, c.SelectBranch(ctx, owner, b.ConversationID, foreign.ID), ErrConversationNotFound)
	_, err = c.MarkSeen(ctx, other, b.ConversationID, b.ID, 1)
	require.ErrorIs(t, err, ErrConversationNotFound)
	_, err = c.Append(ctx, other, b, userMessage("not mine"))
	require.ErrorIs(t, err, ErrConversationNotFound)
	require.ErrorIs(t, c.Rename(ctx, other, b.ConversationID, 0, "not mine"), ErrConversationNotFound)
	require.NoError(t, c.Rename(ctx, owner, b.ConversationID, 0, "My title"))
	require.ErrorIs(t, c.Rename(ctx, owner, b.ConversationID, 0, "Stale"), ErrConversationConflict)
	b, err = c.Append(ctx, owner, b, userMessage("# This should never win"))
	require.NoError(t, err)
	snapshot, err := c.Snapshot(ctx, owner, b.ConversationID, id.Nil)
	require.NoError(t, err)
	require.Equal(t, "My title", snapshot.Conversation.Title)
	require.Equal(t, "manual", snapshot.Conversation.TitleSource)
	require.Equal(t, int64(2), snapshot.Conversation.Revision)

	_, err = db.ExecContext(ctx, "UPDATE conversations SET archived_at = now() WHERE id = $1", b.ConversationID)
	require.NoError(t, err)
	_, err = c.Append(ctx, owner, b, userMessage("suspended"))
	require.ErrorIs(t, err, ErrArchived)
	_, err = c.Fork(ctx, owner, b, b.HeadMessageID)
	require.ErrorIs(t, err, ErrArchived)
	snapshot, err = c.Snapshot(ctx, owner, b.ConversationID, id.Nil)
	require.NoError(t, err)
	require.Len(t, snapshot.Messages, 1)
	_, err = db.ExecContext(ctx, "UPDATE conversations SET deleted_at = now() WHERE id = $1", b.ConversationID)
	require.NoError(t, err)
	_, err = c.Snapshot(ctx, owner, b.ConversationID, id.Nil)
	require.ErrorIs(t, err, ErrConversationNotFound)
	_, err = c.Create(ctx, owner, "same", "")
	require.ErrorIs(t, err, ErrConversationNotFound)
	require.ErrorIs(t, c.Rename(ctx, owner, b.ConversationID, 2, "hidden"), ErrConversationNotFound)
	require.NoError(t, NewAccounts(db, time.Now).RevokeUser(ctx, other))
	_, err = c.Create(ctx, other, "same", "")
	require.ErrorIs(t, err, ErrAccessDenied)
	_, err = c.Append(ctx, other, foreign, userMessage("disabled"))
	require.ErrorIs(t, err, ErrAccessDenied)
	_, err = c.Snapshot(ctx, other, foreign.ConversationID, id.Nil)
	require.ErrorIs(t, err, ErrConversationNotFound)
	page, _, err := c.List(ctx, other, false, nil, 10)
	require.NoError(t, err)
	require.Empty(t, page)
}

func TestConversationPagination(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	c := NewConversations(db, func() time.Time { return now })
	owner := conversationOwner(t, db)
	initialBranch(t, c, conversationOwner(t, db), "other owner")
	deleted := initialBranch(t, c, owner, "deleted")
	_, err := db.ExecContext(ctx, "UPDATE conversations SET deleted_at = now() WHERE id = $1", deleted.ConversationID)
	require.NoError(t, err)
	var active, archived []id.ID
	for i := range 10 {
		b := initialBranch(t, c, owner, fmt.Sprint(i))
		if i%2 == 0 {
			_, err := db.ExecContext(ctx, "UPDATE conversations SET archived_at = now() WHERE id = $1", b.ConversationID)
			require.NoError(t, err)
			archived = append(archived, b.ConversationID)
		} else {
			active = append(active, b.ConversationID)
		}
	}
	newest := initialBranch(t, c, owner, "newest")
	now = now.Add(time.Second)
	_, err = c.Append(ctx, owner, newest, userMessage("Move to the top"))
	require.NoError(t, err)
	for isArchived, want := range map[bool][]id.ID{true: archived, false: active} {
		slices.Sort(want)
		slices.Reverse(want)
		if !isArchived {
			want = append([]id.ID{newest.ConversationID}, want...)
		}
		var cursor *ConversationCursor
		var got []id.ID
		for {
			page, next, err := c.List(ctx, owner, isArchived, cursor, 2)
			require.NoError(t, err)
			require.LessOrEqual(t, len(page), 2)
			for _, item := range page {
				require.Equal(t, isArchived, item.ArchivedAt != nil)
				got = append(got, item.ID)
			}
			if next == nil {
				break
			}
			require.Len(t, page, 2)
			require.Less(t, len(got), len(want))
			cursor = next
		}
		require.Equal(t, want, got)
	}
}
