package service

import (
	"encoding/base64"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database"
)

func TestConversationCursor(t *testing.T) {
	position := database.ConversationCursor{
		LastActivityAt: time.Date(2026, 10, 1, 0, 0, 0, 123456000, time.UTC),
		ID:             "cnv_7Ks9mPqR2xvN3bXY",
	}
	cursor := *conversationCursor(&position)
	decoded, err := parseConversationCursor(cursor)
	require.NoError(t, err)
	require.Equal(t, &position, decoded)
	require.Nil(t, conversationCursor(nil))
	decoded, err = parseConversationCursor("")
	require.NoError(t, err)
	require.Nil(t, decoded)

	encode := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for _, invalid := range []string{
		"?", cursor + "\n", strings.Repeat("A", 1000),
		encode("2026-10-01T00:00:00Z/brn_7Ks9mPqR2xvN3bXY"),
		encode("2026-10-01T00:00:00.123456789Z/" + position.ID.String()),
		encode("invalid/" + position.ID.String()),
	} {
		_, err := parseConversationCursor(invalid)
		require.ErrorIs(t, err, database.ErrInvalidConversation)
	}
}

func TestConversationBody(t *testing.T) {
	read := func(body, mime string) (map[string]string, bool) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", chats, strings.NewReader(body))
		c.Request.Header.Set("Content-Type", mime)
		return conversationBody(c, "title")
	}
	const valid = `{"title":"Hello 🌍"}`
	values, ok := read(valid, "application/json; charset=utf-8")
	require.True(t, ok)
	require.Equal(t, "Hello 🌍", values["title"])
	_, ok = read(valid, "text/plain")
	require.False(t, ok)
	for _, body := range []string{
		"null", "[]", "{} {}", `{"title":null}`, `{"title":42}`, `{"Title":"A"}`,
		`{"title":"A","title":"B"}`, `{"title":"A","ownerId":"user"}`,
		`{"title":"` + "\xff" + `"}`, valid + strings.Repeat(" ", 4096),
	} {
		_, ok := read(body, "application/json")
		require.False(t, ok)
	}
}

func TestMessageBody(t *testing.T) {
	read := func(body string) (database.SendMessageInput, bool) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", chats, strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		return messageBody(c)
	}
	const prefix = `{"branchId":"brn_7Ks9mPqR2xvN3bXY","clientMessageId":"client","text":"`
	const valid = prefix + `  hello 🌍  ","expectedHeadId":null}`
	input, ok := read(valid)
	require.True(t, ok)
	require.Equal(t, database.SendMessageInput{
		BranchID: "brn_7Ks9mPqR2xvN3bXY", ClientMessageID: "client", Text: "  hello 🌍  ",
	}, input)
	input, ok = read(prefix + `follow-up","expectedHeadId":"msg_7Ks9mPqR2xvN3bXY","turnId":"trn_7Ks9mPqR2xvN3bXY"}`)
	require.True(t, ok)
	require.Equal(t, "msg_7Ks9mPqR2xvN3bXY", input.ExpectedHeadID.String())
	require.Equal(t, "trn_7Ks9mPqR2xvN3bXY", input.TurnID.String())

	// Even fully escaped ASCII text at the decoded limit must fit.
	input, ok = read(prefix + strings.Repeat(`\u0061`, database.MaxMessageBytes) + `","expectedHeadId":null}`)
	require.True(t, ok)
	require.Len(t, input.Text, database.MaxMessageBytes)
	for _, invalid := range []string{
		"", "null", "{}", prefix + `hello"}`, prefix + `hello","expectedHeadId":""}`,
		prefix + `hello","expectedHeadId":null,"turnId":null}`,
		prefix + `hello","expectedHeadId":null,"expectedHeadId":null}`,
		prefix + `hello","expectedHeadId":null,"text":"again"}`,
		prefix + `hello","expectedHeadId":null,"role":"system"}`,
		prefix + `hello","expectedHeadId":null,"tools":[]}`,
		prefix + strings.Repeat("🌍", database.MaxMessageBytes/4) + `a","expectedHeadId":null}`,
		valid + strings.Repeat(" ", 512<<10),
	} {
		_, ok := read(invalid)
		require.False(t, ok)
	}
}

func TestConversationErrorDoesNotEchoStorageFailures(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	conversationError(c, errors.New("storage error with private content"))
	require.Equal(t, 503, w.Code)
	require.JSONEq(t, `{"error":"conversations_unavailable"}`, w.Body.String())
}
