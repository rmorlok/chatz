package database

import (
	"context"

	sq "github.com/Masterminds/squirrel"
)

var statements = sq.StatementBuilder.PlaceholderFormat(sq.Dollar)

// Keep these in migration order. fields returns scan destinations and values
// returns insert arguments. Only repository code supplies table/column names.
type entity interface {
	cols() []string
	fields() []any
	values() []any
}

func insert(ctx context.Context, db DB, table string, row entity) error {
	query, args, err := statements.Insert(table).Columns(row.cols()...).Values(row.values()...).ToSql()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, query, args...)
	return err
}

func get(ctx context.Context, db DB, table string, where sq.Eq, row entity) error {
	query, args, err := statements.Select(row.cols()...).From(table).Where(where).ToSql()
	if err != nil {
		return err
	}
	return db.QueryRowContext(ctx, query, args...).Scan(row.fields()...)
}
