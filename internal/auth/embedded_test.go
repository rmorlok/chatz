//go:build web && browser

package auth

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/web"
)

// Each browser gets its own issuer, database and single-use invitation.
func TestEmbeddedLogin(t *testing.T) {
	for _, browser := range []string{"chromium", "webkit"} {
		t.Run(browser, func(t *testing.T) {
			testEmbeddedLogin(t, browser)
		})
	}
}

func testEmbeddedLogin(t *testing.T, browser string) {
	accounts := database.NewAccounts(dbtest.New(t), time.Now)
	issuer := newTestIssuer(t)
	router := gin.New()
	router.RedirectTrailingSlash = false
	router.NoRoute(gin.WrapH(web.Handler()))
	app := httptest.NewUnstartedServer(router)
	defer app.Close()
	_, port, err := net.SplitHostPort(app.Listener.Addr().String())
	require.NoError(t, err)
	// Use a different host from the issuer (127.0.0.1) for cookie isolation
	// without depending on browser-specific DNS overrides.
	origin := "http://localhost:" + port
	callback := origin + "/auth/callback"
	issuer.Config.Handler.(*http.ServeMux).HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("redirect_uri") != callback || q.Get("client_id") != "chatz" || q.Get("code_challenge_method") != "S256" || len(r.Cookies()) != 0 {
			http.Error(w, "unexpected authorization request", 400)
			return
		}
		code, err := issuer.issue(q)
		if err != nil {
			http.Error(w, "cannot sign token", 500)
			return
		}
		result := url.Values{"code": {code}, "state": {q.Get("state")}}
		http.Redirect(w, r, callback+"?"+result.Encode(), http.StatusSeeOther)
	})
	oidc := issuer.config()
	b, err := New(t.Context(), config.Settings{
		LocalDevelopment: true, PublicOrigin: config.Value(origin), OIDC: &oidc,
	}, accounts, time.Now)
	require.NoError(t, err)
	b.Register(router)
	app.Start()
	_, secret, err := accounts.Invite(t.Context(), issuer.email, time.Hour)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "../../web/tests/embedded-login.mjs", origin, browser)
	cmd.Stdin = strings.NewReader(secret)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, strings.ReplaceAll(string(output), secret, "[redacted]"))
}
