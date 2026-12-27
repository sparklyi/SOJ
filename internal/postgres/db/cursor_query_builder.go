package db

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Cursor queries omit inactive filters entirely so PostgreSQL can plan against
// concrete predicates instead of nullable OR guards.
type cursorQueryBuilder struct {
	clauses []string
	args    []any
}

func (b *cursorQueryBuilder) bind(value any, cast string) string {
	b.args = append(b.args, value)
	return fmt.Sprintf("$%d%s", len(b.args), cast)
}

func (b *cursorQueryBuilder) add(clause string) {
	b.clauses = append(b.clauses, clause)
}

func (b *cursorQueryBuilder) finish(selectSQL, orderBy string, limit int32) (string, []any) {
	limitArg := b.bind(limit, "")
	query := selectSQL + "\nWHERE " + strings.Join(b.clauses, "\n  AND ") +
		"\nORDER BY " + orderBy + "\nLIMIT " + limitArg
	return query, b.args
}

// listCursorRows runs a cursor query and scans every row through scanRow.
//
// The ListXByCursor methods below differ only in their row type and field list.
// Sharing the query/close/iterate/error handling keeps that sequence from
// drifting between them: a missing rows.Err() would otherwise be four bugs
// waiting to happen, not one.
func listCursorRows[T any](ctx context.Context, q *Queries, query string, args []any, scanRow func(pgx.Rows) (T, error)) ([]T, error) {
	rows, err := q.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []T
	for rows.Next() {
		item, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
