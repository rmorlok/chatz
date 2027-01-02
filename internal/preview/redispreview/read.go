package redispreview

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
)

const (
	readTimeout = 250 * time.Millisecond
	maxBlock    = 2 * time.Second
	batchSize   = 32
)

// Draft is a provisional assistant message. Cursor identifies the last
// frame reflected in Text and can precede later status notifications.
type Draft struct {
	preview.Segment
	Text   string
	Cursor string
}

// Snapshot pairs the latest conversation cursor with a possible overlay
// for the selected branch and running turn. The caller must also check the
// saved head against ParentID and give a committed message precedence.
// An empty Cursor means the stream references a missing draft. Wait for
// the next periodic snapshot instead of reconnecting in a reset loop.
type Snapshot struct {
	Cursor string
	Draft  *Draft
}

// Snapshot reads the stream tail and any requested draft together without
// extending their lifetimes. An empty TurnID skips the overlay, but the
// cursor still needs a valid baseline for the stream's open turn.
func (s *Store) Snapshot(ctx context.Context, scope preview.Scope) (Snapshot, error) {
	if err := scope.ConversationID.ValidatePrefix(id.PrefixConversation); err != nil {
		return Snapshot{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	var tail *redis.XMessageSliceCmd
	var draft *redis.MapStringStringCmd
	_, err := s.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		tail = p.XRevRangeN(ctx, streamKey(scope.ConversationID), "+", "-", 1)
		if !scope.TurnID.IsNil() {
			draft = p.HGetAll(ctx, draftKey(scope))
		}
		return nil
	})
	if err != nil {
		return Snapshot{}, err
	}
	if len(tail.Val()) == 0 {
		return Snapshot{Cursor: emptyCursor}, nil
	}

	last := tail.Val()[0]
	result := Snapshot{Cursor: last.ID}
	if last.Values["open"] != "1" {
		return result, nil
	}
	if draft == nil || last.Values["turn"] != scope.TurnID.String() {
		// Saved state may have moved on while Redis missed the terminal
		// events. Check only the generation of the turn Read will follow.
		ok, err := s.hasOpenDraft(ctx, scope.ConversationID, last)
		if err != nil || !ok {
			return Snapshot{}, err
		}
		return result, nil
	}
	fields := draft.Val()
	if fields["gen"] != last.Values["gen"] {
		// The stream can outlive the draft. Its last cursor would send a
		// reader straight back here until a new baseline is available.
		return Snapshot{}, nil
	}
	d := &Draft{
		Segment: preview.Segment{
			Scope: scope, ParentID: id.ID(fields["parent"]),
			MessageID: id.ID(fields["message"]), GenerationID: id.ID(fields["gen"]),
		},
		Cursor: fields["cursor"], Text: fields["text"],
	}
	if fields["branch"] == scope.BranchID.String() &&
		d.GenerationID.ValidatePrefix(id.PrefixResponse) == nil && d.MessageID.ValidatePrefix(id.PrefixMessage) == nil &&
		d.ParentID.ValidatePrefix(id.PrefixMessage) == nil && validCursor(d.Cursor) {
		result.Draft = d
	}
	return result, nil
}

// Event is one frame with its Redis-assigned ID. Draft text and delivery
// metadata used by the publisher are never included in the frame.
type Event struct {
	Cursor string
	preview.Update
}

// Batch contains events strictly after the supplied cursor. Reset means
// discard the provisional view and load a fresh authorized snapshot.
// An empty batch without Reset is a normal idle interval.
type Batch struct {
	Events []Event
	Reset  bool
}

// Read follows an existing conversation independently of other viewers.
// The caller authorizes access and retains the last delivered cursor. A
// zero wait polls once. No read submits commands or acknowledges messages.
func (s *Store) Read(ctx context.Context, conversation id.ID, after string, block time.Duration) (Batch, error) {
	if err := conversation.ValidatePrefix(id.PrefixConversation); err != nil {
		return Batch{}, err
	}
	if !validCursor(after) {
		return Batch{Reset: true}, nil
	}
	batch, err := s.replay(ctx, conversation, after)
	if err != nil || batch.Reset || len(batch.Events) > 0 || block <= 0 {
		return batch, err
	}

	// XREAD is only a wake-up. Block for a bounded interval even when
	// a caller supplies a sub-millisecond delay (BLOCK 0 waits forever).
	// Read from the exact cursor so a publish between checks wakes us too.
	block = max(time.Millisecond, min(block, maxBlock))
	wait, cancel := context.WithTimeout(ctx, block+readTimeout)
	defer cancel()
	err = s.client.XRead(wait, &redis.XReadArgs{
		Streams: []string{streamKey(conversation), after}, Block: block, Count: 1,
	}).Err()
	if err != nil && !errors.Is(err, redis.Nil) {
		return Batch{}, err
	}

	// The stream may have been trimmed, replaced or expired while waiting.
	// Verify continuity again even after a quiet interval.
	return s.replay(ctx, conversation, after)
}

// replay reads a bounded suffix, including the anchor entry. Redis IDs
// need not be consecutive, so check the actual predecessor recorded by
// each append rather than guessing what the next ID should have been.
func (s *Store) replay(ctx context.Context, conversation id.ID, after string) (Batch, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	key := streamKey(conversation)
	var page, tail *redis.XMessageSliceCmd
	_, err := s.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		page = p.XRangeN(ctx, key, after, "+", batchSize+1)
		tail = p.XRevRangeN(ctx, key, "+", "-", 1)
		return nil
	})
	if err != nil {
		return Batch{}, err
	}
	if len(tail.Val()) == 0 {
		return Batch{Reset: after != emptyCursor}, nil
	}

	// A cursor on a status hint still belongs to the preview that was
	// active then. Do not splice a newer generation onto that prefix.
	last := tail.Val()[0]
	entries := page.Val()
	if after != emptyCursor {
		if len(entries) == 0 || entries[0].ID != after {
			return Batch{Reset: true}, nil
		}
	}
	for _, entry := range entries {
		if entry.Values["open"] == "1" && entry.Values["gen"] != last.Values["gen"] {
			return Batch{Reset: true}, nil
		}
	}
	if after != emptyCursor {
		entries = entries[1:]
	}

	// A quiet model can outlive its draft. A terminal frame no longer
	// requires a draft and remains replayable after matching cleanup.
	if last.Values["open"] == "1" {
		ok, err := s.hasOpenDraft(ctx, conversation, last)
		if err != nil {
			return Batch{}, err
		}
		if !ok {
			return Batch{Reset: true}, nil
		}
	}

	var batch Batch
	for _, entry := range entries[:min(len(entries), batchSize)] {
		frame, _ := entry.Values["frame"].(string)
		var u preview.Update
		if entry.Values["prev"] != after || json.Unmarshal([]byte(frame), &u) != nil ||
			u.Data.Version != 1 || (u.Name != "chatz" && u.Name != "agui") {
			return Batch{Reset: true}, nil
		}
		u.ConversationID = conversation
		batch.Events = append(batch.Events, Event{Cursor: entry.ID, Update: u})
		after = entry.ID
	}
	return batch, nil
}

// hasOpenDraft checks the generation named by an open stream tail without
// loading another turn's text. A missing or replaced draft invalidates
// the cursor. Redis failures propagate to the caller.
func (s *Store) hasOpenDraft(ctx context.Context, conversation id.ID, last redis.XMessage) (bool, error) {
	turn, _ := last.Values["turn"].(string)
	scope := preview.Scope{ConversationID: conversation, TurnID: id.ID(turn)}
	if scope.TurnID.ValidatePrefix(id.PrefixTurn) != nil {
		return false, nil
	}
	gen, err := s.client.HGet(ctx, draftKey(scope), "gen").Result()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return gen == last.Values["gen"], nil
}

// validCursor accepts only explicit Redis stream IDs. Special Redis range
// selectors and partial IDs would silently change the caller's baseline.
func validCursor(cursor string) bool {
	ms, seq, found := strings.Cut(cursor, "-")
	if !found || len(cursor) > 41 {
		return false
	}
	for _, part := range []string{ms, seq} {
		if _, err := strconv.ParseUint(part, 10, 64); err != nil || len(part) > 1 && part[0] == '0' {
			return false
		}
	}
	return true
}
