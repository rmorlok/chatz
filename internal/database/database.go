package database

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/url"
	"time"

	"github.com/XSAM/otelsql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"
	"go.opentelemetry.io/otel/attribute"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/database/migrations"
)

// Open creates a runtime pool. No startup path may initialize or repair a
// schema. The caller closes the pool when all consumers have drained.
func Open(ctx context.Context, cfg config.Database) (*sql.DB, error) {
	return open(ctx, cfg, false)
}

// OpenOperator is for offline user administration. Operator credentials must
// never be used by a long-lived API or worker process.
func OpenOperator(ctx context.Context, cfg config.Database) (*sql.DB, error) {
	return open(ctx, cfg, true)
}

func open(ctx context.Context, cfg config.Database, operator bool) (*sql.DB, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	db, err := connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := migrations.Check(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	var mutable bool
	if err := db.QueryRowContext(ctx, `SELECT has_table_privilege(
		'chatz_migrations.schema_migrations', 'INSERT, UPDATE, DELETE, TRUNCATE')`).Scan(&mutable); err != nil || mutable {
		_ = db.Close()
		return nil, errors.New("runtime role must have read-only access to the PostgreSQL migration table")
	}
	var isOperator bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT FROM pg_roles WHERE rolname = 'chatz_operator' AND pg_has_role(oid, 'USAGE')
	)`).Scan(&isOperator); err != nil || isOperator != operator {
		_ = db.Close()
		return nil, errors.New("database role does not match the command, check runtime and operator credentials")
	}
	return db, nil
}

// Migrate runs only from the explicit schema-owner command.
func Migrate(ctx context.Context, cfg config.Database) error {
	db, err := connect(ctx, cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	// The account migration grants access to these fixed role names only once,
	// and skips any that are missing. Require both before applying anything.
	// Either function argument raises an error if it does not exist.
	var provisioned bool
	err = db.QueryRowContext(ctx, `SELECT
		has_schema_privilege('chatz', 'chatz_migrations', 'USAGE') AND
		has_schema_privilege('chatz_operator', 'chatz_migrations', 'USAGE')`).Scan(&provisioned)
	if err != nil || !provisioned {
		return errors.New("provision the chatz and chatz_operator roles before migrating, apply dev/postgres.sql or rerun scripts/bootstrap.sh for local development")
	}
	return migrations.Apply(ctx, db, migrations.Files)
}

func connect(ctx context.Context, cfg config.Database) (*sql.DB, error) {
	port := string(cfg.Port)
	if port == "" {
		port = "5432"
	}
	mode := cfg.SSLMode
	if mode == "" {
		mode = "verify-full"
	}
	// Do not interpolate credentials into a DSN or include driver errors in
	// startup diagnostics. pgx handles credentials as opaque values.
	u := url.URL{Scheme: "postgres", Host: net.JoinHostPort(string(cfg.Host), port)}
	u.RawQuery = url.Values{"sslmode": {mode}, "connect_timeout": {"5"}}.Encode()
	conn, err := pgx.ParseConfig(u.String())
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection settings")
	}
	conn.User = string(cfg.User)
	conn.Password = string(cfg.Password)
	conn.Database = string(cfg.Database)
	conn.RuntimeParams["timezone"] = "UTC"
	conn.RuntimeParams["search_path"] = "public"
	connector := stdlib.GetConnector(*conn, stdlib.OptionAfterConnect(func(_ context.Context, c *pgx.Conn) error {
		// The server timezone alone does not control pgx's binary decoder.
		c.TypeMap().RegisterType(&pgtype.Type{
			Name: "timestamptz", OID: pgtype.TimestamptzOID,
			Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC},
		})
		return nil
	}))
	db := otelsql.OpenDB(connector,
		otelsql.WithAttributes(attribute.String("db.system.name", "postgresql")),
		otelsql.WithSpanOptions(otelsql.SpanOptions{
			DisableQuery: true,
			RecordError:  func(error) bool { return false },
		}),
	)
	maxOpen := cfg.MaxOpen
	if maxOpen == 0 {
		maxOpen = 8
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(min(2, maxOpen))
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(5 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, errors.New("cannot reach PostgreSQL, check database address, TLS and credentials")
	}
	return db, nil
}
