package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
)

const testOrigin = "https://app.example.test"

type loginTest struct {
	t        *testing.T
	now      time.Time
	issuer   *testIssuer
	accounts *database.Accounts
	jar      *cookiejar.Jar
	server   http.Handler
}

func testRoutes(b *Browser) *gin.Engine {
	r := gin.New()
	r.RedirectTrailingSlash = false
	// Match the production registration order. The fallback includes the
	// private SPA routes, which must pass the same gate as API handlers.
	r.NoRoute(func(c *gin.Context) { c.String(200, "shell") })
	b.Register(r)
	r.GET("/api/conversations/:id/events", func(c *gin.Context) {
		c.Data(200, "text/event-stream", []byte("data: "+Session(c).UserID.String()+"\n\n"))
	})
	r.POST("/api/write", func(c *gin.Context) { c.Status(204) })
	return r
}

func newLoginTest(t *testing.T) *loginTest {
	t.Helper()
	db := dbtest.New(t)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	f := &loginTest{t: t, now: time.Now().UTC().Truncate(time.Second), jar: jar, issuer: newTestIssuer(t)}
	f.issuer.now = func() time.Time { return f.now }
	f.accounts = database.NewAccounts(db, f.issuer.now)
	f.server = f.replica()
	return f
}

func (f *loginTest) replica() http.Handler {
	f.t.Helper()
	cfg := f.issuer.config()
	b, err := New(f.t.Context(), config.Settings{
		LocalDevelopment: true, PublicOrigin: "https://App.Example.Test:443/", OIDC: &cfg,
	}, f.accounts, f.issuer.now)
	require.NoError(f.t, err)
	return testRoutes(b)
}

func (f *loginTest) request(method, path, origin, csrf, body string, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(method, testOrigin+path, strings.NewReader(body))
	for _, cookie := range f.jar.Cookies(r.URL) {
		r.AddCookie(cookie)
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if csrf != "" {
		r.Header.Set("X-CSRF-Token", csrf)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, r)
	require.Equal(f.t, status, w.Code, "%s %s", method, r.URL.Path)
	res := w.Result()
	for _, cookie := range res.Cookies() {
		require.True(f.t, strings.HasPrefix(cookie.Name, "__Host-chatz-"))
		require.True(f.t, cookie.Secure && cookie.HttpOnly)
		require.Empty(f.t, cookie.Domain)
		require.Equal(f.t, "/", cookie.Path)
		require.Equal(f.t, http.SameSiteLaxMode, cookie.SameSite)
	}
	f.jar.SetCookies(r.URL, res.Cookies())
	if r.URL.Path != "/" && !strings.HasPrefix(path, "/assets/") {
		require.Equal(f.t, "no-store", w.Header().Get("Cache-Control"))
	}
	require.Equal(f.t, "no-referrer", w.Header().Get("Referrer-Policy"))
	require.NotContains(f.t, w.Body.String(), "provider-only-refresh")
	return w
}

func (f *loginTest) get(path string, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.request("GET", path, "", "", "", status)
}

func (f *loginTest) bootstrap() (csrf, user string) {
	f.t.Helper()
	w := f.get("/auth/login", 200)
	var response map[string]string
	require.NoError(f.t, json.Unmarshal(w.Body.Bytes(), &response))
	require.NotEmpty(f.t, response["csrfToken"])
	return response["csrfToken"], response["userId"]
}

func (f *loginTest) invite() string {
	f.t.Helper()
	_, proof, err := f.accounts.Invite(f.t.Context(), "alice@EXAMPLE.test", time.Hour)
	require.NoError(f.t, err)
	return proof
}

// Start the browser flow and get a signed code from the test provider.
func (f *loginTest) authorize(proof, dest string) string {
	f.t.Helper()
	csrf, _ := f.bootstrap()
	body, err := json.Marshal(gin.H{"invite": proof, "returnTo": dest})
	require.NoError(f.t, err)
	w := f.request("POST", "/auth/login", testOrigin, csrf, string(body), 200)
	if proof != "" {
		require.False(f.t, strings.Contains(w.Body.String(), proof))
	}
	var response struct {
		AuthorizationURL string `json:"authorizationUrl"`
	}
	require.NoError(f.t, json.Unmarshal(w.Body.Bytes(), &response))
	u, err := url.Parse(response.AuthorizationURL)
	require.NoError(f.t, err)
	require.Equal(f.t, testCallback, u.Query().Get("redirect_uri"))
	code := f.issuer.authorize(f.t, response.AuthorizationURL)
	return "/auth/callback?" + url.Values{"code": {code}, "state": {u.Query().Get("state")}}.Encode()
}

func (f *loginTest) redirect(path, dest string) {
	f.t.Helper()
	w := f.get(path, 303)
	require.Equal(f.t, dest, w.Header().Get("Location"))
}

func copyCookies(t *testing.T, jar *cookiejar.Jar) *cookiejar.Jar {
	t.Helper()
	u, err := url.Parse(testOrigin)
	require.NoError(t, err)
	other, err := cookiejar.New(nil)
	require.NoError(t, err)
	other.SetCookies(u, jar.Cookies(u))
	return other
}

func TestInvitedBrowser(t *testing.T) {
	f := newLoginTest(t)
	f.get("/", 200)
	f.get("/assets/login.js", 200)
	f.redirect("/archive?untrusted=ignored", "/?returnTo=%2Farchive")
	f.get("/api/conversations/123/events", 401)
	f.get("/api/private", 401)
	f.get("/auth/unknown", 401)
	f.request("POST", "/api/write", testOrigin, "", "", 401)

	const dest = "/chat/cnv_7Ks9mPqR2xvN3bXY"
	proof := f.invite()
	cb := f.authorize(proof, dest)
	// A different browser cannot spend the state, even with the right code.
	original := f.jar
	f.jar, _ = cookiejar.New(nil)
	f.redirect(cb, "/?error=login")
	f.jar = original
	before := copyCookies(t, f.jar)
	f.server = f.replica()
	f.redirect(cb, dest)
	authenticated := f.jar
	f.jar = before
	f.redirect(cb, "/?error=login")
	f.get("/api/private", 401)
	f.jar = authenticated
	csrf, user := f.bootstrap()
	require.True(t, strings.HasPrefix(user, "usr_"))
	f.get(dest, 200)
	events := f.get("/api/conversations/123/events", 200)
	require.Contains(t, events.Body.String(), user)
	f.request("POST", "/api/write", testOrigin, csrf, "", 204)
	f.request("POST", "/auth/login", testOrigin, csrf, `{"invite":"`+proof+`"}`, 403)

	// Login again from the same browser. A saved copy of the old session
	// must stop working even though the account itself is still active.
	prior := copyCookies(t, f.jar)
	f.issuer.email = "changed@example.test"
	f.redirect(f.authorize("", ""), "/chat")
	next, same := f.bootstrap()
	require.Equal(t, user, same)
	require.NotEqual(t, csrf, next)
	f.request("POST", "/auth/logout", testOrigin, csrf, "", 403)
	current := f.jar
	f.jar = prior
	f.get("/api/conversations/123/events", 401)
	f.jar = current
	prior = copyCookies(t, f.jar)
	f.request("POST", "/auth/logout", testOrigin, next, "", 204)
	f.redirect("/plugins", "/?returnTo=%2Fplugins")
	f.jar = prior
	f.get("/api/conversations/123/events", 401)
}

func TestLoginDenied(t *testing.T) {
	f := newLoginTest(t)
	proof := f.invite()
	const denied = "/?error=login"
	f.redirect(f.authorize("", "/"), denied) // unknown identity
	f.issuer.emailVerified = false
	f.redirect(f.authorize(proof, "/"), denied)
	f.issuer.emailVerified = true
	f.issuer.email = "different@example.test"
	f.redirect(f.authorize(proof, "/"), denied)
	f.issuer.email = "alice@example.test"

	cb := f.authorize(proof, "/")
	before := copyCookies(t, f.jar)
	f.redirect(cb+"&error=access_denied&error_description=private", denied)
	f.jar = before
	f.redirect(cb, denied)
	f.redirect(f.authorize(proof, "/")+"&iss=https://wrong.example", denied)
	f.redirect(f.authorize(proof, "/")+"&code=duplicate", denied)
	cb = f.authorize(proof, "/")
	f.now = f.now.Add(database.LoginLifetime)
	f.redirect(cb, denied)
	users, err := f.accounts.ListUsers(t.Context())
	require.NoError(t, err)
	require.Empty(t, users)
	f.redirect(f.authorize(proof, "/archive"), "/archive")
	f.issuer.subject = "another-subject"
	f.redirect(f.authorize("", "/"), denied)
	f.get("/archive", 200) // A rejected exchange never replaces the valid session.
	f.now = f.now.Add(idleLifetime)
	f.get("/api/conversations/123/events", 401)
	_, user := f.bootstrap()
	require.Empty(t, user)
}

func TestOriginCSRFAndReturnPath(t *testing.T) {
	f := newLoginTest(t)
	csrf, user := f.bootstrap()
	require.Empty(t, user)
	for _, dest := range []string{"https://elsewhere.test", "//elsewhere.test", `/\\evil`, "/chat/%2f", "/chat/../plugins",
		"/auth/logout", "/api/conversations", "/chat?secret=value", "/chat/usr_7Ks9mPqR2xvN3bXY"} {
		body, err := json.Marshal(gin.H{"returnTo": dest})
		require.NoError(t, err)
		f.request("POST", "/auth/login", testOrigin, csrf, string(body), 400)
	}
	for _, body := range []string{`{"issuer":"https://elsewhere.test"}`, `{}{}`, strings.Repeat(" ", 4097) + "{}"} {
		f.request("POST", "/auth/login", testOrigin, csrf, body, 400)
	}
	check := func(path, token string) {
		t.Helper()
		for _, origin := range []string{"", "null", "https://other.example.test", testOrigin + ".other.test"} {
			f.request("POST", path, origin, token, "{}", 403)
		}
		f.request("POST", path, testOrigin, "", "{}", 403)
		f.request("POST", path, testOrigin, "wrong", "{}", 403)
	}
	check("/auth/login", csrf)
	f.redirect(f.authorize(f.invite(), "/chat"), "/chat")
	next, _ := f.bootstrap()
	check("/auth/logout", next)
	check("/auth/activity", next)
	check("/api/write", next)
	f.request("POST", "/api/write", testOrigin, csrf, "{}", 403)
	f.request("POST", "/api/write", testOrigin, next, "{}", 204)
}

// TestNavigationExtendsIdleExpiryButPassiveChecksDoNot keeps an unattended
// tab from renewing a session through polling or streaming.
func TestNavigationExtendsIdleExpiryButPassiveChecksDoNot(t *testing.T) {
	f := newLoginTest(t)
	f.request("POST", "/auth/activity", testOrigin, "", "", 401)
	f.redirect(f.authorize(f.invite(), "/chat"), "/chat")
	csrf, user := f.bootstrap()
	require.NotEmpty(t, user)

	// Navigate just before the original idle deadline. The session remains
	// valid past it, even when the UI is served separately by Vite.
	f.now = f.now.Add(idleLifetime - time.Minute)
	f.request("POST", "/auth/activity", testOrigin, csrf, "", 204)
	f.now = f.now.Add(idleLifetime - time.Minute)
	_, active := f.bootstrap()
	require.Equal(t, user, active)
	// A background reconnect authenticates the session passively.
	f.get("/api/conversations/123/events", 200)
	f.request("POST", "/auth/activity", testOrigin, "wrong", "", 403)

	// Neither passive GET nor the rejected POST renewed the session.
	f.now = f.now.Add(time.Minute)
	f.get("/api/conversations/123/events", 401)
	f.request("POST", "/auth/activity", testOrigin, csrf, "", 401)
	_, expired := f.bootstrap()
	require.Empty(t, expired)
}

// TestOpenStreamLosesAccess checks that revocation is detected while the
// stream is silent, without requiring an outgoing frame or heartbeat.
func TestOpenStreamLosesAccess(t *testing.T) {
	for _, reason := range []string{"logout", "disabled"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			f := newLoginTest(t)
			f.redirect(f.authorize(f.invite(), "/chat"), "/chat")
			csrf, _ := f.bootstrap()
			f.server.(*gin.Engine).GET("/api/live", func(c *gin.Context) {
				// Start with a valid session and a successful first write.
				stop := GuardStream(c, func(context.Context) error { return nil })
				defer stop()
				c.Header("Content-Type", "text/event-stream; charset=utf-8")
				_, err := c.Writer.WriteString("data: initial\n\n")
				require.NoError(t, err)
				c.Writer.Flush()

				// Invalidate the session elsewhere, then wait for the guard
				// to interrupt the request without any further output.
				switch reason {
				case "logout":
					f.request("POST", "/auth/logout", testOrigin, csrf, "", 204)
				case "disabled":
					require.NoError(t, f.accounts.RevokeUser(t.Context(), Session(c).UserID))
				}
				select {
				case <-c.Request.Context().Done():
				case <-time.After(2 * streamCheckInterval):
					t.Fatal("stream kept running after revocation")
				}
			})
			w := f.get("/api/live", 200)
			require.Equal(t, "data: initial\n\n", w.Body.String())
		})
	}
}

func TestNoOIDCConfiguration(t *testing.T) {
	b, err := New(t.Context(), config.Settings{}, nil, time.Now)
	require.NoError(t, err)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	f := &loginTest{t: t, jar: jar, server: testRoutes(b)}
	f.get("/", 200)
	for _, path := range []string{"/auth/login", "/chat", "/api/conversations/123/events"} {
		f.get(path, 503)
	}
}
