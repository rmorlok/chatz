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

// Creation, rename and seen requests are small flat objects of strings.
// Reject repeated fields as well as unknown ones so a request has a single
// interpretation, including when checking a creation key on another replica.
func conversationBody(c *gin.Context, fields ...string) (map[string]string, bool) {
	if c.Request.URL.RawQuery != "" {
		return nil, false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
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
	var values map[string]string
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return nil, false
	}
	for name, value := range values {
		if value == "" || !slices.Contains(fields, name) {
			return nil, false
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
