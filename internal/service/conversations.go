package service

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/rmorlok/chatz/internal/auth"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
)

type conversationAPI struct {
	store *database.Conversations
}

// Register after the browser guard. It supplies the owner for every request
// and checks the browser origin and CSRF proof on mutations.
func registerConversations(r *gin.Engine, store *database.Conversations) {
	api := conversationAPI{store: store}
	group := r.Group("/api/conversations")
	group.POST("", api.create)
	group.GET("", api.list)
	group.GET("/:id", api.detail)
	group.PATCH("/:id", api.rename)
	group.POST("/:id/seen", api.seen)
	group.POST("/:id/messages", api.sendMessage)
	group.POST("/:id/commands/:commandId/cancel", api.cancelInput)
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

type conversationSummary struct {
	ID             id.ID      `json:"id"`
	Title          string     `json:"title"`
	TitleSource    string     `json:"titleSource"`
	LastActivityAt time.Time  `json:"lastActivityAt"`
	ArchivedAt     *time.Time `json:"archivedAt"`
	Revision       int64      `json:"revision,string"`
	LastBranchID   id.ID      `json:"lastBranchId"`
}

func summarizeConversation(item database.Conversation) conversationSummary {
	return conversationSummary{
		ID: item.ID, Title: item.Title, TitleSource: item.TitleSource,
		LastActivityAt: item.LastActivityAt, ArchivedAt: item.ArchivedAt,
		Revision: item.Revision, LastBranchID: item.LastBranchID,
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

type chatMessage struct {
	ID             id.ID     `json:"id"`
	OriginBranchID id.ID     `json:"originBranchId"`
	ParentID       *id.ID    `json:"parentId"`
	Role           string    `json:"role"`
	Content        string    `json:"content"`
	Disposition    string    `json:"disposition"`
	CreatedAt      time.Time `json:"createdAt"`
}

func optionalID(value id.ID) *id.ID {
	if value.IsNil() {
		return nil
	}
	return &value
}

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
	heads := make([]branchHead, len(snapshot.Branches))
	for i, b := range snapshot.Branches {
		heads[i] = branchHead{
			ID: b.ID, HeadMessageID: optionalID(b.HeadMessageID), Revision: b.Revision,
			LastEventSeq: b.LastEventSeq, SeenThrough: b.SeenThrough,
		}
	}
	messages := make([]chatMessage, len(snapshot.Messages))
	for i, m := range snapshot.Messages {
		messages[i] = chatMessage{
			ID: m.ID, OriginBranchID: m.OriginBranchID, ParentID: optionalID(m.ParentID),
			Role: m.Role, Content: m.Content, Disposition: m.Disposition, CreatedAt: m.CreatedAt,
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"conversation": summarizeConversation(snapshot.Conversation),
		"branchId":     snapshot.Branch.ID,
		"branches":     heads,
		"messages":     messages,
		"through":      strconv.FormatInt(snapshot.Conversation.EventSeq, 10),
	})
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
