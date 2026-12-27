package service

import (
	"encoding/base64"
	"encoding/json/v2"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
)

func conversationBody(c *gin.Context, fields ...string) (map[string]string, bool) {
	return conversationFields(c, 4<<10, "", fields...)
}

func messageBody(c *gin.Context) (database.SendMessageInput, bool) {
	// Leave room for JSON escaping while bounding the decoded UTF-8 text separately.
	fields, ok := conversationFields(c, 512<<10, "expectedHeadId",
		"branchId", "expectedHeadId", "clientMessageId", "text", "turnId")
	head, hasHead := fields["expectedHeadId"]
	if !ok || !hasHead || fields["branchId"] == "" || fields["clientMessageId"] == "" ||
		fields["text"] == "" || len(fields["text"]) > database.MaxMessageBytes {
		return database.SendMessageInput{}, false
	}
	return database.SendMessageInput{
		BranchID: id.ID(fields["branchId"]), ExpectedHeadID: id.ID(head), TurnID: id.ID(fields["turnId"]),
		ClientMessageID: fields["clientMessageId"], Text: fields["text"],
	}, true
}

// Reject duplicate, unknown and empty fields. A nullable field maps JSON null
// to an empty string so callers can distinguish an empty head from omission.
func conversationFields(c *gin.Context, limit int64, nullable string, fields ...string) (map[string]string, bool) {
	if c.Request.URL.RawQuery != "" {
		return nil, false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, limit))
	if err != nil {
		return nil, false
	}
	if len(raw) == 0 {
		return nil, true
	}
	mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || mediaType != "application/json" || len(c.Request.Header.Values("Content-Type")) != 1 {
		return nil, false
	}
	var object map[string]*string
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return nil, false
	}
	values := make(map[string]string, len(object))
	for name, value := range object {
		if !slices.Contains(fields, name) {
			return nil, false
		}
		switch {
		case value == nil && name == nullable:
			values[name] = ""
		case value == nil || *value == "":
			return nil, false
		default:
			values[name] = *value
		}
	}
	return values, true
}

func conversationQuery(c *gin.Context, fields ...string) (url.Values, bool) {
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		return nil, false
	}
	for name, values := range query {
		if !slices.Contains(fields, name) || len(values) != 1 || values[0] == "" {
			return nil, false
		}
	}
	return query, true
}

// The cursor is only a sort position. The owner always comes from the
// session, and PostgreSQL applies owner and visibility filters on every page.
func conversationCursor(after *database.ConversationCursor) *string {
	if after == nil {
		return nil
	}
	value := after.LastActivityAt.UTC().Format(time.RFC3339Nano) + "/" + after.ID.String()
	encoded := base64.RawURLEncoding.EncodeToString([]byte(value))
	return &encoded
}

func parseConversationCursor(value string) (*database.ConversationCursor, error) {
	if value == "" {
		return nil, nil
	}
	if len(value) > 80 {
		return nil, database.ErrInvalidConversation
	}
	data, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return nil, database.ErrInvalidConversation
	}
	stamp, key, _ := strings.Cut(string(data), "/")
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || at.IsZero() || at.Nanosecond()%1000 != 0 || id.ID(key).ValidatePrefix(id.PrefixConversation) != nil {
		return nil, database.ErrInvalidConversation
	}
	cursor := &database.ConversationCursor{LastActivityAt: at, ID: id.ID(key)}
	if *conversationCursor(cursor) != value {
		return nil, database.ErrInvalidConversation
	}
	return cursor, nil
}
