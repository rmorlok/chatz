package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
)

type messageReceipt struct {
	MessageID, CommandID id.ID
	CommandSeq           string
}

func sendBody(branch id.ID, text string) string {
	return fmt.Sprintf(`{"branchId":"%s","expectedHeadId":null,"clientMessageId":"first","text":%q}`, branch, text)
}

func TestMessageReceiptAndWithdrawal(t *testing.T) {
	// The fixture runs the authenticated API and PostgreSQL with no worker.
	f := newConversationFixture(t)
	alice, ctx := f.alice, t.Context()
	a, err := f.store.Create(ctx, alice.owner, "chat", "")
	require.NoError(t, err)
	path := chats + "/" + a.ConversationID.String()
	body := sendBody(a.BranchID, "# **Question**\nprivate details")
	result := alice.request("POST", path+"/messages", "send", body, 202)
	var receipt messageReceipt
	require.NoError(t, json.Unmarshal([]byte(result), &receipt))
	require.NoError(t, receipt.MessageID.ValidatePrefix(id.PrefixMessage))
	require.NoError(t, receipt.CommandID.ValidatePrefix(id.PrefixCommand))
	require.JSONEq(t, fmt.Sprintf(`{"messageId":"%s","commandId":"%s","commandSeq":"1"}`,
		receipt.MessageID, receipt.CommandID), result)
	require.JSONEq(t, result, alice.request("POST", path+"/messages", "send", body, 202))
	alice.request("POST", path+"/messages", "send", sendBody(a.BranchID, "changed"), 409)

	var snapshot apiDetail
	alice.get(path, &snapshot)
	require.Equal(t, "Question", snapshot.Conversation.Title)
	require.Empty(t, snapshot.Messages)
	require.Nil(t, snapshot.Branches[0].HeadMessageID)
	var text string
	require.NoError(t, f.db.QueryRowContext(ctx, "SELECT content FROM pending_inputs WHERE message_id = $1",
		receipt.MessageID).Scan(&text))
	require.Equal(t, "# **Question**\nprivate details", text)

	cancel := path + "/commands/" + receipt.CommandID.String() + "/cancel"
	alice.request("POST", cancel, "", "", 422)
	alice.request("POST", cancel, "withdraw", `{"turnId":"private"}`, 422)
	alice.request("POST", cancel, "withdraw", "", 204)
	alice.request("POST", cancel, "withdraw", "{}", 204)
	// A lost send acknowledgement must not resurrect withdrawn input.
	require.JSONEq(t, result, alice.request("POST", path+"/messages", "send", body, 202))
	var count int
	require.NoError(t, f.db.QueryRowContext(ctx, "SELECT count(*) FROM pending_inputs").Scan(&count))
	require.Zero(t, count)
}

func TestMessageCommandAccess(t *testing.T) {
	f := newConversationFixture(t)
	alice, ctx := f.alice, t.Context()
	a, err := f.store.Create(ctx, alice.owner, "chat", "")
	require.NoError(t, err)
	other, err := f.store.Create(ctx, alice.owner, "other", "")
	require.NoError(t, err)
	path := chats + "/" + a.ConversationID.String()
	body := sendBody(a.BranchID, "private prompt")
	var receipt messageReceipt
	require.NoError(t, json.Unmarshal([]byte(alice.request("POST", path+"/messages", "send", body, 202)), &receipt))
	cancel := "/commands/" + receipt.CommandID.String() + "/cancel"
	badProof := alice
	badProof.csrf = f.bob.csrf
	for _, tc := range []struct {
		client conversationClient
		status int
	}{{f.guest, 401}, {badProof, 403}, {f.bob, 404}} {
		tc.client.request("POST", path+"/messages", "send", body, tc.status)
		tc.client.request("POST", path+cancel, "withdraw", "", tc.status)
	}
	otherPath := chats + "/" + other.ConversationID.String()
	alice.request("POST", otherPath+"/messages", "send", body, 404)
	alice.request("POST", otherPath+cancel, "withdraw", "", 404)
	_, err = f.db.ExecContext(ctx, "UPDATE conversations SET archived_at = now() WHERE id = $1", a.ConversationID)
	require.NoError(t, err)
	alice.request("POST", path+"/messages", "new", strings.Replace(body, "first", "second", 1), 409)
	alice.request("POST", path+cancel, "withdraw", "", 409)
	_, err = f.db.ExecContext(ctx, "UPDATE conversations SET deleted_at = now() WHERE id = $1", a.ConversationID)
	require.NoError(t, err)
	alice.request("POST", path+"/messages", "send", body, 404)
	alice.request("POST", path+cancel, "withdraw", "", 404)
}

func TestMessageValidation(t *testing.T) {
	f := newConversationFixture(t)
	a, err := f.store.Create(t.Context(), f.alice.owner, "chat", "")
	require.NoError(t, err)
	path := chats + "/" + a.ConversationID.String() + "/messages"
	body := sendBody(a.BranchID, "prompt")
	f.alice.request("POST", path, "", body, 422)
	for _, extra := range []string{`"role":"system"`, `"messages":[]`, `"tools":[]`, `"model":"override"`} {
		f.alice.request("POST", path, "send", strings.TrimSuffix(body, "}")+","+extra+"}", 422)
	}
	f.alice.request("POST", path, "send", strings.Replace(body, `"expectedHeadId":null,`, "", 1), 422)
	f.alice.request("POST", path, "send", sendBody(a.ConversationID, "wrong prefix"), 422)
	f.alice.request("POST", path, "send", sendBody(a.BranchID, "  "), 422)
	limit := strings.Repeat("é", database.MaxMessageBytes/2)
	f.alice.request("POST", path, "send", sendBody(a.BranchID, limit+"x"), 422)
	f.alice.request("POST", path, "send", sendBody(a.BranchID, limit), 202)
}

func TestAdmittedMessageCannotBeWithdrawn(t *testing.T) {
	f := newConversationFixture(t)
	alice, ctx := f.alice, t.Context()
	a, err := f.store.Create(ctx, alice.owner, "chat", "")
	require.NoError(t, err)
	path := chats + "/" + a.ConversationID.String()
	body := sendBody(a.BranchID, "private prompt")
	var receipt messageReceipt
	require.NoError(t, json.Unmarshal([]byte(alice.request("POST", path+"/messages", "send", body, 202)), &receipt))

	// Simulate the worker promoting the prompt before the user clicks Withdraw.
	turn := id.New(id.PrefixTurn)
	require.NoError(t, database.Transaction(ctx, f.db, nil, func(tx database.DB) error {
		_, err := tx.ExecContext(ctx, `WITH input AS (DELETE FROM pending_inputs WHERE message_id = $1 RETURNING *)
			INSERT INTO messages (id, conversation_id, origin_branch_id, role, content, disposition,
				client_message_id, turn_id, created_at)
			SELECT message_id, conversation_id, branch_id, 'user', content, 'complete', client_message_id, $2, now() FROM input`,
			receipt.MessageID, turn)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO turns (id, conversation_id, branch_id, input_head_id, state,
			started_at, created_at, updated_at) VALUES ($1, $2, $3, $4, 'running', now(), now(), now())`,
			turn, a.ConversationID, a.BranchID, receipt.MessageID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE branches SET head_message_id = $1 WHERE id = $2", receipt.MessageID, a.BranchID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE conversation_commands SET disposition = 'admitted', applied_at = now()
			WHERE conversation_id = $1 AND command_id = $2`, a.ConversationID, receipt.CommandID)
		return err
	}))

	// Admission conflicts include the turn ID alongside the error code.
	req := httptest.NewRequest("POST", conversationOrigin+path+"/commands/"+receipt.CommandID.String()+"/cancel", nil)
	req.AddCookie(&http.Cookie{Name: "__Host-chatz-session", Value: alice.token})
	req.Header.Set("Origin", conversationOrigin)
	req.Header.Set("X-CSRF-Token", alice.csrf)
	req.Header.Set("Idempotency-Key", "withdraw")
	w := httptest.NewRecorder()
	alice.server.ServeHTTP(w, req)
	require.Equal(t, 409, w.Code)
	require.JSONEq(t, fmt.Sprintf(`{"error":"input_admitted","turnId":"%s"}`, turn), w.Body.String())
	var state string
	require.NoError(t, f.db.QueryRowContext(ctx, "SELECT state FROM turns WHERE id = $1", turn).Scan(&state))
	require.Equal(t, "running", state)

	follow := strings.Replace(body, "first", "second", 1)
	alice.request("POST", path+"/messages", "follow", follow, 409)
	target := fmt.Sprintf(`"%s","turnId":"%s"`, receipt.MessageID, turn)
	alice.request("POST", path+"/messages", "duplicate", strings.Replace(body, "null", target, 1), 409)
	alice.request("POST", path+"/messages", "follow", strings.Replace(follow, "null", target, 1), 202)
}
