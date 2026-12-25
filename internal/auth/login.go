package auth

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"
	"golang.org/x/oauth2"

	"github.com/rmorlok/chatz/internal/database"
)

func (b *Browser) login(c *gin.Context) {
	kind, token := "session", b.cookie(c, "session")
	if token == "" {
		kind, token = "login", b.cookie(c, "login")
	}
	if !b.allowedMutation(c, kind, token) {
		reject(c, http.StatusForbidden, "invalid_csrf")
		return
	}
	var body struct {
		Invite   string `json:"invite"`
		ReturnTo string `json:"returnTo"`
	}
	reader := http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if c.ContentType() != "application/json" || decoder.Decode(&body) != nil || decoder.Decode(new(any)) != io.EOF {
		reject(c, http.StatusBadRequest, "invalid_login")
		return
	}
	if body.ReturnTo == "" {
		body.ReturnTo = "/chat"
	}
	if !allowedReturn(body.ReturnTo) {
		reject(c, http.StatusBadRequest, "invalid_return")
		return
	}

	binding, nonce, verifier := rand.Text(), rand.Text(), oauth2.GenerateVerifier()
	state, err := b.accounts.BeginLogin(c.Request.Context(), database.LoginRequest{
		BrowserBinding: binding, Nonce: nonce, InvitationSecret: body.Invite,
		ReturnPath:        body.ReturnTo,
		ProtectedVerifier: b.verifier.Seal(nil, nil, []byte(verifier), []byte(binding)),
	})
	if errors.Is(err, database.ErrAccessDenied) {
		reject(c, http.StatusForbidden, "login_denied")
		return
	}
	if err != nil {
		reject(c, http.StatusServiceUnavailable, "login_unavailable")
		return
	}
	b.setCookie(c, "login", binding, database.LoginLifetime)
	c.JSON(http.StatusOK, gin.H{"authorizationUrl": b.provider.authorizationURL(state, nonce, verifier)})
}

func (b *Browser) callback(c *gin.Context) {
	// Clear provider query parameters on both success and failure. Never
	// reflect provider error text, state, code or an untrusted destination.
	path := b.complete(c)
	if path == "" {
		path = "/?error=login"
	}
	c.Redirect(http.StatusSeeOther, path)
}

func (b *Browser) complete(c *gin.Context) string {
	ctx := c.Request.Context()
	binding := b.cookie(c, "login")
	params, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil || binding == "" || len(params["state"]) != 1 || params.Get("state") == "" {
		return ""
	}
	login, err := b.accounts.ConsumeLogin(ctx, params.Get("state"), binding)
	if err != nil {
		return ""
	}
	b.setCookie(c, "login", "", 0)
	if params.Has("error") || len(params["code"]) != 1 || !allowedReturn(login.ReturnPath) {
		return ""
	}
	if params.Has("iss") && (len(params["iss"]) != 1 || params.Get("iss") != b.provider.issuer) {
		return ""
	}
	verifier, err := b.verifier.Open(nil, nil, login.ProtectedVerifier, []byte(binding))
	if err != nil {
		return ""
	}
	identity, err := b.provider.exchange(ctx, params.Get("code"), login.Nonce, string(verifier))
	if err != nil {
		return ""
	}
	_, token, err := b.accounts.FinishLogin(ctx, login, identity, b.cookie(c, "session"), idleLifetime, sessionLifetime)
	if err != nil {
		return ""
	}
	b.setCookie(c, "session", token, sessionLifetime)
	return login.ReturnPath
}
