// Package dbtest creates isolated, migrated databases on a disposable local
// PostgreSQL server. A test never falls back to an application database.
package dbtest

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/peterldowns/pgtestdb"
	"github.com/peterldowns/pgtestdb/migrators/common"

	"github.com/rmorlok/chatz/internal/database/migrations"
)

type migrator struct{}

func (migrator) Hash() (string, error) {
	return common.HashDirs(migrations.Files, "*.up.sql", "postgres")
}

func (migrator) Migrate(ctx context.Context, db *sql.DB, _ pgtestdb.Config) error {
	return migrations.Apply(ctx, db, migrations.Files)
}

// Admin returns settings for the isolated test server only.
func Admin(t testing.TB) pgtestdb.Config {
	t.Helper()
	port := os.Getenv("CHATZ_TEST_POSTGRES_PORT")
	if port == "" {
		t.Skip("set CHATZ_TEST_POSTGRES_PORT and CHATZ_TEST_POSTGRES_PASSWORD for PostgreSQL tests")
	}
	password := os.Getenv("CHATZ_TEST_POSTGRES_PASSWORD")
	if password == "" {
		t.Fatal("CHATZ_TEST_POSTGRES_PASSWORD is required")
	}
	return pgtestdb.Config{
		DriverName: "pgx", Host: "127.0.0.1", Port: port,
		Database: "postgres", User: "postgres", Password: password,
		Options: "sslmode=disable&timezone=UTC",
	}
}

// New clones a freshly migrated template. pgtestdb handles cleanup.
func New(t testing.TB) *sql.DB {
	t.Helper()
	db := pgtestdb.New(t, Admin(t), migrator{})
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	return db
}

// ProvisionRoles creates the fixed role names that migrations grant access to.
// Roles belong to the whole disposable server, so they stay in place. Packages
// test in parallel and may race to create them.
func ProvisionRoles(t testing.TB) {
	t.Helper()
	db, err := Admin(t).Connect()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, role := range []string{"chatz", "chatz_operator"} {
		_, err := db.ExecContext(t.Context(), `DO $$ BEGIN
			CREATE ROLE `+role+` NOLOGIN;
		EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL;
		END $$`)
		if err != nil {
			t.Fatal(err)
		}
	}
}
