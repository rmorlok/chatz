package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalLoginConfiguration(t *testing.T) {
	t.Setenv("CHATZ_DB_PASSWORD", "database-password")
	t.Setenv("CHATZ_POSTGRES_PORT", "25432")
	t.Setenv("CHATZ_API_ADDRESS", "127.0.0.1:5173")
	t.Setenv("CHATZ_OIDC_CLIENT_SECRET", "oidc-client-secret")
	t.Setenv("CHATZ_LOGIN_KEY", strings.Repeat("CD", 32))
	cfg, err := Load("../../config/local-login.yaml", API)
	require.NoError(t, err)
	require.True(t, cfg.LocalDevelopment)
	require.Equal(t, Value("127.0.0.1:5173"), cfg.API.Address)
	require.Equal(t, Value("http://chatz.local.test:5173"), cfg.PublicOrigin)
	require.Equal(t, Value("chatz"), cfg.Database.User)
	require.Equal(t, Value("25432"), cfg.Database.Port)
	require.Equal(t, &OIDC{
		Issuer: "http://oauth.local.test:8088", ClientID: "chatz",
		ClientSecret: "oidc-client-secret", LoginKey: Value(strings.Repeat("CD", 32)),
	}, cfg.OIDC)
}

func TestRejectInvalidLoginConfiguration(t *testing.T) {
	const db = "database: {provider: postgres, host: localhost, database: chatz, user: chatz, password: test}\n"
	const origin = "publicOrigin: https://chatz.example.org\n"
	const issuer = "https://issuer.example.org/tenant"
	const secret = "client-secret"
	key := strings.Repeat("ab", 32)
	raw := db + origin + `oidc:
  issuer: ` + issuer + `
  clientId: chatz
  clientSecret: ` + secret + `
  loginKey: ` + key
	for _, tc := range []struct{ name, before, after, field string }{
		{"missing database", db, "", "database"},
		{"missing origin", origin, "", "publicOrigin"},
		{"empty origin", origin, "publicOrigin: ''\n", "publicOrigin"},
		{"origin path", origin, "publicOrigin: https://chatz.example.org/login\n", "publicOrigin"},
		{"HTTP origin", origin, "publicOrigin: http://localhost\n", "publicOrigin"},
		{"HTTP issuer", issuer, "http://localhost", "OIDC"},
		{"empty client ID", "clientId: chatz", "clientId: ''", "OIDC"},
		{"empty secret", secret, "''", "OIDC"},
		{"missing key", "  loginKey: " + key, "", "oidc"},
		{"short key", key, key[:62], "oidc.loginKey"},
		{"long key", key, key + "ab", "oidc.loginKey"},
		{"invalid hex", key, key[:63] + "z", "oidc.loginKey"},
		{"reused secret", secret, key, "oidc.loginKey"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, role := range []Role{API, All} {
				_, err := Decode(strings.NewReader(strings.Replace(raw, tc.before, tc.after, 1)), role)
				require.ErrorContains(t, err, tc.field)
				require.NotContains(t, err.Error(), key[:32])
				require.NotContains(t, err.Error(), secret)
			}
		})
	}
}
