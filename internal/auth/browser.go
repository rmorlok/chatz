// Package auth owns browser authentication and the default-deny API boundary.
package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
)

const (
	idleLifetime    = 30 * time.Minute
	sessionLifetime = 24 * time.Hour
	sessionKey      = "chatz.session"
)

// Browser is shared by all requests. It has no per-browser state in memory.
type Browser struct {
	accounts *database.Accounts
	provider *provider
	origin   string
	host     string
	secure   bool
	verifier cipher.AEAD
	csrfKey  []byte
}

// New permits the probe-only configuration. In that mode the sign-in shell
// can load, but the login endpoints and all private requests fail closed.
func New(ctx context.Context, cfg config.Settings, accounts *database.Accounts, now func() time.Time) (*Browser, error) {
	if cfg.OIDC == nil {
		return &Browser{}, nil
	}
	u, err := url.Parse(string(cfg.PublicOrigin))
	if err != nil || !cfg.ValidURL(cfg.PublicOrigin) || (u.Path != "" && u.Path != "/") || accounts == nil {
		return nil, errors.New("browser login requires a public origin and an account database")
	}
	// Browser Origin headers use lowercase hosts and omit default ports.
	host := strings.ToLower(u.Host)
	if u.Scheme == "https" {
		host = strings.TrimSuffix(host, ":443")
	} else {
		host = strings.TrimSuffix(host, ":80")
	}
	origin := u.Scheme + "://" + host
	key, err := hex.DecodeString(string(cfg.OIDC.LoginKey))
	if err != nil || len(key) != 32 {
		return nil, errors.New("invalid login key")
	}
	// Replicas use independent encryption and MAC keys derived from one
	// deployment secret. A login started on one can finish on another.
	keys, err := hkdf.Key(sha256.New, key, nil, "chatz/browser/v1", 64)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(keys[:32])
	if err != nil {
		return nil, err
	}
	verifier, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	provider, err := discover(ctx, *cfg.OIDC, origin+"/auth/callback", cfg.LocalDevelopment, now)
	if err != nil {
		return nil, err
	}
	return &Browser{
		accounts: accounts, provider: provider, origin: origin, host: host,
		secure: u.Scheme == "https", verifier: verifier, csrfKey: keys[32:],
	}, nil
}

// Register must precede all private route registrations, including streams.
func (b *Browser) Register(r *gin.Engine) {
	r.Use(b.guard)
	r.GET("/auth/login", b.bootstrap)
	r.POST("/auth/login", b.login)
	r.GET("/auth/callback", b.callback)
	// The guard authenticates navigation and refreshes idle expiry. Passive
	// bootstrap checks and stream heartbeats must leave that deadline alone.
	r.POST("/auth/activity", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	r.POST("/auth/logout", b.logout)
}

// Session returns the server-verified principal without exposing a cookie.
func Session(c *gin.Context) database.Session {
	return c.MustGet(sessionKey).(database.Session)
}

func (b *Browser) cookieName(kind string) string {
	if b.secure {
		return "__Host-chatz-" + kind
	}
	return "chatz-" + kind
}

func (b *Browser) setCookie(c *gin.Context, kind, value string, age time.Duration) {
	seconds := int(age.Seconds())
	if value == "" {
		seconds = -1
	}
	http.SetCookie(c.Writer, &http.Cookie{
		Name: b.cookieName(kind), Value: value, Path: "/", MaxAge: seconds,
		HttpOnly: true, Secure: b.secure, SameSite: http.SameSiteLaxMode,
	})
}

func (b *Browser) cookie(c *gin.Context, kind string) string {
	cookies := c.Request.CookiesNamed(b.cookieName(kind))
	if len(cookies) != 1 {
		return ""
	}
	return cookies[0].Value
}

func (b *Browser) csrf(kind, token string) string {
	mac := hmac.New(sha256.New, b.csrfKey)
	mac.Write([]byte(kind + ":" + token))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (b *Browser) allowedMutation(c *gin.Context, kind, token string) bool {
	origins := c.Request.Header.Values("Origin")
	proofs := c.Request.Header.Values("X-CSRF-Token")
	return token != "" && len(origins) == 1 && origins[0] == b.origin && len(proofs) == 1 &&
		hmac.Equal([]byte(proofs[0]), []byte(b.csrf(kind, token)))
}

func reject(c *gin.Context, status int, code string) {
	c.AbortWithStatusJSON(status, gin.H{"error": code})
}

// guard verifies the browser session before dispatch. Private API reads
// can be automatic polls or reconnects, so only navigation and validated
// mutations renew the idle deadline.
func (b *Browser) guard(c *gin.Context) {
	req := c.Request
	path := req.URL.Path
	read := req.Method == http.MethodGet || req.Method == http.MethodHead
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'none'; object-src 'none'")
	if read && c.FullPath() == "" && (path == "/" || strings.HasPrefix(path, "/assets/")) {
		return // Only the embedded shell and its assets.
	}
	c.Header("Cache-Control", "no-store")
	if b.provider == nil {
		reject(c, http.StatusServiceUnavailable, "login_unavailable")
		return
	}
	if !strings.EqualFold(req.Host, b.host) {
		reject(c, http.StatusForbidden, "invalid_host")
		return
	}
	switch c.FullPath() {
	case "/auth/login", "/auth/callback":
		return
	}

	token := b.cookie(c, "session")
	if !read && token != "" && !b.allowedMutation(c, "session", token) {
		reject(c, http.StatusForbidden, "invalid_csrf")
		return
	}
	check, idle := req.Context(), idleLifetime
	passive := read && c.FullPath() != ""
	if passive {
		var cancel context.CancelFunc
		check, cancel = context.WithTimeout(check, sessionCheckTimeout)
		defer cancel()
		idle = 0
	}
	session, err := b.accounts.CheckSession(check, token, idle)
	if errors.Is(err, database.ErrAccessDenied) {
		if read && allowedReturn(path) {
			c.Redirect(http.StatusSeeOther, "/?returnTo="+url.QueryEscape(path))
			c.Abort()
		} else {
			reject(c, http.StatusUnauthorized, "unauthorized")
		}
		return
	}
	if err != nil {
		reject(c, http.StatusServiceUnavailable, "session_unavailable")
		return
	}
	c.Set(sessionKey, session)
	if passive {
		// Stream handlers can revalidate the same session without reading
		// cookies or touching Gin's request state on another goroutine.
		c.Set(streamKey, streamChecks{
			now: b.provider.now,
			session: func(ctx context.Context) (database.Session, error) {
				return b.accounts.CheckSession(ctx, token, 0)
			},
		})
	}
}

// bootstrap returns the minimum state needed to render the sign-in shell.
// The login CSRF proof is bound to an anonymous HttpOnly cookie. Successful
// login switches the proof to the new session, invalidating the old one.
func (b *Browser) bootstrap(c *gin.Context) {
	token := b.cookie(c, "session")
	session, err := b.accounts.CheckSession(c.Request.Context(), token, 0)
	if err == nil {
		c.JSON(http.StatusOK, gin.H{"userId": session.UserID, "csrfToken": b.csrf("session", token)})
		return
	}
	if !errors.Is(err, database.ErrAccessDenied) {
		reject(c, http.StatusServiceUnavailable, "session_unavailable")
		return
	}
	if token != "" {
		b.setCookie(c, "session", "", 0)
	}
	binding := b.cookie(c, "login")
	if binding == "" {
		binding = rand.Text()
		b.setCookie(c, "login", binding, database.LoginLifetime)
	}
	c.JSON(http.StatusOK, gin.H{"csrfToken": b.csrf("login", binding)})
}

func (b *Browser) logout(c *gin.Context) {
	if err := b.accounts.RevokeSession(c.Request.Context(), b.cookie(c, "session")); err != nil {
		reject(c, http.StatusServiceUnavailable, "session_unavailable")
		return
	}
	b.setCookie(c, "session", "", 0)
	b.setCookie(c, "login", "", 0)
	c.Status(http.StatusNoContent)
}

func allowedReturn(path string) bool {
	switch path {
	case "/", "/chat", "/archive", "/plugins":
		return true
	}
	suffix, ok := strings.CutPrefix(path, "/chat/")
	return ok && id.ID(suffix).ValidatePrefix(id.PrefixConversation) == nil
}
