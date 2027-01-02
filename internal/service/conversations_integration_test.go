package service

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/auth"
	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
)

const (
	conversationOrigin = "https://app.example.test"
	chats              = "/api/conversations"
)

type conversationClient struct {
	t           *testing.T
	server      http.Handler
	owner       id.ID
	token, csrf string
}

func (c conversationClient) request(method, path, key, body string, status int) string {
	c.t.Helper()
	req := httptest.NewRequest(method, conversationOrigin+path, strings.NewReader(body))
	if c.token != "" {
		req.AddCookie(&http.Cookie{Name: "__Host-chatz-session", Value: c.token})
	}
	if method != "GET" {
		req.Header.Set("Origin", conversationOrigin)
		req.Header.Set("X-CSRF-Token", c.csrf)
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	c.server.ServeHTTP(w, req)
	require.Equal(c.t, status, w.Code, "%s %s", method, path)
	require.Equal(c.t, "no-store", w.Header().Get("Cache-Control"))
	if status >= 400 {
		var result map[string]string
		require.NoError(c.t, json.Unmarshal(w.Body.Bytes(), &result))
		require.Len(c.t, result, 1)
		require.NotEmpty(c.t, result["error"])
		require.NotContains(c.t, w.Body.String(), "private")
	}
	return w.Body.String()
}

func (c conversationClient) get(path string, result any) {
	c.t.Helper()
	require.NoError(c.t, json.Unmarshal([]byte(c.request("GET", path, "", "", 200)), result))
}

type conversationFixture struct {
	db                *sql.DB
	accounts          *database.Accounts
	store             *database.Conversations
	guest, alice, bob conversationClient
}

// newConversationFixture runs the authenticated API without Redis.
func newConversationFixture(t *testing.T) conversationFixture {
	t.Helper()
	return newConversationFixtureWithLive(t, nil)
}

// newConversationFixtureWithLive lets tests share the production browser
// guard, SQL store and optional live readers with two independent owners.
func newConversationFixtureWithLive(t *testing.T, live *liveDelivery) conversationFixture {
	t.Helper()
	return newConversationFixtureOn(t, dbtest.New(t), live)
}

// newConversationFixtureOn also accepts an instrumented test pool so
// stream tests can count every query made by middleware and handlers.
func newConversationFixtureOn(t *testing.T, db *sql.DB, live *liveDelivery) conversationFixture {
	t.Helper()
	ctx := t.Context()
	accounts := database.NewAccounts(db, time.Now)
	store := database.NewConversations(db, time.Now)
	// Only discovery is needed here. Start with verified identities and issue
	// real sessions through the account repository.
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": base, "authorization_endpoint": base + "/authorize",
			"token_endpoint": base + "/token", "jwks_uri": base + "/keys",
		})
	}))
	t.Cleanup(issuer.Close)
	b, err := auth.New(ctx, config.Settings{
		PublicOrigin: conversationOrigin, LocalDevelopment: true,
		OIDC: &config.OIDC{Issuer: config.Value(issuer.URL), ClientID: "chatz", ClientSecret: "fixture",
			LoginKey: config.Value(strings.Repeat("ab", 32))},
	}, accounts, time.Now)
	require.NoError(t, err)
	r := apiRouter(ctx, NewLogger(io.Discard), time.Now, b, store, live)
	login := func(name string) conversationClient {
		t.Helper()
		email := name + "@example.test"
		_, proof, err := accounts.Invite(ctx, email, time.Hour)
		require.NoError(t, err)
		state, err := accounts.BeginLogin(ctx, database.LoginRequest{
			BrowserBinding: name, Nonce: name, ProtectedVerifier: []byte("fixture"), InvitationSecret: proof, ReturnPath: "/chat",
		})
		require.NoError(t, err)
		login, err := accounts.ConsumeLogin(ctx, state, name)
		require.NoError(t, err)
		session, token, err := accounts.FinishLogin(ctx, login, database.VerifiedIdentity{
			Issuer: issuer.URL, Subject: name, Email: email, EmailVerified: true,
		}, "", time.Hour, 2*time.Hour)
		require.NoError(t, err)
		client := conversationClient{t: t, server: r, owner: session.UserID, token: token}
		var bootstrap struct{ CSRFToken string }
		client.get("/auth/login", &bootstrap)
		client.csrf = bootstrap.CSRFToken
		return client
	}

	return conversationFixture{
		db: db, accounts: accounts, store: store, guest: conversationClient{t: t, server: r},
		alice: login("alice"), bob: login("bob"),
	}
}

type apiSummary struct {
	ID              id.ID
	Title, Revision string
}

type apiDetail struct {
	Conversation apiSummary
	BranchID     id.ID
	Branches     []branchHead
	Messages     []chatMessage
	Through      string
}

func seenBody(branch id.ID, through string) string {
	return fmt.Sprintf(`{"branchId":"%s","through":"%s"}`, branch, through)
}

func TestConversationAccessAndReplay(t *testing.T) {
	f := newConversationFixture(t)
	ctx := t.Context()
	f.guest.request("GET", chats, "", "", 401)
	f.guest.request("POST", chats, "key", "{}", 401)
	alice, bob := f.alice, f.bob
	wrongProof := alice
	wrongProof.csrf = bob.csrf
	wrongProof.request("POST", chats, "key", "{}", 403)

	const initial = `{"title":"private title"}`
	receipt := alice.request("POST", chats, "key", initial, 201)
	var a, other database.CreatedConversation
	require.NoError(t, json.Unmarshal([]byte(receipt), &a))
	require.NoError(t, a.ConversationID.ValidatePrefix(id.PrefixConversation))
	require.NoError(t, a.BranchID.ValidatePrefix(id.PrefixBranch))
	require.NoError(t, json.Unmarshal([]byte(bob.request("POST", chats, "key", "{}", 201)), &other))
	require.NotEqual(t, a.ConversationID, other.ConversationID)
	path := chats + "/" + a.ConversationID.String()
	const rename = `{"title":"private rename","revision":"0"}`
	missing := bob.request("GET", chats+"/"+id.New(id.PrefixConversation).String(), "", "", 404)
	require.JSONEq(t, missing, bob.request("GET", path, "", "", 404))
	bob.request("PATCH", path, "", rename, 404)
	bob.request("POST", path+"/seen", "", seenBody(a.BranchID, "1"), 404)
	alice.request("GET", path+"?branch="+other.BranchID.String(), "", "", 404)
	alice.request("POST", path+"/seen", "", seenBody(other.BranchID, "1"), 404)
	alice.request("GET", chats+"/"+a.BranchID.String(), "", "", 422)
	alice.request("GET", path+"?branch="+a.ConversationID.String(), "", "", 422)
	alice.request("POST", path+"/seen", "", seenBody(a.ConversationID, "1"), 422)
	alice.request("PATCH", path, "", rename, 204)
	alice.request("PATCH", path, "", rename, 409)
	alice.request("POST", chats, "key", `{"title":"private rename"}`, 409)
	require.JSONEq(t, receipt, alice.request("POST", chats, "key", `{ "title": " private title " }`, 201))

	var empty apiDetail
	alice.get(path, &empty)
	require.Equal(t, apiSummary{a.ConversationID, "private rename", "1"}, empty.Conversation)
	require.Len(t, empty.Branches, 1)
	require.Nil(t, empty.Branches[0].HeadMessageID)
	require.NotNil(t, empty.Messages)
	require.Empty(t, empty.Messages)
	require.Equal(t, "0", empty.Through)

	_, err := f.db.ExecContext(ctx, "UPDATE conversations SET deleted_at = now() WHERE id = $1", a.ConversationID)
	require.NoError(t, err)
	alice.request("POST", chats, "key", initial, 404)
	alice.request("GET", path, "", "", 404)
	require.NoError(t, f.accounts.RevokeUser(ctx, bob.owner))
	bob.request("POST", chats, "key", "{}", 401)
}

func TestConversationInvalidRequests(t *testing.T) {
	alice := newConversationFixture(t).alice
	alice.request("POST", chats, "", "{}", 422)
	alice.request("POST", chats, "create", `{"messages":[]}`, 422)
	alice.request("POST", chats, "create", `{"title":"   "}`, 422)
	alice.request("POST", chats+"?ownerId=x", "create", "{}", 422)
	require.JSONEq(t, `{"conversations":[],"nextCursor":null}`, alice.request("GET", chats, "", "", 200))
	for _, query := range []string{"archived=1", "limit=0", "limit=101", "limit=1&limit=2", "after=bad", "ownerId=x"} {
		alice.request("GET", chats+"?"+query, "", "", 422)
	}
	var created database.CreatedConversation
	require.NoError(t, json.Unmarshal([]byte(alice.request("POST", chats, "create", "", 201)), &created))
	path := chats + "/" + created.ConversationID.String()
	for _, query := range []string{"branch=", "branch=%xy", "branch=x&branch=y"} {
		alice.request("GET", path+"?"+query, "", "", 422)
	}
	for _, body := range []string{`{"revision":"0"}`, `{"title":"private"}`, `{"title":"private","revision":0}`} {
		alice.request("PATCH", path, "", body, 422)
	}
	for _, through := range []string{"-1", "1.1", "9223372036854775808"} {
		alice.request("POST", path+"/seen", "", seenBody(created.BranchID, through), 422)
	}
}

func TestConversationBranchSelectionAndSeen(t *testing.T) {
	f := newConversationFixture(t)
	ctx, alice, store, db := t.Context(), f.alice, f.store, f.db
	a, err := store.Create(ctx, alice.owner, "chat", "")
	require.NoError(t, err)
	path := chats + "/" + a.ConversationID.String()

	// Simulate a retry and a later event on another branch.
	appendText := func(branch database.Branch, role, text string) database.Branch {
		t.Helper()
		next, err := store.Append(ctx, alice.owner, branch, database.NewMessage{
			ID: id.New(id.PrefixMessage), Role: role, Content: text, Disposition: "complete",
		})
		require.NoError(t, err)
		return next
	}
	prompt := appendText(database.Branch{ConversationID: a.ConversationID, ID: a.BranchID}, "user", "private question")
	source := appendText(prompt, "assistant", "original")
	fork, err := store.Fork(ctx, alice.owner, source, prompt.HeadMessageID)
	require.NoError(t, err)
	fork = appendText(fork, "assistant", "replacement")
	require.NoError(t, store.SelectBranch(ctx, alice.owner, a.ConversationID, fork.ID))
	// A sequence beyond JavaScript's safe integer range must survive the wire.
	const latest = 9007199254740993
	_, err = db.ExecContext(ctx, "UPDATE conversations SET event_seq = $2 WHERE id = $1", a.ConversationID, latest)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE branches SET last_event_seq = CASE WHEN id = $1 THEN 7 ELSE $3::bigint END
		WHERE conversation_id = $2`, source.ID, a.ConversationID, latest)
	require.NoError(t, err)
	var replay database.CreatedConversation
	require.NoError(t, json.Unmarshal([]byte(alice.request("POST", chats, "chat", "{}", 201)), &replay))
	require.Equal(t, a, replay)
	for _, through := range []string{"120", "2"} {
		require.JSONEq(t, `{"seenThrough":"7"}`, alice.request("POST", path+"/seen", "", seenBody(source.ID, through), 200))
	}
	var explicit, preferred apiDetail
	alice.get(path+"?branch="+source.ID.String(), &explicit)
	alice.get(path, &preferred)
	require.Equal(t, source.ID, explicit.BranchID)
	require.Equal(t, fork.ID, preferred.BranchID)
	require.Len(t, explicit.Messages, 2)
	require.Equal(t, "original", explicit.Messages[1].Content)
	require.Len(t, preferred.Messages, 2)
	require.Equal(t, explicit.Messages[0], preferred.Messages[0])
	require.Equal(t, prompt.HeadMessageID, preferred.Messages[0].ID)
	require.Nil(t, preferred.Messages[0].ParentID)
	require.Equal(t, &prompt.HeadMessageID, preferred.Messages[1].ParentID)
	require.Equal(t, "replacement", preferred.Messages[1].Content)
	require.Equal(t, "9007199254740993", preferred.Through)
	require.ElementsMatch(t, []branchHead{
		{ID: source.ID, HeadMessageID: &source.HeadMessageID, Revision: source.Revision, LastEventSeq: 7, SeenThrough: 7},
		{ID: fork.ID, HeadMessageID: &fork.HeadMessageID, Revision: fork.Revision, LastEventSeq: latest},
	}, preferred.Branches)
}

func TestConversationPagination(t *testing.T) {
	f := newConversationFixture(t)
	ctx, alice, store, db := t.Context(), f.alice, f.store, f.db
	older, err := store.Create(ctx, alice.owner, "first", "older")
	require.NoError(t, err)
	newer, err := store.Create(ctx, alice.owner, "second", "newer")
	require.NoError(t, err)
	archived, err := store.Create(ctx, alice.owner, "third", "archive")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE conversations SET archived_at = now() WHERE id = $1`, archived.ConversationID)
	require.NoError(t, err)
	bobChat, err := store.Create(ctx, f.bob.owner, "first", "private")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE conversations SET last_activity_at = now() - interval '1 day'
		WHERE id IN ($1, $2)`, older.ConversationID, bobChat.ConversationID)
	require.NoError(t, err)
	type page struct {
		Conversations []apiSummary
		NextCursor    *string
	}
	var first, second, archive page
	alice.get(chats+"?limit=1", &first)
	require.Len(t, first.Conversations, 1)
	require.Equal(t, newer.ConversationID, first.Conversations[0].ID)
	require.NotNil(t, first.NextCursor)
	// Reusing the sort position cannot authorize someone else's next page.
	var foreign page
	f.bob.get(chats+"?after="+url.QueryEscape(*first.NextCursor), &foreign)
	require.Equal(t, []apiSummary{{bobChat.ConversationID, "private", "0"}}, foreign.Conversations)
	alice.get(chats+"?limit=1&after="+url.QueryEscape(*first.NextCursor), &second)
	require.Equal(t, []apiSummary{{older.ConversationID, "older", "0"}}, second.Conversations)
	require.Nil(t, second.NextCursor)
	alice.get(chats+"?archived=true", &archive)
	require.Equal(t, []apiSummary{{archived.ConversationID, "archive", "0"}}, archive.Conversations)
}
