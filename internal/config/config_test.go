package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadRoles(t *testing.T) {
	t.Setenv("CHATZ_API_ADDRESS", "127.0.0.1:9090")
	cfg, err := Load("../../config/local.yaml", All)
	require.NoError(t, err)
	require.Equal(t, Value("127.0.0.1:9090"), cfg.API.Address)
	require.Equal(t, Value("127.0.0.1:8091"), cfg.API.HealthAddress)
	require.Equal(t, Value("127.0.0.1:8092"), cfg.Worker.HealthAddress)

	cfg, err = Load("", API)
	require.NoError(t, err)
	require.Nil(t, cfg.Worker)
	require.Equal(t, Value("127.0.0.1:8090"), cfg.API.Address)
	_, err = Load("", Role("unknown"))
	require.Error(t, err)
}

// TestMaxLiveViewers checks that only roles serving HTTP streams validate the limit.
func TestMaxLiveViewers(t *testing.T) {
	// Omitting the setting leaves the choice of default to the API.
	cfg, err := Decode(strings.NewReader("{}"), API)
	require.NoError(t, err)
	require.Zero(t, cfg.API.MaxLiveViewers)

	// Both ways to run the API accept a single viewer as the smallest pool.
	for _, role := range []Role{API, All} {
		cfg, err := Decode(strings.NewReader("api: {maxLiveViewers: 1}"), role)
		require.NoError(t, err)
		require.Equal(t, 1, cfg.API.MaxLiveViewers)
	}

	// Reject fractional, empty and oversized pools before allocating them.
	for _, invalid := range []string{"0", "-1", "1.5", "65536"} {
		_, err := Decode(strings.NewReader("api: {maxLiveViewers: "+invalid+"}"), API)
		require.ErrorContains(t, err, "api.maxLiveViewers")
	}

	// A standalone worker discards the API section before validation.
	worker, err := Decode(strings.NewReader("api: {maxLiveViewers: 0}"), Worker)
	require.NoError(t, err)
	require.Nil(t, worker.API)
}

func TestIdentityEndpointsRequireHTTPSOutsideLocalDevelopment(t *testing.T) {
	for _, endpoint := range []string{
		"http://oauth.local.test:8088", "http://127.0.0.1:8088", "http://marketplace.local.test",
		"http://localhost/auth", "http://[::1]:8088/token",
	} {
		require.False(t, Settings{}.ValidURL(Value(endpoint)))
		require.True(t, Settings{LocalDevelopment: true}.ValidURL(Value(endpoint)))
	}
	for _, endpoint := range []string{
		"http://example.com", "http://oauth.local.test.example.com", "https://example.com?next=foo",
		"https://user@example.com", "https://example.com:0", "https://example.com:65536",
		"https://example.com:", "https://example.com#", "https://example.com/oidc#path",
	} {
		require.False(t, Settings{LocalDevelopment: true}.ValidURL(Value(endpoint)))
	}
	require.True(t, Settings{}.ValidURL("https://example.com/oidc"))
}

func TestRoleIsolation(t *testing.T) {
	key := filepath.Join(t.TempDir(), "host.pem")
	t.Setenv("CHATZ_TEST_CLIENT_SECRET", "client-value")
	t.Setenv("CHATZ_TEST_LOGIN_KEY", strings.Repeat("ab", 32))
	t.Setenv("CHATZ_TEST_ORIGIN", "https://chatz.example.com")
	t.Setenv("CHATZ_TEST_MODEL_KEY", "")
	text := fmt.Sprintf(`
publicOrigin: {envVar: CHATZ_TEST_ORIGIN}
api: {address: "127.0.0.1:9000"}
worker: {healthAddress: "127.0.0.1:9002"}
authProxy:
  marketplaceUrl: https://marketplace.example.com
  signingKey: {path: %q}
oidc:
  issuer: https://identity.example.com
  clientId: chatz
  clientSecret: {envVar: CHATZ_TEST_CLIENT_SECRET}
  loginKey: {envVar: CHATZ_TEST_LOGIN_KEY}
inspector: {enabled: true}
model: {apiKey: {envVar: CHATZ_TEST_MODEL_KEY}}
temporal: {address: "127.0.0.1:17233", namespace: chatz}
database:
  provider: postgres
  database: chatz
  host: localhost
  user: chatz
  password: {envVar: CHATZ_TEST_CLIENT_SECRET}
redis: {provider: redis, address: "127.0.0.1:16379"}
telemetry:
  exporter:
    endpoint: {envVar: CHATZ_TEST_MISSING_ENDPOINT_9123, default: ""}
`, key)
	load := func(role Role) (Settings, error) { return Decode(strings.NewReader(text), role) }
	_, err := load(API)
	require.ErrorContains(t, err, "referenced configuration file")
	require.NoError(t, os.WriteFile(key, []byte("test signing key\r\n"), 0600))
	api, err := load(API)
	require.NoError(t, err)
	require.Equal(t, Value("test signing key"), api.AuthProxy.SigningKey)
	require.Equal(t, Value("client-value"), api.OIDC.ClientSecret)
	require.Equal(t, Value("https://chatz.example.com"), api.PublicOrigin)
	require.Equal(t, Value(strings.Repeat("ab", 32)), api.OIDC.LoginKey)
	require.True(t, api.Inspector.Enabled)
	require.Nil(t, api.Worker)
	require.Nil(t, api.Temporal)
	require.Nil(t, api.Model)
	require.Empty(t, api.Telemetry.Exporter.Endpoint)
	_, err = load(All)
	require.ErrorContains(t, err, "CHATZ_TEST_MODEL_KEY")

	t.Setenv("CHATZ_TEST_MODEL_KEY", "model-value")
	both, err := load(All)
	require.NoError(t, err)
	require.Equal(t, api.AuthProxy, both.AuthProxy)
	require.Equal(t, api.PublicOrigin, both.PublicOrigin)
	require.Equal(t, api.OIDC, both.OIDC)
	require.Equal(t, Value("model-value"), both.Model.APIKey)

	require.NoError(t, os.Remove(key))
	t.Setenv("CHATZ_TEST_ORIGIN", "")
	t.Setenv("CHATZ_TEST_LOGIN_KEY", "")
	worker, err := load(Worker)
	require.NoError(t, err)
	require.Equal(t, both.Model, worker.Model)
	require.Equal(t, both.Temporal, worker.Temporal)
	require.Equal(t, api.Database, worker.Database)
	require.Equal(t, api.Redis, worker.Redis)
	require.Nil(t, worker.API)
	require.Nil(t, worker.OIDC)
	require.Empty(t, worker.PublicOrigin)
	require.Nil(t, worker.AuthProxy)
	require.Nil(t, worker.Inspector)
}

func TestRejectInvalidSettingsWithoutEchoingSecrets(t *testing.T) {
	for _, text := range []string{
		"", "api: [", "{}\n---\n{}", "badKey: secret-value",
		"api: {address: 42}", "api: {unknown: secret-value}", "api: {}\napi: {}",
		"api: {address: 'localhost:70000'}", "worker: {healthAddress: bad}",
		"oidc: {issuer: 'https://example.com'}", "inspector: {enabled: 'true'}",
		"model: {apiKey: {envVar: TEST, path: secret-value}}",
		"model: {apiKey: {default: secret-value}}", "model: {apiKey: {envVar: 'bad name'}}",
		"model: {apiKey: ''}", "model: {apiKey: {path: ''}}",
		"redis: {provider: wrong, address: 'localhost:6000'}",
		"authProxy: {marketplaceUrl: 'https://secret-value@host', signingKey: secret-value}",
	} {
		t.Run(text, func(t *testing.T) {
			_, err := Decode(strings.NewReader(text), All)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "secret-value")
		})
	}
	_, err := Decode(strings.NewReader("temporal: {}\nmodel: {}"), API)
	require.NoError(t, err)
	_, err = Decode(strings.NewReader("oidc: {}\nauthProxy: {}"), Worker)
	require.NoError(t, err)
}

func TestMigrationConfiguration(t *testing.T) {
	const database = `
database:
  provider: postgres
  host: 127.0.0.1
  port: {envVar: CHATZ_TEST_PORT}
  sslMode: disable
  maxOpen: 3
  database: chatz
  user: chatz_migrate
  password: {envVar: CHATZ_TEST_OWNER_PASSWORD}
`
	t.Setenv("CHATZ_TEST_PORT", "25432")
	t.Setenv("CHATZ_TEST_OWNER_PASSWORD", "owner-password")
	cfg, err := Decode(strings.NewReader(database+`
api: {address: invalid}
redis: {provider: redis, address: {path: /missing/redis}}
model: {apiKey: {path: /missing/key}}
authProxy: {signingKey: {path: /missing/signer}}
`), Migrate)
	require.NoError(t, err)
	require.Equal(t, Settings{Database: &Database{
		Provider: "postgres", Host: "127.0.0.1", Port: "25432", SSLMode: "disable", MaxOpen: 3,
		Database: "chatz", User: "chatz_migrate", Password: "owner-password",
	}}, cfg)
	for _, invalid := range []string{
		"{}", strings.Replace(database, "disable", "invalid", 1),
		strings.Replace(database, "maxOpen: 3", "maxOpen: -1", 1),
	} {
		_, err := Decode(strings.NewReader(invalid), Migrate)
		require.Error(t, err)
	}
	t.Setenv("CHATZ_TEST_PORT", "65536")
	_, err = Decode(strings.NewReader(database), Migrate)
	require.ErrorContains(t, err, "database.port")
}
