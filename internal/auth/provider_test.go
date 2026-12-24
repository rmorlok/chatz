package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/database"
)

const testCallback = "https://app.example.test/auth/callback"

// testIssuer exercises discovery, code redemption, JWKS and UserInfo over HTTP.
// The test controls consent by calling authorize with the browser's redirect.
type testIssuer struct {
	*httptest.Server
	signer        jose.Signer
	grants        sync.Map
	profiles      sync.Map
	now           func() time.Time
	subject       string
	email         string
	emailVerified bool
	changeClaims  func(map[string]any)
	userInfo      map[string]any
}

type testGrant struct {
	callback, challenge, accessToken, idToken string
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	require.NoError(t, err)
	s := &testIssuer{
		signer: signer, now: time.Now,
		subject: "subject-1", email: "alice@example.test", emailVerified: true,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		issuerJSON(w, testMetadata("http://"+r.Host))
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		issuerJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, Use: "sig", Algorithm: "RS256"}}})
	})
	mux.HandleFunc("POST /token", s.redeem)
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		info, ok := s.profiles.Load(r.Header.Get("Authorization"))
		if !ok {
			http.Error(w, "unexpected UserInfo request", http.StatusUnauthorized)
			return
		}
		issuerJSON(w, info)
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func testMetadata(issuer string) map[string]any {
	return map[string]any{
		"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token",
		"jwks_uri": issuer + "/keys", "userinfo_endpoint": issuer + "/userinfo",
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic"},
	}
}

func issuerJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func (s *testIssuer) config() config.OIDC {
	return config.OIDC{
		Issuer: config.Value(s.URL), ClientID: "chatz", ClientSecret: "local-client-secret",
		LoginKey: config.Value(strings.Repeat("da", 32)),
	}
}

// Capture each request's identity, nonce, PKCE and callback independently so
// two browsers can be in the middle of logging in at the same time.
func (s *testIssuer) authorize(t *testing.T, authorizationURL string) string {
	t.Helper()
	u, err := url.Parse(authorizationURL)
	require.NoError(t, err)
	require.Equal(t, s.URL+"/authorize", u.Scheme+"://"+u.Host+u.Path)
	q := u.Query()
	require.Equal(t, "chatz", q.Get("client_id"))
	require.Equal(t, "code", q.Get("response_type"))
	require.Equal(t, "openid profile email", q.Get("scope"))
	require.Equal(t, "S256", q.Get("code_challenge_method"))
	require.Len(t, q.Get("code_challenge"), 43)
	require.NotEmpty(t, q.Get("state"))
	require.NotEmpty(t, q.Get("nonce"))
	require.NotEmpty(t, q.Get("redirect_uri"))
	require.False(t, q.Has("client_secret"))
	require.False(t, q.Has("code_verifier"))
	code, err := s.issue(q)
	require.NoError(t, err)
	return code
}

func (s *testIssuer) issue(q url.Values) (string, error) {
	now := s.now()
	claims := map[string]any{
		"iss": s.URL, "sub": s.subject, "aud": "chatz", "nonce": q.Get("nonce"),
		"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "name": "Alice",
		"email": s.email, "email_verified": s.emailVerified,
	}
	if s.changeClaims != nil {
		s.changeClaims(claims)
	}
	token, err := jwt.Signed(s.signer).Claims(claims).Serialize()
	if err != nil {
		return "", err
	}
	code, access := rand.Text(), rand.Text()
	s.grants.Store(code, testGrant{q.Get("redirect_uri"), q.Get("code_challenge"), access, token})
	if s.userInfo != nil {
		s.profiles.Store("Bearer "+access, s.userInfo)
	}
	return code, nil
}

func (s *testIssuer) redeem(w http.ResponseWriter, r *http.Request) {
	client, secret, _ := r.BasicAuth()
	value, ok := s.grants.LoadAndDelete(r.PostFormValue("code"))
	grant, _ := value.(testGrant)
	if !ok || client != "chatz" || secret != "local-client-secret" ||
		r.PostFormValue("grant_type") != "authorization_code" || r.PostFormValue("redirect_uri") != grant.callback ||
		oauth2.S256ChallengeFromVerifier(r.PostFormValue("code_verifier")) != grant.challenge {
		http.Error(w, "private provider diagnostic", http.StatusBadRequest)
		return
	}
	issuerJSON(w, map[string]any{
		"token_type": "Bearer", "access_token": grant.accessToken, "id_token": grant.idToken,
		"refresh_token": "provider-only-refresh",
	})
}

func TestProviderCodeFlow(t *testing.T) {
	s := newTestIssuer(t)
	p, err := discover(t.Context(), s.config(), testCallback, true, s.now)
	require.NoError(t, err)
	verifier := oauth2.GenerateVerifier()
	authURL := p.authorizationURL("state", "nonce", verifier)
	u, err := url.Parse(authURL)
	require.NoError(t, err)
	require.Equal(t, testCallback, u.Query().Get("redirect_uri"))
	require.Equal(t, "state", u.Query().Get("state"))
	require.Equal(t, "nonce", u.Query().Get("nonce"))
	require.Equal(t, oauth2.S256ChallengeFromVerifier(verifier), u.Query().Get("code_challenge"))

	code := s.authorize(t, authURL)
	identity, err := p.exchange(t.Context(), code, "nonce", verifier)
	require.NoError(t, err)
	require.Equal(t, database.VerifiedIdentity{
		Issuer: s.URL, Subject: s.subject, DisplayName: "Alice", Email: s.email, EmailVerified: true,
	}, identity)

	// Neither a replay nor a different browser's verifier may redeem a code.
	_, err = p.exchange(t.Context(), code, "nonce", verifier)
	require.ErrorIs(t, err, database.ErrAccessDenied)
	_, err = p.exchange(t.Context(), s.authorize(t, authURL), "nonce", oauth2.GenerateVerifier())
	require.ErrorIs(t, err, database.ErrAccessDenied)
	require.NotContains(t, err.Error(), "private provider diagnostic")
}

func TestProviderRejectsInvalidTokens(t *testing.T) {
	s := newTestIssuer(t)
	now := time.Unix(1900000000, 0)
	s.now = func() time.Time { return now }
	p, err := discover(t.Context(), s.config(), testCallback, true, s.now)
	require.NoError(t, err)
	verifier := oauth2.GenerateVerifier()
	authURL := p.authorizationURL("state", "nonce", verifier)
	for name, change := range map[string]func(map[string]any){
		"issuer":             func(c map[string]any) { c["iss"] = s.URL + "/" },
		"audience":           func(c map[string]any) { c["aud"] = "another-app" },
		"multiple audiences": func(c map[string]any) { c["aud"] = []string{"chatz", "another-app"} },
		"authorized party":   func(c map[string]any) { c["azp"] = "another-app" },
		"missing subject":    func(c map[string]any) { delete(c, "sub") },
		"missing issued at":  func(c map[string]any) { delete(c, "iat") },
		"future issued at": func(c map[string]any) {
			c["iat"], c["exp"] = now.Add(time.Hour).Unix(), now.Add(2*time.Hour).Unix()
		},
		"expired":            func(c map[string]any) { c["exp"] = now.Add(-time.Minute).Unix() },
		"exact expiry":       func(c map[string]any) { c["exp"] = now.Unix() },
		"nonce":              func(c map[string]any) { c["nonce"] = "different" },
		"missing nonce":      func(c map[string]any) { delete(c, "nonce") },
		"access token hash":  func(c map[string]any) { c["at_hash"] = "different" },
		"invalid claim type": func(c map[string]any) { c["email_verified"] = "true" },
	} {
		t.Run(name, func(t *testing.T) {
			s.changeClaims = change
			identity, err := p.exchange(t.Context(), s.authorize(t, authURL), "nonce", verifier)
			require.ErrorIs(t, err, database.ErrAccessDenied)
			require.Zero(t, identity)
		})
	}
	// A well-formed token signed by another issuer's key must also fail.
	s.changeClaims = nil
	s.signer = newTestIssuer(t).signer
	_, err = p.exchange(t.Context(), s.authorize(t, authURL), "nonce", verifier)
	require.ErrorIs(t, err, database.ErrAccessDenied)
}

func TestProviderUserInfo(t *testing.T) {
	s := newTestIssuer(t)
	p, err := discover(t.Context(), s.config(), testCallback, true, s.now)
	require.NoError(t, err)
	verifier := oauth2.GenerateVerifier()
	authURL := p.authorizationURL("state", "nonce", verifier)
	for _, tc := range []struct {
		name     string
		omit     string
		info     map[string]any
		denied   bool
		verified bool
	}{
		{"complete profile", "email_verified", map[string]any{"sub": s.subject, "email": s.email, "email_verified": true}, false, true},
		{"other subject", "email_verified", map[string]any{"sub": "other", "email": s.email, "email_verified": true}, true, false},
		{"other email", "email_verified", map[string]any{"sub": s.subject, "email": "other@example.test", "email_verified": true}, true, false},
		{"conflicting verification", "email", map[string]any{"sub": s.subject, "email": s.email, "email_verified": false}, true, false},
		{"missing verification", "email_verified", map[string]any{"sub": s.subject, "email": s.email}, false, false},
		{"unverified email", "email_verified", map[string]any{"sub": s.subject, "email": s.email, "email_verified": false}, false, false},
		{"verification without address", "email_verified", map[string]any{"sub": s.subject, "email_verified": true}, false, false},
		{"address without verification", "email", map[string]any{"sub": s.subject, "email": s.email}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.changeClaims = func(c map[string]any) { delete(c, tc.omit) }
			s.userInfo = tc.info
			identity, err := p.exchange(t.Context(), s.authorize(t, authURL), "nonce", verifier)
			if tc.denied {
				require.ErrorIs(t, err, database.ErrAccessDenied)
				require.Zero(t, identity)
				return
			}
			require.NoError(t, err)
			require.Equal(t, s.subject, identity.Subject)
			require.Equal(t, s.email, identity.Email)
			require.Equal(t, tc.verified, identity.EmailVerified)
		})
	}
}

func TestDiscoveryRejectsUnsafeEndpoints(t *testing.T) {
	for _, field := range []string{"issuer", "authorization_endpoint", "token_endpoint", "jwks_uri", "userinfo_endpoint"} {
		t.Run(field, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				doc := testMetadata("http://" + r.Host)
				doc[field] = "http://remote.example.test/path"
				issuerJSON(w, doc)
			}))
			defer s.Close()
			cfg := config.OIDC{Issuer: config.Value(s.URL), ClientID: "chatz", ClientSecret: "secret"}
			_, err := discover(t.Context(), cfg, testCallback, true, time.Now)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "remote.example.test")
		})
	}
	s := newTestIssuer(t)
	_, err := discover(t.Context(), s.config(), testCallback, false, time.Now)
	require.Error(t, err)
	_, err = discover(t.Context(), s.config(), "http://remote.example.test/callback", true, time.Now)
	require.Error(t, err)

	// Even a valid document is rejected if a redirect or oversized response
	// was needed to obtain it.
	for _, handler := range []http.HandlerFunc{
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirected" {
				issuerJSON(w, testMetadata("http://"+r.Host))
				return
			}
			http.Redirect(w, r, "/redirected", http.StatusFound)
		},
		func(w http.ResponseWriter, r *http.Request) {
			doc := testMetadata("http://" + r.Host)
			doc["padding"] = strings.Repeat("x", 1<<20)
			issuerJSON(w, doc)
		},
	} {
		server := httptest.NewServer(handler)
		cfg := s.config()
		cfg.Issuer = config.Value(server.URL)
		_, err := discover(t.Context(), cfg, testCallback, true, time.Now)
		server.Close()
		require.Error(t, err)
	}
}
