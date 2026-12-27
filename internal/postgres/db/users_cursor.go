package db

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type ListUsersByCursorParams struct {
	Status          pgtype.Text        `db:"status" json:"status"`
	Keyword         pgtype.Text        `db:"keyword" json:"keyword"`
	BeforeCreatedAt pgtype.Timestamptz `db:"before_created_at" json:"before_created_at"`
	BeforeID        int64              `db:"before_id" json:"before_id"`
	Limit           int32              `db:"limit" json:"limit"`
}

func buildListUsersByCursorQuery(arg ListUsersByCursorParams) (string, []any) {
	builder := cursorQueryBuilder{}
	if arg.Status.Valid {
		switch arg.Status.String {
		case "active":
			builder.add("status = 1 AND deleted_at IS NULL")
		case "disabled":
			builder.add("status = 0 AND deleted_at IS NULL")
		case "deleted":
			builder.add("deleted_at IS NOT NULL")
		default:
			builder.add("FALSE")
		}
	}
	if arg.Keyword.Valid {
		keywordArg := builder.bind(arg.Keyword.String, "::text")
		builder.add("(email ILIKE '%' || " + keywordArg + " || '%' OR username ILIKE '%' || " + keywordArg + " || '%')")
	}
	beforeArg := builder.bind(arg.BeforeCreatedAt.Time, "::timestamptz")
	beforeIDArg := builder.bind(arg.BeforeID, "::bigint")
	builder.add("(created_at, id) < (" + beforeArg + ", " + beforeIDArg + ")")

	return builder.finish(
		"SELECT id, email, username, bio, status, created_at, updated_at, deleted_at\nFROM users",
		"created_at DESC, id DESC",
		arg.Limit,
	)
}

func (q *Queries) ListUsersByCursor(ctx context.Context, arg ListUsersByCursorParams) ([]ListUsersRow, error) {
	query, args := buildListUsersByCursorQuery(arg)
	return listCursorRows(ctx, q, query, args, func(rows pgx.Rows) (ListUsersRow, error) {
		var item ListUsersRow
		err := rows.Scan(
			&item.ID,
			&item.Email,
			&item.Username,
			&item.Bio,
			&item.Status,
			&item.CreatedAt,
			&item.UpdatedAt,
			&item.DeletedAt,
		)
		return item, err
	})
}
