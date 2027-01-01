// Package preview defines the worker's best-effort updates for live viewers.
// It has no dependency on a database, workflow or particular transport.
package preview

import (
	"context"
	"time"

	"github.com/rmorlok/chatz/internal/id"
)

// Publisher appends a frame and, for a text update, refreshes the matching
// draft. Implementations must honor the deadline, fail fast during outages
// and clear only the generation named by a segment end or refresh.
type Publisher interface {
	Publish(context.Context, Update) error
}

// Notify reports whether publication succeeded so a producer can back off.
// Losing a hint must never fail model work or change a committed result.
func Notify(ctx context.Context, p Publisher, u Update) bool {
	if p == nil || ctx.Err() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	return p.Publish(ctx, u) == nil
}

// Update marshals to the event name and data of one SSE frame. Routing and
// draft data stay internal. The transport assigns the stream cursor.
type Update struct {
	ConversationID id.ID  `json:"-"`
	Draft          *Draft `json:"-"`
	// AttemptOrder sorts competing starts and resets for the same turn.
	// The worker combines the schedule time with the attempt number.
	AttemptOrder string `json:"-"`
	Name         string `json:"event"`
	Data         Frame  `json:"data"`
}

type Frame struct {
	Version      int   `json:"v"`
	BranchID     id.ID `json:"branchId"`
	TurnID       id.ID `json:"turnId,omitempty"`
	GenerationID id.ID `json:"generationId,omitempty"`
	Event        Event `json:"event"`
}

// Event is the supported subset of AG-UI 1.0 plus Chatz lifecycle hints.
// Only text deltas and resets carry generated content. Never copy raw provider events.
type Event struct {
	Type            string   `json:"type"`
	ProtocolVersion string   `json:"protocolVersion,omitempty"`
	ThreadID        id.ID    `json:"threadId,omitempty"`
	RunID           id.ID    `json:"runId,omitempty"`
	MessageID       id.ID    `json:"messageId,omitempty"`
	Role            string   `json:"role,omitempty"`
	Delta           string   `json:"delta,omitempty"`
	Text            string   `json:"text,omitempty"`
	Outcome         *Outcome `json:"outcome,omitempty"`
	Usage           []Usage  `json:"usage,omitempty"`
	Code            string   `json:"code,omitempty"`
	Message         string   `json:"message,omitempty"`
	CommandID       id.ID    `json:"commandId,omitempty"`
	CommandSeq      int64    `json:"commandSeq,string,omitempty"`
	Status          string   `json:"status,omitempty"`
}

type Outcome struct {
	Type string `json:"type"`
}

// Usage is aggregated per provider and model for a run. Unknown counts
// stay absent, distinct from an explicitly reported zero.
type Usage struct {
	Provider     string `json:"provider,omitempty"`
	Model        string `json:"model,omitempty"`
	InputTokens  *int64 `json:"inputTokens,omitempty"`
	OutputTokens *int64 `json:"outputTokens,omitempty"`
	TotalTokens  *int64 `json:"totalTokens,omitempty"`
}

// Scope may omit TurnID for input waiting for its first turn.
type Scope struct {
	ConversationID, BranchID, TurnID id.ID
}

func (s Scope) frame(name string, event Event) Update {
	return Update{ConversationID: s.ConversationID, Name: name,
		Data: Frame{Version: 1, BranchID: s.BranchID, TurnID: s.TurnID, Event: event}}
}

func (s Scope) Queued(command, message id.ID, seq int64) Update {
	return s.frame("chatz", Event{Type: "INPUT_QUEUED", CommandID: command, MessageID: message, CommandSeq: seq})
}

func (s Scope) Promoted(message id.ID) Update {
	return s.frame("chatz", Event{Type: "INPUT_PROMOTED", MessageID: message})
}

func (s Scope) Status(status string) Update {
	return s.frame("chatz", Event{Type: "TURN_STATUS", Status: status})
}

func (s Scope) Refresh() Update {
	return s.frame("chatz", Event{Type: "REFRESH"})
}

func (s Scope) RunStarted() Update {
	return s.frame("agui", Event{Type: "RUN_STARTED", ProtocolVersion: "1.0", ThreadID: s.BranchID, RunID: s.TurnID})
}

func (s Scope) RunFinished(cancelled bool, usage ...Usage) Update {
	outcome := &Outcome{Type: "success"}
	if cancelled {
		outcome.Type = "cancelled"
	}
	return s.frame("agui", Event{Type: "RUN_FINISHED", ThreadID: s.BranchID, RunID: s.TurnID, Outcome: outcome, Usage: usage})
}

func (s Scope) RunError(usage ...Usage) Update {
	return s.frame("agui", Event{Type: "RUN_ERROR", Code: "generation_failed",
		Message: "The assistant could not finish the answer.", Usage: usage})
}

// Segment identifies one provisional generation. The message ID survives a
// retry. The generation ID changes, even when the model repeats the same text.
type Segment struct {
	Scope
	ParentID, MessageID, GenerationID id.ID
}

// Draft supplements the branch, turn, generation and message IDs in the
// frame. Full text lets a later update repair a missed delta.
type Draft struct {
	ParentID id.ID
	Text     string
}

func (s Segment) update(name string, event Event, draft *Draft) Update {
	event.MessageID = s.MessageID
	u := s.frame(name, event)
	u.Data.GenerationID = s.GenerationID
	u.Draft = draft
	return u
}

func (s Segment) Start() Update {
	return s.update("agui", Event{Type: "TEXT_MESSAGE_START", Role: "assistant"}, &Draft{ParentID: s.ParentID})
}

func (s Segment) Content(delta, accumulated string) Update {
	return s.update("agui", Event{Type: "TEXT_MESSAGE_CONTENT", Delta: delta}, &Draft{ParentID: s.ParentID, Text: accumulated})
}

// Reset opens or replaces this generation's preview, even if the viewer
// missed the start or received a delta whose acknowledgement was lost.
func (s Segment) Reset(text string) Update {
	return s.update("chatz", Event{Type: "TEXT_RESET", Role: "assistant", Text: text}, &Draft{ParentID: s.ParentID, Text: text})
}

func (s Segment) End() Update {
	return s.update("agui", Event{Type: "TEXT_MESSAGE_END"}, nil)
}

// Refresh asks viewers to read the saved answer and lets the adapter
// discard this generation even when another attempt won the save.
func (s Segment) Refresh() Update {
	return s.update("chatz", Event{Type: "REFRESH"}, nil)
}
