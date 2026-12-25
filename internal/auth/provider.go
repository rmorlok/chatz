package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/database"
)

// provider holds discovery metadata and the shared signing-key cache. Tokens
// live only for the duration of exchange, never in the browser or the session.
type provider struct {
	issuer string
	client *http.Client
	op     *oidc.Provider
	verify *oidc.IDTokenVerifier
	oauth  oauth2.Config
	now    func() time.Time
}

// Discovery, keys and UserInfo are read in full by go-oidc. Cap even
// chunked and decompressed responses, matching oauth2's token response limit.
type oidcTransport struct{}

func (oidcTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err == nil {
		resp.Body = http.MaxBytesReader(nil, resp.Body, 1<<20)
	}
	return resp, err
}

func discover(ctx context.Context, cfg config.OIDC, callback string, local bool, now func() time.Time) (*provider, error) {
	if now == nil {
		now = time.Now
	}
	settings := config.Settings{LocalDevelopment: local}
	if !settings.ValidURL(cfg.Issuer) || !settings.ValidURL(config.Value(callback)) ||
		cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("invalid OIDC configuration")
	}
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: oidcTransport{},
		// Never redirect a code, client secret or bearer token to another URL.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	issuer := string(cfg.Issuer)
	op, err := oidc.NewProvider(oidc.ClientContext(ctx, client), issuer)
	if err != nil {
		// Provider errors may contain response bodies or credentials.
		return nil, errors.New("OIDC issuer discovery failed")
	}

	var metadata struct {
		Keys        string   `json:"jwks_uri"`
		AuthMethods []string `json:"token_endpoint_auth_methods_supported"`
	}
	endpoint := op.Endpoint()
	if op.Claims(&metadata) != nil || !settings.ValidURL(config.Value(metadata.Keys)) ||
		!settings.ValidURL(config.Value(endpoint.AuthURL)) || !settings.ValidURL(config.Value(endpoint.TokenURL)) ||
		(op.UserInfoEndpoint() != "" && !settings.ValidURL(config.Value(op.UserInfoEndpoint()))) {
		return nil, errors.New("invalid OIDC provider endpoints")
	}
	// Choose an advertised client authentication method rather than probing
	// the token endpoint twice with a single-use authorization code.
	switch {
	case len(metadata.AuthMethods) == 0 || slices.Contains(metadata.AuthMethods, "client_secret_basic"):
		endpoint.AuthStyle = oauth2.AuthStyleInHeader
	case slices.Contains(metadata.AuthMethods, "client_secret_post"):
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	default:
		return nil, errors.New("OIDC provider requires an unsupported client authentication method")
	}
	return &provider{
		issuer: issuer, client: client, op: op, now: now,
		verify: op.Verifier(&oidc.Config{ClientID: string(cfg.ClientID), Now: now}),
		oauth: oauth2.Config{
			ClientID: string(cfg.ClientID), ClientSecret: string(cfg.ClientSecret),
			Endpoint: endpoint, RedirectURL: callback,
			Scopes: []string{oidc.ScopeOpenID, oidc.ScopeProfile, oidc.ScopeEmail},
		},
	}, nil
}

func (p *provider) authorizationURL(state, nonce, verifier string) string {
	return p.oauth.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))
}

type identityClaims struct {
	Name            string `json:"name"`
	Email           string `json:"email"`
	EmailVerified   *bool  `json:"email_verified"`
	AuthorizedParty string `json:"azp"`
}

func (p *provider) exchange(ctx context.Context, code, nonce, verifier string) (database.VerifiedIdentity, error) {
	var empty database.VerifiedIdentity
	if code == "" || nonce == "" || verifier == "" {
		return empty, database.ErrAccessDenied
	}
	ctx = oidc.ClientContext(ctx, p.client)
	tokens, err := p.oauth.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return empty, database.ErrAccessDenied
	}
	raw, _ := tokens.Extra("id_token").(string)
	token, err := p.verify.Verify(ctx, raw)
	// go-oidc checks signatures, audience membership and expiration. Enforce
	// the exact configured issuer even for providers with legacy aliases.
	now := p.now()
	if err != nil || token.Issuer != p.issuer || strings.TrimSpace(token.Subject) == "" ||
		token.Nonce != nonce || !now.Before(token.Expiry) || token.IssuedAt.IsZero() ||
		!token.IssuedAt.Before(token.Expiry) || token.IssuedAt.After(now.Add(5*time.Minute)) ||
		(token.AccessTokenHash != "" && token.VerifyAccessToken(tokens.AccessToken) != nil) {
		return empty, database.ErrAccessDenied
	}
	var claims identityClaims
	if token.Claims(&claims) != nil {
		return empty, database.ErrAccessDenied
	}
	// Audience membership alone is ambiguous when several clients are named.
	if (claims.AuthorizedParty != "" || len(token.Audience) > 1) && claims.AuthorizedParty != p.oauth.ClientID {
		return empty, database.ErrAccessDenied
	}
	if (claims.Email == "" || claims.EmailVerified == nil) && p.op.UserInfoEndpoint() != "" {
		info, err := p.op.UserInfo(ctx, oauth2.StaticTokenSource(tokens))
		var profile identityClaims
		if err != nil || info.Subject != token.Subject || info.Claims(&profile) != nil || !claims.merge(profile) {
			return empty, database.ErrAccessDenied
		}
	}
	// Returning users are bound by issuer and subject. Only invitation
	// redemption requires an address with explicit verification.
	return database.VerifiedIdentity{
		Issuer: token.Issuer, Subject: token.Subject, DisplayName: claims.Name,
		Email: claims.Email, EmailVerified: claims.Email != "" && claims.EmailVerified != nil && *claims.EmailVerified,
	}, nil
}

// merge never combines a verification flag from one source with an address
// from the other. The two claims must be asserted together by the provider.
func (c *identityClaims) merge(profile identityClaims) bool {
	if c.Email != "" && profile.Email != "" && c.Email != profile.Email ||
		c.Name != "" && profile.Name != "" && c.Name != profile.Name ||
		c.EmailVerified != nil && profile.EmailVerified != nil && *c.EmailVerified != *profile.EmailVerified {
		return false
	}
	if profile.Email != "" {
		c.Email, c.EmailVerified = profile.Email, profile.EmailVerified
	}
	if c.Name == "" {
		c.Name = profile.Name
	}
	return true
}
