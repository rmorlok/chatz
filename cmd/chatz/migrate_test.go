package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/peterldowns/pgtestdb"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database/dbtest"
)

func TestMigrateRequiresDatabase(t *testing.T) {
	cmd := command()
	cmd.SetArgs([]string{"migrate"})
	require.ErrorContains(t, cmd.Execute(), "database configuration is required")
}

func TestMigrateAndStartupChecks(t *testing.T) {
	owner := pgtestdb.Custom(t, dbtest.Admin(t), pgtestdb.NoopMigrator{})
	t.Setenv("CHATZ_TEST_OWNER_PASSWORD", owner.Password)
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := fmt.Sprintf(`
database:
  provider: postgres
  host: 127.0.0.1
  port: %q
  sslMode: disable
  database: %q
  user: %q
  password: {envVar: CHATZ_TEST_OWNER_PASSWORD}
api: {address: "127.0.0.1:0", healthAddress: "127.0.0.1:0"}
worker: {healthAddress: "127.0.0.1:0"}
`, owner.Port, owner.Database, owner.User)
	run := func(args ...string) error {
		t.Helper()
		cmd := command()
		var output bytes.Buffer
		cmd.SetErr(&output)
		cmd.SetArgs(append(args, "--config", path))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err := cmd.ExecuteContext(ctx)
		require.NotContains(t, output.String(), "listening")
		return err
	}
	require.NoError(t, os.WriteFile(path, []byte(cfg+"model: {apiKey: {path: /missing/key}}\n"), 0600))
	require.ErrorContains(t, run("migrate"), "provision the chatz and chatz_operator roles")
	dbtest.ProvisionRoles(t)
	db, err := owner.Connect()
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `CREATE SCHEMA chatz_migrations;
		GRANT USAGE ON SCHEMA chatz_migrations TO chatz, chatz_operator`)
	require.NoError(t, err)
	require.NoError(t, run("migrate"))
	require.NoError(t, run("migrate"))
	require.NoError(t, os.WriteFile(path, []byte(cfg), 0600))
	for _, state := range []struct{ sql, reason string }{
		{"UPDATE chatz_migrations.schema_migrations SET version = version + 1", "incompatible"},
		{"UPDATE chatz_migrations.schema_migrations SET dirty = true", "dirty"},
	} {
		_, err = db.ExecContext(t.Context(), state.sql)
		require.NoError(t, err)
		for _, role := range []string{"api", "worker", "all"} {
			require.ErrorContains(t, run("serve", role), state.reason)
		}
	}
	require.ErrorContains(t, run("migrate"), "dirty")
}
