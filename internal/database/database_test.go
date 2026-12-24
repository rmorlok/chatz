package database

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"testing/fstest"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/golang/mock/gomock"
	"github.com/peterldowns/pgtestdb"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/database/migrations"
	"github.com/rmorlok/chatz/internal/database/mock"
)

type record struct {
	id        string
	title     string
	createdAt time.Time
}

func (*record) cols() []string  { return []string{"id", "title", "created_at"} }
func (r *record) fields() []any { return []any{&r.id, &r.title, &r.createdAt} }
func (r *record) values() []any { return []any{r.id, r.title, r.createdAt} }

func TestInsertParameters(t *testing.T) {
	db := mock.NewMockDB(gomock.NewController(t))
	r := record{"cnv_7Ks9mPqR2xvN3bXY", "O'Brien", time.Now().UTC()}
	db.EXPECT().ExecContext(t.Context(), "INSERT INTO records (id,title,created_at) VALUES ($1,$2,$3)", r.id, r.title, r.createdAt)
	require.NoError(t, insert(t.Context(), db, "records", &r))
}

func TestTransactionAndEntityOrder(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	_, err := db.ExecContext(ctx, `CREATE TABLE records (
		id resource_id PRIMARY KEY, title text NOT NULL, created_at timestamptz NOT NULL)`)
	require.NoError(t, err)
	at := time.Date(2026, 10, 1, 0, 0, 0, 123456000, time.UTC)
	first := record{"cnv_7Ks9mPqR2xvN3bXY", "first", at}
	second := record{"cnv_7ks9mPqR2xvN3bXY", "second", at}
	rollback := errors.New("rollback")
	err = Transaction(ctx, db, nil, func(tx DB) error {
		require.NoError(t, insert(ctx, tx, "records", &first))
		var result record
		require.NoError(t, get(ctx, tx, "records", sq.Eq{"id": first.id}, &result))
		require.Equal(t, first.id, result.id)
		require.True(t, result.createdAt.Equal(first.createdAt))
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	var result record
	require.ErrorIs(t, get(ctx, db, "records", sq.Eq{"id": first.id}, &result), sql.ErrNoRows)
	require.NoError(t, Transaction(ctx, db, nil, func(tx DB) error {
		if err := insert(ctx, tx, "records", &first); err != nil {
			return err
		}
		return insert(ctx, tx, "records", &second)
	}))
	for _, r := range []record{first, second} {
		require.NoError(t, get(ctx, db, "records", sq.Eq{"id": r.id}, &result))
		require.Equal(t, r.title, result.title)
	}
	for _, bad := range []string{"", "cnv_short", "CNV_7Ks9mPqR2xvN3bXY", "cnv_7Ks9mPqR2xvN3bX!"} {
		require.Error(t, insert(ctx, db, "records", &record{bad, "invalid", at}))
	}
	other := dbtest.New(t)
	var absent bool
	require.NoError(t, other.QueryRowContext(ctx, "SELECT to_regclass('public.records') IS NULL").Scan(&absent))
	require.True(t, absent)
}

func TestFreshSchemaAndPrivileges(t *testing.T) {
	ctx := t.Context()
	admin := dbtest.Admin(t)
	owner := pgtestdb.Custom(t, admin, pgtestdb.NoopMigrator{})
	cfg := config.Database{
		Provider: "postgres", Host: config.Value(owner.Host), Port: config.Value(owner.Port),
		Database: config.Value(owner.Database), SSLMode: "disable", MaxOpen: 3,
		User: config.Value(owner.User), Password: config.Value(owner.Password),
	}
	_, err := Open(ctx, cfg)
	require.ErrorContains(t, err, "schema version")
	db, err := owner.Connect()
	require.NoError(t, err)
	defer db.Close()
	var absent bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT to_regnamespace('chatz_migrations') IS NULL").Scan(&absent))
	require.True(t, absent, "runtime startup must never perform DDL")

	// Refuse to migrate until both roles are provisioned, whatever the owner
	// is called. The account migration cannot apply its grants a second time.
	require.ErrorContains(t, Migrate(ctx, cfg), "chatz_operator")
	require.NoError(t, db.QueryRowContext(ctx, "SELECT to_regnamespace('chatz_migrations') IS NULL").Scan(&absent))
	require.True(t, absent, "a refused migration must not change the schema")
	dbtest.ProvisionRoles(t)
	_, err = db.ExecContext(ctx, `CREATE SCHEMA chatz_migrations;
		GRANT USAGE ON SCHEMA chatz_migrations TO chatz_operator`)
	require.NoError(t, err)
	require.ErrorContains(t, Migrate(ctx, cfg), "provision the chatz and chatz_operator roles")
	_, err = db.ExecContext(ctx, "GRANT USAGE ON SCHEMA chatz_migrations TO chatz")
	require.NoError(t, err)
	require.NoError(t, Migrate(ctx, cfg))
	require.NoError(t, Migrate(ctx, cfg))
	var operatorInvites, runtimeInvites bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT
		has_column_privilege('chatz_operator', 'invitations', 'token_digest', 'INSERT'),
		has_any_column_privilege('chatz', 'invitations', 'INSERT')`).Scan(&operatorInvites, &runtimeInvites))
	require.True(t, operatorInvites)
	require.False(t, runtimeInvites)
	require.NoError(t, migrations.Check(ctx, db))
	_, err = Open(ctx, cfg)
	require.ErrorContains(t, err, "read-only")

	// A second test role owns a different database and has no DDL privileges
	// here. Give it just enough access to read the version and use a table.
	admin.TestRole = &pgtestdb.Role{Username: "chatz_test_runtime", Password: "fixture_password", Capabilities: pgtestdb.DefaultRoleCapabilities}
	user := pgtestdb.Custom(t, admin, pgtestdb.NoopMigrator{})
	cfg.User, cfg.Password = config.Value(user.User), config.Value(user.Password)
	_, err = Open(ctx, cfg)
	require.ErrorContains(t, err, "schema version")
	_, err = db.ExecContext(ctx, `
		GRANT USAGE ON SCHEMA chatz_migrations TO chatz_test_runtime;
		GRANT SELECT ON chatz_migrations.schema_migrations TO chatz_test_runtime;
		CREATE TABLE runtime_data (at timestamptz);
		GRANT SELECT, INSERT, UPDATE, DELETE ON runtime_data TO chatz_test_runtime`)
	require.NoError(t, err)
	runtime, err := Open(ctx, cfg)
	require.NoError(t, err)
	defer runtime.Close()
	_, err = OpenOperator(ctx, cfg)
	require.ErrorContains(t, err, "operator credentials")
	require.Equal(t, 3, runtime.Stats().MaxOpenConnections)
	var at time.Time
	require.NoError(t, runtime.QueryRowContext(ctx, "INSERT INTO runtime_data VALUES (now()) RETURNING at").Scan(&at))
	require.Same(t, time.UTC, at.Location())
	for _, stmt := range []string{
		"CREATE TABLE unwanted (i int)",
		"UPDATE chatz_migrations.schema_migrations SET dirty = true",
		"TRUNCATE chatz_migrations.schema_migrations",
	} {
		_, err := runtime.ExecContext(ctx, stmt)
		require.Error(t, err)
	}
	require.Error(t, Migrate(ctx, cfg))
	require.NoError(t, migrations.Check(ctx, runtime))
	cfg.Password = "invalid-secret"
	_, err = Open(ctx, cfg)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "invalid-secret")
}

func TestForwardUpgradeAndCompatibility(t *testing.T) {
	ctx := t.Context()
	db := dbtest.New(t)
	// A synthetic next release exercises actual forward DDL without shipping
	// a test-only migration or relying on today's latest version number.
	var version int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT version FROM chatz_migrations.schema_migrations").Scan(&version))
	next := fstest.MapFS{}
	entries, err := migrations.Files.ReadDir("postgres")
	require.NoError(t, err)
	for _, file := range entries {
		name := "postgres/" + file.Name()
		data, err := migrations.Files.ReadFile(name)
		require.NoError(t, err)
		next[name] = &fstest.MapFile{Data: data}
	}
	next[fmt.Sprintf("postgres/%06d_future.up.sql", version+1)] = &fstest.MapFile{Data: []byte("CREATE TABLE upgraded (id resource_id PRIMARY KEY)")}
	require.NoError(t, migrations.Apply(ctx, db, next))
	_, err = db.ExecContext(ctx, "INSERT INTO upgraded VALUES ('cnv_7Ks9mPqR2xvN3bXY')")
	require.NoError(t, err)
	require.ErrorContains(t, migrations.Check(ctx, db), "incompatible")
	require.Error(t, migrations.Apply(ctx, db, migrations.Files))
	for _, tc := range []struct {
		version int
		dirty   bool
		reason  string
	}{
		{version - 1, false, "incompatible"}, {version, true, "dirty"},
	} {
		_, err := db.ExecContext(ctx, "UPDATE chatz_migrations.schema_migrations SET version = $1, dirty = $2", tc.version, tc.dirty)
		require.NoError(t, err)
		require.ErrorContains(t, migrations.Check(ctx, db), tc.reason)
	}
	require.ErrorContains(t, migrations.Apply(ctx, db, migrations.Files), "dirty")
	require.ErrorContains(t, migrations.Check(ctx, db), "dirty")
}
