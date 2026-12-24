// Package database provides PostgreSQL repositories for Chatz.
package database

import (
	"context"
	"database/sql"
)

//go:generate go tool mockgen -source=interface.go -destination=mock/db.go -package=mock

// DB is the common query surface of a pool and its transactions. Repository
// functions accept DB so the caller controls the transaction boundary.
type DB interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

var (
	_ DB = (*sql.DB)(nil)
	_ DB = (*sql.Tx)(nil)
)

// Transaction commits only after fn succeeds. Use the supplied DB throughout
// fn so reads and writes stay on the transaction's connection.
func Transaction(ctx context.Context, pool *sql.DB, opts *sql.TxOptions, fn func(DB) error) error {
	tx, err := pool.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
