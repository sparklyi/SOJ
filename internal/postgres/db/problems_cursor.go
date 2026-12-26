package db

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type ListProblemsByCursorParams struct {
	Difficulty      pgtype.Int2        `db:"difficulty" json:"difficulty"`
	Status          pgtype.Int2        `db:"status" json:"status"`
	Visibility      pgtype.Int2        `db:"visibility" json:"visibility"`
	TagID           pgtype.Int8        `db:"tag_id" json:"tag_id"`
	Keyword         pgtype.Text        `db:"keyword" json:"keyword"`
	Owner           pgtype.Text        `db:"owner" json:"owner"`
	OwnerUserID     int64              `db:"owner_user_id" json:"owner_user_id"`
	IncludeAll      bool               `db:"include_all" json:"include_all"`
	ViewerUserID    int64              `db:"viewer_user_id" json:"viewer_user_id"`
	BeforeCreatedAt pgtype.Timestamptz `db:"before_created_at" json:"before_created_at"`
	BeforeID        int64              `db:"before_id" json:"before_id"`
	Limit           int32              `db:"limit" json:"limit"`
}

type ListProblemsByCursorRow = ListProblemsRow

func buildListProblemsByCursorQuery(arg ListProblemsByCursorParams) (string, []any) {
	builder := cursorQueryBuilder{}
	if arg.Difficulty.Valid {
		builder.add("p.difficulty = " + builder.bind(arg.Difficulty.Int16, "::smallint"))
	}
	if arg.Status.Valid {
		builder.add("p.status = " + builder.bind(arg.Status.Int16, "::smallint"))
	}
	if arg.Visibility.Valid {
		builder.add("p.visibility = " + builder.bind(arg.Visibility.Int16, "::smallint"))
	}
	if arg.TagID.Valid {
		tagArg := builder.bind(arg.TagID.Int64, "::bigint")
		builder.add("EXISTS (SELECT 1 FROM problem_tags pt WHERE pt.problem_id = p.id AND pt.tag_id = " + tagArg + ")")
	}
	if arg.Keyword.Valid {
		keywordArg := builder.bind(arg.Keyword.String, "::text")
		builder.add("p.title ILIKE '%' || " + keywordArg + " || '%'")
	}
	if arg.Owner.Valid {
		ownerArg := builder.bind(arg.Owner.String, "::text")
		builder.add("EXISTS (SELECT 1 FROM users u WHERE u.id = p.owner_user_id AND u.username ILIKE '%' || " + ownerArg + " || '%')")
	}
	if arg.OwnerUserID > 0 {
		builder.add("p.owner_user_id = " + builder.bind(arg.OwnerUserID, "::bigint"))
	}
	if !arg.IncludeAll {
		builder.add("p.deleted_at IS NULL")
		switch {
		case arg.OwnerUserID > 0 && arg.OwnerUserID == arg.ViewerUserID:
			// The owner predicate already limits the result to rows visible to the viewer.
		case arg.ViewerUserID > 0:
			viewerArg := builder.bind(arg.ViewerUserID, "::bigint")
			builder.add("((p.status = 3 AND p.visibility = 1) OR p.owner_user_id = " + viewerArg + ")")
		default:
			builder.add("p.status = 3")
			builder.add("p.visibility = 1")
		}
	}
	beforeArg := builder.bind(arg.BeforeCreatedAt.Time, "::timestamptz")
	beforeIDArg := builder.bind(arg.BeforeID, "::bigint")
	builder.add("(p.created_at, p.id) < (" + beforeArg + ", " + beforeIDArg + ")")

	return builder.finish(
		`SELECT p.id, p.owner_user_id, p.title, p.difficulty, p.visibility, p.status,
       p.time_limit_ms, p.memory_limit_kb, p.created_at, p.updated_at, p.deleted_at
FROM problems p`,
		"p.created_at DESC, p.id DESC",
		arg.Limit,
	)
}

func (q *Queries) ListProblemsByCursor(ctx context.Context, arg ListProblemsByCursorParams) ([]ListProblemsByCursorRow, error) {
	query, args := buildListProblemsByCursorQuery(arg)
	return listCursorRows(ctx, q, query, args, func(rows pgx.Rows) (ListProblemsByCursorRow, error) {
		var item ListProblemsByCursorRow
		err := rows.Scan(
			&item.ID,
			&item.OwnerUserID,
			&item.Title,
			&item.Difficulty,
			&item.Visibility,
			&item.Status,
			&item.TimeLimitMs,
			&item.MemoryLimitKb,
			&item.CreatedAt,
			&item.UpdatedAt,
			&item.DeletedAt,
		)
		return item, err
	})
}
