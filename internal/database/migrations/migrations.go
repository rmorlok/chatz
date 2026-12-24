// Package migrations owns the embedded, forward-only Chatz PostgreSQL schema.
package migrations

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

// Files is shared by the runner and the pgtestdb template hash.
//
//go:embed postgres/*.up.sql
var Files embed.FS

const schema = "chatz_migrations"

// Check is a read-only startup gate. Constructing a migrate driver would
// create its version table and would require DDL privileges at runtime.
func Check(ctx context.Context, db *sql.DB) error {
	src, err := iofs.New(Files, "postgres")
	if err != nil {
		return err
	}
	defer src.Close()
	latest, err := latestVersion(src)
	if err != nil {
		return err
	}
	var count, version int
	var dirty bool
	err = db.QueryRowContext(ctx, `
		SELECT count(*), COALESCE(max(version), 0), COALESCE(bool_or(dirty), false)
		FROM chatz_migrations.schema_migrations`).Scan(&count, &version, &dirty)
	if err != nil || count != 1 {
		return errors.New("missing or unreadable PostgreSQL schema version, check grants and run chatz migrate")
	}
	if dirty {
		return fmt.Errorf("PostgreSQL schema version %d is dirty, operator intervention required", version)
	}
	if version != int(latest) {
		return fmt.Errorf("incompatible PostgreSQL schema version %d, expected %d", version, latest)
	}
	return nil
}

func latestVersion(src source.Driver) (uint, error) {
	version, err := src.First()
	for err == nil {
		next, nextErr := src.Next(version)
		if errors.Is(nextErr, fs.ErrNotExist) {
			return version, nil
		}
		version, err = next, nextErr
	}
	return 0, err
}

// Apply uses the same embedded migrations in the CLI and isolated test fixtures.
func Apply(ctx context.Context, db *sql.DB, files fs.FS) error {
	src, err := iofs.New(files, "postgres")
	if err != nil {
		return err
	}
	defer src.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return errors.New("cannot acquire PostgreSQL migration connection")
	}
	defer conn.Close()
	// Bound the driver's advisory lock wait, including its table setup.
	if _, err := conn.ExecContext(ctx, `SET lock_timeout = '10s';
		CREATE SCHEMA IF NOT EXISTS chatz_migrations`); err != nil {
		return errors.New("cannot initialize PostgreSQL migration schema, check owner privileges")
	}
	driver, err := postgres.WithConnection(ctx, conn, &postgres.Config{SchemaName: schema})
	if err != nil {
		return errors.New("cannot initialize PostgreSQL version table, check owner privileges")
	}
	runner, err := migrate.NewWithInstance("iofs", src, "postgres", driver)
	if err != nil {
		return errors.New("cannot initialize PostgreSQL migrations")
	}

	// Finish the in-progress migration on SIGTERM. Never force a version or
	// interrupt a statement between marking the version dirty and settling it.
	stop := context.AfterFunc(ctx, func() { runner.GracefulStop <- true })
	defer stop()
	err = runner.Up()
	var dirty migrate.ErrDirty
	switch {
	case errors.As(err, &dirty):
		return fmt.Errorf("PostgreSQL schema version %d is dirty, operator intervention required", dirty.Version)
	case err != nil && !errors.Is(err, migrate.ErrNoChange):
		return errors.New("PostgreSQL migration failed, check schema version and owner privileges")
	default:
		return ctx.Err()
	}
}
