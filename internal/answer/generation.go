// Package answer buffers a single assistant segment inside a model activity.
package answer

import (
	"context"
	"strings"
	"time"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
)

// Generation belongs to one attempt. Keep its text and preview identity
// inside the activity, out of workflow history.
type Generation struct {
	segment database.AssistantSegment
	live    preview.Segment
	sink    preview.Publisher
	text    strings.Builder
	saved   bool
	resetAt time.Time // Nonzero until a full replacement is acknowledged.
}

// Start opens a fresh text span. Call Conversations.AssistantSaved before
// repeating model work. The coordinator owns the surrounding run lifecycle.
func Start(
	ctx context.Context,
	sink preview.Publisher,
	s database.AssistantSegment,
) *Generation {
	live := preview.Segment{
		Scope: preview.Scope{
			ConversationID: s.ConversationID,
			BranchID:       s.BranchID,
			TurnID:         s.TurnID,
		},
		ParentID:     s.ExpectedHeadID,
		MessageID:    s.MessageID,
		GenerationID: id.New(id.PrefixResponse),
	}

	g := &Generation{
		segment: s,
		live:    live,
		sink:    sink,
	}
	g.publish(ctx, live.Start())

	return g
}

// publish arms a short backoff after a missed update. The next successful
// replacement restores a known prefix for subsequent deltas.
func (g *Generation) publish(ctx context.Context, u preview.Update) {
	if preview.Notify(ctx, g.sink, u) {
		g.resetAt = time.Time{}
	} else {
		g.resetAt = time.Now().Add(time.Second)
	}
}

// Append receives a coalesced delta. Keep the complete answer locally even
// when the publisher is unavailable. No storage handle is needed here.
func (g *Generation) Append(ctx context.Context, delta string) {
	if g.saved || delta == "" {
		return
	}

	g.text.WriteString(delta)

	if g.sink == nil {
		return
	}

	if g.resetAt.IsZero() {
		g.publish(ctx, g.live.Content(delta, g.text.String()))
	} else if !time.Now().Before(g.resetAt) {
		// A timed-out publish may have reached viewers. Replace the whole
		// preview instead of guessing which suffix they are missing.
		g.publish(ctx, g.live.Reset(g.text.String()))
	}
}

// Discard asks the transport to clear only this failed generation. A
// refresh can be lost on cancellation, so a new generation must always
// replace the old preview even when no refresh arrived.
func (g *Generation) Discard(ctx context.Context) {
	preview.Notify(ctx, g.sink, g.live.Refresh())
}

// Save closes the segment only after the commit is confirmed. A competing
// generation may have won, so refresh from saved history in either case.
func (g *Generation) Save(ctx context.Context, store *database.Conversations) error {
	if g.saved {
		return nil
	}

	inserted, err := store.SaveAssistant(ctx, g.segment, g.text.String())
	if err != nil {
		return err
	}

	g.saved = true

	if inserted && g.sink != nil {
		// The answer may finish during backoff. Repair the span before
		// closing it, or fall back to a refresh of the committed answer.
		if !g.resetAt.IsZero() {
			g.publish(ctx, g.live.Reset(g.text.String()))
		}

		if g.resetAt.IsZero() {
			preview.Notify(ctx, g.sink, g.live.End())
		}
	}

	preview.Notify(ctx, g.sink, g.live.Refresh())

	return nil
}
