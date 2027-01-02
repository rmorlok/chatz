package service

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/rmorlok/chatz/internal/auth"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
)

// conversationAPI serves the owner's saved chat and an optional live view.
// PostgreSQL authorizes the request before the handler reads any preview.
type conversationAPI struct {
	store   *database.Conversations
	live    *liveDelivery
	streams context.Context // Cancelled at shutdown to detach long-lived requests.
}

// registerConversations installs the routes after the browser guard, which
// supplies the owner and checks the origin and CSRF proof on mutations.
func registerConversations(streams context.Context, r *gin.Engine, store *database.Conversations, live *liveDelivery) {
	api := conversationAPI{store: store, live: live, streams: streams}
	group := r.Group("/api/conversations")
	group.POST("", api.create)
	group.GET("", api.list)
	group.GET("/:id", api.detail)
	group.GET("/:id/events", api.events)
	group.PATCH("/:id", api.rename)
	group.POST("/:id/seen", api.seen)
	group.POST("/:id/messages", api.sendMessage)
	group.POST("/:id/commands/:commandId/cancel", api.cancelInput)
	group.POST("/:id/turns/:turnId/retry", api.retryTurn)
}

func conversationError(c *gin.Context, err error) {
	status, code := http.StatusServiceUnavailable, "conversations_unavailable"
	var admitted *database.InputAdmittedError
	switch {
	case errors.Is(err, database.ErrAccessDenied):
		status, code = http.StatusUnauthorized, "unauthorized"
	case errors.Is(err, database.ErrConversationNotFound):
		status, code = http.StatusNotFound, "conversation_not_found"
	case errors.As(err, &admitted):
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "input_admitted", "turnId": admitted.TurnID})
		return
	case errors.Is(err, database.ErrConversationConflict), errors.Is(err, database.ErrArchived):
		status, code = http.StatusConflict, "conversation_conflict"
	case errors.Is(err, database.ErrInvalidConversation):
		status, code = http.StatusUnprocessableEntity, "invalid_conversation"
	}
	c.AbortWithStatusJSON(status, gin.H{"error": code})
}

func (a conversationAPI) sendMessage(c *gin.Context) {
	keys := c.Request.Header.Values("Idempotency-Key")
	input, ok := messageBody(c)
	if len(keys) != 1 || !ok {
		conversationError(c, database.ErrInvalidConversation)
		return
	}
	receipt, err := a.store.SendMessage(c.Request.Context(), auth.Session(c).UserID, id.ID(c.Param("id")), keys[0], input)
	if err != nil {
		conversationError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, receipt)
}

func (a conversationAPI) cancelInput(c *gin.Context) {
	keys := c.Request.Header.Values("Idempotency-Key")
	if _, ok := conversationBody(c); len(keys) != 1 || !ok {
		conversationError(c, database.ErrInvalidConversation)
		return
	}
	err := a.store.CancelInput(c.Request.Context(), auth.Session(c).UserID,
		id.ID(c.Param("id")), id.ID(c.Param("commandId")), keys[0])
	if err != nil {
		conversationError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// retryTurn queues a fresh turn from the original turn's saved input. Only
// the server chooses the input and branch, so the request carries no history.
// The receipt lets this tab select the destination even before admission.
func (a conversationAPI) retryTurn(c *gin.Context) {
	keys := c.Request.Header.Values("Idempotency-Key")
	if _, ok := conversationBody(c); len(keys) != 1 || !ok {
		conversationError(c, database.ErrInvalidConversation)
		return
	}
	receipt, err := a.store.RetryTurn(c.Request.Context(), auth.Session(c).UserID,
		id.ID(c.Param("id")), id.ID(c.Param("turnId")), keys[0])
	if err != nil {
		conversationError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, receipt)
}

func (a conversationAPI) create(c *gin.Context) {
	keys := c.Request.Header.Values("Idempotency-Key")
	body, ok := conversationBody(c, "title")
	if len(keys) != 1 || !ok {
		conversationError(c, database.ErrInvalidConversation)
		return
	}
	created, err := a.store.Create(c.Request.Context(), auth.Session(c).UserID, keys[0], body["title"])
	if err != nil {
		conversationError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"conversationId": created.ConversationID, "branchId": created.BranchID})
}

// conversationSummary keeps sidebar destinations separate from the saved
// selection so a read retry branch stays reachable without moving other tabs.
type conversationSummary struct {
	ID                 id.ID      `json:"id"`
	Title              string     `json:"title"`
	TitleSource        string     `json:"titleSource"`
	LastActivityAt     time.Time  `json:"lastActivityAt"`
	ArchivedAt         *time.Time `json:"archivedAt"`
	Revision           int64      `json:"revision,string"`
	LastBranchID       id.ID      `json:"lastBranchId"`
	LastActiveBranchID *id.ID     `json:"lastActiveBranchId"`
	Status             string     `json:"status"`
	Unread             bool       `json:"unread"`
	UnreadBranchID     *id.ID     `json:"unreadBranchId"`
}

// summarizeConversation gives the sidebar and the detail view the same
// saved progress information without leaking internal execution counters.
func summarizeConversation(item database.Conversation) conversationSummary {
	return conversationSummary{
		ID: item.ID, Title: item.Title, TitleSource: item.TitleSource,
		LastActivityAt: item.LastActivityAt, ArchivedAt: item.ArchivedAt,
		Revision: item.Revision, LastBranchID: item.LastBranchID,
		LastActiveBranchID: optionalID(item.LastActiveBranchID),
		Status:             item.Status, Unread: !item.UnreadBranchID.IsNil(),
		UnreadBranchID: optionalID(item.UnreadBranchID),
	}
}

func (a conversationAPI) list(c *gin.Context) {
	query, ok := conversationQuery(c, "archived", "after", "limit")
	archived := query.Get("archived")
	if !ok || (archived != "" && archived != "true" && archived != "false") {
		conversationError(c, database.ErrInvalidConversation)
		return
	}
	limit := 30
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 8)
		if err != nil || n < 1 || n > 100 {
			conversationError(c, database.ErrInvalidConversation)
			return
		}
		limit = int(n)
	}
	after, err := parseConversationCursor(query.Get("after"))
	if err != nil {
		conversationError(c, err)
		return
	}
	items, next, err := a.store.List(c.Request.Context(), auth.Session(c).UserID, archived == "true", after, limit)
	if err != nil {
		conversationError(c, err)
		return
	}
	page := make([]conversationSummary, len(items))
	for i, item := range items {
		page[i] = summarizeConversation(item)
	}
	c.JSON(http.StatusOK, gin.H{"conversations": page, "nextCursor": conversationCursor(next)})
}

// Project only browser-visible fields. Decimal strings preserve bigint
// revisions and event sequences across a round trip through JavaScript.
type branchHead struct {
	ID            id.ID  `json:"id"`
	HeadMessageID *id.ID `json:"headMessageId"`
	Revision      int64  `json:"revision,string"`
	LastEventSeq  int64  `json:"lastEventSeq,string"`
	SeenThrough   int64  `json:"seenThrough,string"`
}

// chatMessage identifies a committed transcript item. A promoted input
// keeps its client correlation key so a reconnect can replace a local echo.
type chatMessage struct {
	ID              id.ID     `json:"id"`
	OriginBranchID  id.ID     `json:"originBranchId"`
	ParentID        *id.ID    `json:"parentId"`
	TurnID          *id.ID    `json:"turnId"`
	ClientMessageID *string   `json:"clientMessageId"`
	Role            string    `json:"role"`
	Content         string    `json:"content"`
	Disposition     string    `json:"disposition"`
	CreatedAt       time.Time `json:"createdAt"`
}

// queuedInput is an accepted prompt awaiting promotion. Its command ID
// identifies the withdrawal target and its message ID survives promotion.
type queuedInput struct {
	CommandID       id.ID     `json:"commandId"`
	CommandSeq      int64     `json:"commandSeq,string"`
	MessageID       id.ID     `json:"messageId"`
	ClientMessageID string    `json:"clientMessageId"`
	BranchID        id.ID     `json:"branchId"`
	TargetTurnID    *id.ID    `json:"targetTurnId"`
	Content         string    `json:"content"`
	CreatedAt       time.Time `json:"createdAt"`
}

// chatTurn describes the selected branch's running or most recent turn.
// Terminal state and the safe reason code survive missed live notifications.
type chatTurn struct {
	ID          id.ID      `json:"id"`
	BranchID    id.ID      `json:"branchId"`
	InputHeadID *id.ID     `json:"inputHeadId"`
	State       string     `json:"state"`
	Reason      string     `json:"reason,omitempty"`
	StartedAt   time.Time  `json:"startedAt"`
	EndedAt     *time.Time `json:"endedAt"`
}

// chatDraft is a provisional answer. Its cursor marks the last text update
// and may precede later status events in the conversation stream.
type chatDraft struct {
	BranchID     id.ID  `json:"branchId"`
	TurnID       id.ID  `json:"turnId"`
	ParentID     id.ID  `json:"parentId"`
	MessageID    id.ID  `json:"messageId"`
	GenerationID id.ID  `json:"generationId"`
	Text         string `json:"text"`
	StreamCursor string `json:"streamCursor"`
}

// conversationDetail keeps the durable read marker (Through) separate
// from the optional Redis cursor used to resume best-effort delivery.
type conversationDetail struct {
	Conversation conversationSummary `json:"conversation"`
	BranchID     id.ID               `json:"branchId"`
	Branches     []branchHead        `json:"branches"`
	Messages     []chatMessage       `json:"messages"`
	QueuedInputs []queuedInput       `json:"queuedInputs"`
	RetryQueued  bool                `json:"retryQueued,omitempty"` // A retry reuses an existing prompt.
	Turn         *chatTurn           `json:"turn"`
	Through      int64               `json:"through,string"`
	Draft        *chatDraft          `json:"draft,omitempty"`
	StreamCursor string              `json:"streamCursor,omitempty"`
}

// optionalID represents an absent reference as a JSON null.
func optionalID(value id.ID) *id.ID {
	if value.IsNil() {
		return nil
	}
	return &value
}

// detail reads the authorized branch in one database snapshot. Preview
// lookup happens after the transaction and can fail independently.
func (a conversationAPI) detail(c *gin.Context) {
	query, ok := conversationQuery(c, "branch")
	if !ok {
		conversationError(c, database.ErrInvalidConversation)
		return
	}
	snapshot, err := a.store.Snapshot(c.Request.Context(), auth.Session(c).UserID, id.ID(c.Param("id")), id.ID(query.Get("branch")))
	if err != nil {
		conversationError(c, err)
		return
	}
	result := conversationDetail{
		Conversation: summarizeConversation(snapshot.Conversation),
		BranchID:     snapshot.Branch.ID, Through: snapshot.Conversation.EventSeq,
		Branches:     make([]branchHead, len(snapshot.Branches)),
		Messages:     make([]chatMessage, len(snapshot.Messages)),
		QueuedInputs: make([]queuedInput, len(snapshot.QueuedInputs)),
		RetryQueued:  snapshot.RetryQueued,
	}
	for i, b := range snapshot.Branches {
		result.Branches[i] = branchHead{
			ID: b.ID, HeadMessageID: optionalID(b.HeadMessageID), Revision: b.Revision,
			LastEventSeq: b.LastEventSeq, SeenThrough: b.SeenThrough,
		}
	}
	for i, m := range snapshot.Messages {
		result.Messages[i] = chatMessage{
			ID: m.ID, OriginBranchID: m.OriginBranchID, ParentID: optionalID(m.ParentID),
			TurnID: optionalID(m.TurnID), ClientMessageID: m.ClientMessageID,
			Role: m.Role, Content: m.Content, Disposition: m.Disposition, CreatedAt: m.CreatedAt,
		}
	}
	for i, input := range snapshot.QueuedInputs {
		result.QueuedInputs[i] = queuedInput{
			CommandID: input.CommandID, CommandSeq: input.CommandSeq,
			MessageID: input.MessageID, ClientMessageID: input.ClientMessageID,
			BranchID: input.BranchID, TargetTurnID: optionalID(input.TargetTurnID),
			Content: input.Content, CreatedAt: input.CreatedAt,
		}
	}
	if t := snapshot.Turn; t != nil {
		result.Turn = &chatTurn{
			ID: t.ID, BranchID: t.BranchID, InputHeadID: optionalID(t.InputHeadID),
			State: t.State, Reason: t.Reason, StartedAt: t.StartedAt, EndedAt: t.EndedAt,
		}
	}
	result.Draft, result.StreamCursor = a.overlay(c.Request.Context(), snapshot)
	c.JSON(http.StatusOK, result)
}

// overlay accepts text only for the running turn on the selected branch.
// A Redis outage or an inconsistent baseline leaves the saved view usable.
func (a conversationAPI) overlay(ctx context.Context, saved database.ConversationSnapshot) (*chatDraft, string) {
	if a.live == nil || saved.Conversation.ArchivedAt != nil {
		return nil, ""
	}
	// Saving a response advances the head before the turn closes. Ask
	// only for a cursor once the original input is no longer the head.
	scope := preview.Scope{ConversationID: saved.Conversation.ID, BranchID: saved.Branch.ID}
	if t := saved.Turn; t != nil && t.State == "running" && t.BranchID == scope.BranchID && t.InputHeadID == saved.Branch.HeadMessageID {
		scope.TurnID = t.ID
	}
	live, err := a.live.snapshots.Snapshot(ctx, scope)
	if err != nil || live.Cursor == "" {
		return nil, ""
	}
	d := live.Draft
	if d == nil || scope.TurnID.IsNil() {
		return nil, live.Cursor
	}
	// Never attach a suffix to a discarded prefix. Wait for a fresh
	// snapshot if the draft disagrees with committed ancestry.
	if d.Scope != scope || d.ParentID != saved.Branch.HeadMessageID {
		return nil, ""
	}
	for _, message := range saved.Messages {
		if message.ID == d.MessageID {
			return nil, ""
		}
	}
	return &chatDraft{
		BranchID: d.BranchID, TurnID: d.TurnID, ParentID: d.ParentID,
		MessageID: d.MessageID, GenerationID: d.GenerationID, Text: d.Text,
		StreamCursor: d.Cursor,
	}, live.Cursor
}

func (a conversationAPI) rename(c *gin.Context) {
	body, ok := conversationBody(c, "revision", "title")
	revision, err := strconv.ParseUint(body["revision"], 10, 63)
	if !ok || err != nil {
		conversationError(c, database.ErrInvalidConversation)
		return
	}
	err = a.store.Rename(c.Request.Context(), auth.Session(c).UserID, id.ID(c.Param("id")), int64(revision), body["title"])
	if err != nil {
		conversationError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (a conversationAPI) seen(c *gin.Context) {
	body, ok := conversationBody(c, "branchId", "through")
	through, err := strconv.ParseUint(body["through"], 10, 63)
	if !ok || err != nil {
		conversationError(c, database.ErrInvalidConversation)
		return
	}
	seen, err := a.store.MarkSeen(c.Request.Context(), auth.Session(c).UserID, id.ID(c.Param("id")), id.ID(body["branchId"]), int64(through))
	if err != nil {
		conversationError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"seenThrough": strconv.FormatInt(seen, 10)})
}
