package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const operatorDB = `
database:
  provider: postgres
  host: localhost
  user: chatz_operator
  password: test-password
  database: chatz
`

func TestOperatorConfiguration(t *testing.T) {
	t.Setenv("CHATZ_TEST_ORIGIN", "http://chatz.local.test:5173")
	cfg, err := Decode(strings.NewReader(operatorDB+`
localDevelopment: true
publicOrigin: {envVar: CHATZ_TEST_ORIGIN}
api: {address: invalid}
worker: {healthAddress: invalid}
authProxy: {signingKey: {path: /missing/signer}}
model: {apiKey: {path: /missing/key}}
redis: {address: {path: /missing/redis}}
storage: {credentials: {secretKey: {path: /missing/s3}}}
`), Operator)
	require.NoError(t, err)
	require.Equal(t, Settings{
		LocalDevelopment: true, PublicOrigin: "http://chatz.local.test:5173",
		Database: &Database{Provider: "postgres", Host: "localhost", User: "chatz_operator", Password: "test-password", Database: "chatz"},
	}, cfg)
	_, err = Decode(strings.NewReader(operatorDB), Operator)
	require.NoError(t, err)
	_, err = Load("", Operator)
	require.ErrorContains(t, err, "database configuration is required")

	for _, role := range []Role{API, Worker, All, Migrate} {
		cfg, err := Decode(strings.NewReader(operatorDB+"publicOrigin: {path: /missing/origin}"), role)
		require.NoError(t, err)
		require.Empty(t, cfg.PublicOrigin)
	}
}

func TestOperatorPublicOrigin(t *testing.T) {
	for _, origin := range []string{"https://example.org", "https://example.org:8443/"} {
		_, err := Decode(strings.NewReader(operatorDB+"publicOrigin: "+origin), Operator)
		require.NoError(t, err)
	}
	for _, origin := range []string{
		"http://localhost", "https://user:secret@example.org", "//example.org", "https://example.org:65536",
		"https://example.org:", "https://example.org:0", "https://example.org/path", "https://example.org/%2f",
		"https://example.org?", "https://example.org?next=/", "https://example.org#", "https://example.org/#secret",
	} {
		_, err := Decode(strings.NewReader(operatorDB+"publicOrigin: '"+origin+"'"), Operator)
		require.ErrorContains(t, err, "publicOrigin")
		require.NotContains(t, err.Error(), "secret")
	}
	_, err := Decode(strings.NewReader(operatorDB+"localDevelopment: true\npublicOrigin: http://example.org"), Operator)
	require.ErrorContains(t, err, "publicOrigin")
}
