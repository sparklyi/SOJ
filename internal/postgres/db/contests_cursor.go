package db

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type ListContestsByCursorParams struct {
	AsOf                pgtype.Timestamptz `db:"as_of" json:"as_of"`
	Status              pgtype.Text        `db:"status" json:"status"`
	Visibility          pgtype.Text        `db:"visibility" json:"visibility"`
	Keyword             pgtype.Text        `db:"keyword" json:"keyword"`
	IncludePrivate      bool               `db:"include_private" json:"include_private"`
	VisibleToUserID     pgtype.Int8        `db:"visible_to_user_id" json:"visible_to_user_id"`
	VisibleToContestIDs []int64            `db:"visible_to_contest_ids" json:"visible_to_contest_ids"`
	BeforeStartAt       pgtype.Timestamptz `db:"before_start_at" json:"before_start_at"`
	BeforeID            int64              `db:"before_id" json:"before_id"`
	Limit               int32              `db:"limit" json:"limit"`
}

func buildListContestsByCursorQuery(arg ListContestsByCursorParams) (string, []any) {
	builder := cursorQueryBuilder{}
	builder.add("c.deleted_at IS NULL")
	if arg.Status.Valid {
		asOf := "CURRENT_TIMESTAMP"
		if arg.AsOf.Valid && arg.Status.String != "draft" {
			asOf = builder.bind(arg.AsOf.Time, "::timestamptz")
		}
		switch arg.Status.String {
		case "draft":
			builder.add("c.status = 0")
		case "published":
			builder.add("c.status = 1 AND c.start_at > " + asOf)
		case "running":
			builder.add("c.status = 1 AND c.start_at <= " + asOf + " AND c.end_at > " + asOf)
		case "ended":
			builder.add("c.status = 1 AND c.end_at <= " + asOf)
		default:
			builder.add("FALSE")
		}
	}
	if arg.Visibility.Valid {
		switch arg.Visibility.String {
		case "public":
			builder.add("c.visibility = 1")
		case "private":
			builder.add("c.visibility = 0")
		default:
			builder.add("FALSE")
		}
	}
	if arg.Keyword.Valid {
		keywordArg := builder.bind(arg.Keyword.String, "::text")
		builder.add("c.title ILIKE '%' || " + keywordArg + " || '%'")
	}
	if !arg.IncludePrivate {
		visibilityClauses := []string{"(c.status = 1 AND c.visibility = 1)"}
		if arg.VisibleToUserID.Valid {
			viewerArg := builder.bind(arg.VisibleToUserID.Int64, "::bigint")
			visibilityClauses = append(visibilityClauses,
				"c.owner_user_id = "+viewerArg,
				"(c.status = 1 AND EXISTS (SELECT 1 FROM contest_participants p WHERE p.contest_id = c.id AND p.user_id = "+viewerArg+"))",
			)
		}
		if len(arg.VisibleToContestIDs) > 0 {
			roleContestsArg := builder.bind(arg.VisibleToContestIDs, "::bigint[]")
			visibilityClauses = append(visibilityClauses, "c.id = ANY("+roleContestsArg+")")
		}
		builder.add("(" + strings.Join(visibilityClauses, " OR ") + ")")
	}
	beforeArg := builder.bind(arg.BeforeStartAt.Time, "::timestamptz")
	beforeIDArg := builder.bind(arg.BeforeID, "::bigint")
	builder.add("(c.start_at, c.id) < (" + beforeArg + ", " + beforeIDArg + ")")

	return builder.finish(
		"SELECT c.id, c.owner_user_id, c.title, c.description, c.visibility, c.invite_code_hash, c.status, c.start_at, c.freeze_at, c.end_at, c.frozen_standings_published_at, c.standings_finalized_at, c.created_at, c.updated_at, c.deleted_at\nFROM contests c",
		"c.start_at DESC, c.id DESC",
		arg.Limit,
	)
}

func (q *Queries) ListContestsByCursor(ctx context.Context, arg ListContestsByCursorParams) ([]Contest, error) {
	query, args := buildListContestsByCursorQuery(arg)
	return listCursorRows(ctx, q, query, args, func(rows pgx.Rows) (Contest, error) {
		return pgx.RowToStructByName[Contest](rows)
	})
}
